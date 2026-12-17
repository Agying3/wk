#!/usr/bin/env python3
"""Single-host, single-writer release handoff. No credentials on the command line.

Containers must be prepared with immutable images, identical persistent mounts,
unique release/control paths and restart policy 'no' for the retired release.
Only Linux host execution is supported. See README's seamless upgrade section.
"""
import argparse
import fcntl
import http.client
import json
import math
import os
import socket
import subprocess
import threading
import time
import urllib.parse
import urllib.request


class UnixHTTP(http.client.HTTPConnection):
    def __init__(self, path, timeout=30):
        super().__init__("localhost", timeout=timeout)
        self.path = path

    def connect(self):
        deadline = getattr(self, "deadline", None)
        if deadline:
            self.timeout = deadline.remaining(30)
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        # HTTPConnection may detach its socket after response headers. Keep the
        # transport reference so the absolute timer also bounds a slow body.
        self.deadline_socket = self.sock
        self.sock.settimeout(self.timeout)
        self.sock.connect(self.path)


class Deadline:
    """An absolute monotonic deadline, shared by waits and their blocking I/O."""
    def __init__(self, end):
        self.end = end

    @classmethod
    def after(cls, seconds):
        return cls(time.monotonic() + seconds)

    def remaining(self, cap=None):
        left = self.end - time.monotonic()
        if left <= 0:
            raise TimeoutError("release stage exceeded budget")
        return min(left, cap) if cap is not None else left


def arm_deadline(conn, deadline):
    def expire():
        transport = getattr(conn, "deadline_socket", None)
        if transport is not None:
            try:
                transport.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass

    # Socket inactivity timeouts do not bound trickled headers or bodies.
    timer = threading.Timer(deadline.remaining(), expire)
    timer.daemon = True
    timer.start()
    return timer


def call(path, action="status", *, deadline=None, **params):
    conn = UnixHTTP(path, timeout=deadline.remaining(30) if deadline else 30)
    conn.deadline = deadline
    timer = arm_deadline(conn, deadline) if deadline else None
    try:
        route = "/" + action
        if params:
            route += "?" + urllib.parse.urlencode(params)
        conn.request("GET" if action == "status" else "POST", route)
        response = conn.getresponse()
        body = response.read(65536)
        if response.status >= 300:
            raise RuntimeError(f"control {action}: HTTP {response.status}")
        if deadline:
            deadline.remaining()
        return json.loads(body) if action == "status" else None
    finally:
        if timer:
            timer.cancel()
        conn.close()


def ready_target(origin, release, deadline):
    """Probe the validated loopback origin with one absolute I/O deadline."""
    target = urllib.parse.urlsplit(origin)
    conn = http.client.HTTPConnection(target.hostname, target.port, timeout=deadline.remaining(2))
    timer = None
    try:
        conn.connect()
        conn.deadline_socket = conn.sock
        timer = arm_deadline(conn, deadline)
        conn.request("GET", "/readyz")
        response = conn.getresponse()
        if response.status != 200:
            return False
        body = response.read(65536)
        deadline.remaining()
        state = json.loads(body)
        return (state.get("release") == release and state.get("ready") is True
                and response.getheader("X-WorkBuddy-Release") == release)
    finally:
        if timer:
            timer.cancel()
        conn.close()


def docker(*args, deadline=None):
    result = subprocess.run(["docker", *args], capture_output=True, text=True,
                            timeout=deadline.remaining() if deadline else None)
    if deadline:
        deadline.remaining()
    if result.returncode:
        # Docker errors may contain environment/configuration details.
        raise RuntimeError(f"docker {args[0]} failed (exit {result.returncode})")
    return result.stdout.strip()


def inspect(name, *, deadline=None):
    return json.loads(docker("inspect", name, deadline=deadline))[0]


def container_flags(info):
    """Parse only this image's direct application entrypoint and known flags.

    Shell wrappers, positional arguments and future repair options cannot be
    proven read-only just because their argv also contains '-preflight'.
    """
    entrypoint = info["Config"].get("Entrypoint") or []
    if not isinstance(entrypoint, list) or not entrypoint or entrypoint[0] != "/app/wb2api":
        raise RuntimeError("container must use the direct /app/wb2api entrypoint")
    args = entrypoint[1:] + (info["Config"].get("Cmd") or [])
    strings = {"config", "release", "control", "state-lock", "upgrade-mode", "coordination-dir"}
    booleans = {"preflight", "healthcheck"}
    flags = {}
    i = 0
    while i < len(args):
        value = args[i]
        i += 1
        if not isinstance(value, str) or not value.startswith("-") or value in ("-", "--"):
            raise RuntimeError("positional container arguments are not supported")
        name, equals, current = value.lstrip("-").partition("=")
        if name not in strings | booleans or name in flags:
            raise RuntimeError("unknown or duplicate container argument")
        if name in booleans:
            current = current if equals else "true"
            if current in ("1", "t", "T", "TRUE", "true", "True"):
                current = True
            elif current in ("0", "f", "F", "FALSE", "false", "False"):
                current = False
            else:
                raise RuntimeError("invalid boolean container argument")
        elif not equals:
            if i >= len(args):
                raise RuntimeError("missing container argument value")
            current = args[i]
            i += 1
        if name in strings and not isinstance(current, str):
            raise RuntimeError("invalid container argument value")
        flags[name] = current
    return flags


def argument(info, flag):
    flags = container_flags(info)
    name = flag.lstrip("-")
    if name not in flags:
        raise RuntimeError(f"missing container argument {flag}")
    return flags[name]


def validate_containers(args, *, deadline=None):
    old, new, check = (inspect(name, deadline=deadline) for name in
                       (args.old_container, args.new_container, args.check_container))
    old_flags, new_flags, check_flags = map(container_flags, (old, new, check))
    if old["State"]["Status"] != "running" or new["State"]["Status"] not in ("created", "exited"):
        raise RuntimeError("old must be running and candidate must be stopped")
    if argument(old, "-release") != args.old_release or argument(new, "-release") != args.new_release:
        raise RuntimeError("container release mismatch")
    if argument(old, "-state-lock") != argument(new, "-state-lock"):
        raise RuntimeError("state lock paths differ")
    if argument(old, "-control") == argument(new, "-control"):
        raise RuntimeError("control socket paths must differ")
    mounts = lambda x: sorted((m["Source"], m["Destination"], m["RW"]) for m in x["Mounts"])
    if mounts(old) != mounts(new):
        raise RuntimeError("persistent mounts differ; prepare equivalent mounts before release")
    if (new["Image"] != check["Image"] or check_flags.get("preflight") is not True
            or check_flags.get("healthcheck", False) is not False
            or any(flags.get("preflight", False) or flags.get("healthcheck", False) for flags in (old_flags, new_flags))):
        raise RuntimeError("preflight must use candidate image with -preflight")
    if check["Config"].get("Entrypoint") != new["Config"].get("Entrypoint"):
        raise RuntimeError("preflight entrypoint differs from candidate")
    for key in ("User", "WorkingDir"):
        if check["Config"].get(key) != new["Config"].get(key):
            raise RuntimeError("preflight execution context differs from candidate")
    # Serial's historical check may omit release/control/lock arguments, which
    # do not affect configuration validation. Overlap must validate the entire
    # candidate contract, including the PostgreSQL/coordination requirements.
    candidate_flags = {key: value for key, value in new_flags.items() if key not in ("preflight", "healthcheck")}
    preflight_flags = {key: value for key, value in check_flags.items() if key not in ("preflight", "healthcheck")}
    if (preflight_flags.get("config", "config.json") != candidate_flags.get("config", "config.json")
            or any(candidate_flags.get(key) != value for key, value in preflight_flags.items())
            or getattr(args, "mode", "serial") == "overlap" and preflight_flags != candidate_flags):
        raise RuntimeError("preflight application arguments differ from candidate")
    if old["HostConfig"]["RestartPolicy"]["Name"] not in ("no", ""):
        raise RuntimeError("old restart policy must be no to prevent reboot reactivating it")
    if new["HostConfig"]["RestartPolicy"]["Name"] not in ("no", ""):
        raise RuntimeError("candidate restart policy must be no during handoff")
    if check["HostConfig"]["RestartPolicy"]["Name"] not in ("no", ""):
        raise RuntimeError("preflight restart policy must be no")
    if check["State"]["Status"] not in ("created", "exited") or check["State"]["Running"]:
        raise RuntimeError("preflight container must be stopped")
    if (check["HostConfig"].get("ReadonlyRootfs") is not True or any(m["RW"] for m in check["Mounts"])
            or check["HostConfig"].get("Privileged", False)
            or {cap.upper().removeprefix("CAP_") for cap in check["HostConfig"].get("CapAdd") or []} & {"ALL", "SYS_ADMIN"}):
        raise RuntimeError("preflight rootfs and mounts must be read-only without remount privileges")
    if sorted(check["Config"].get("Env") or []) != sorted(new["Config"].get("Env") or []):
        raise RuntimeError("preflight environment differs from candidate")
    # Read-only preflight may differ only in mount write permissions.
    locations = lambda x: sorted((m["Source"], m["Destination"]) for m in x["Mounts"])
    if locations(check) != locations(new):
        raise RuntimeError("preflight must inspect the candidate's mounts")
    if getattr(args, "mode", "serial") == "overlap":
        if any(argument(info, "-upgrade-mode") != "overlap" for info in (old, new)):
            raise RuntimeError("both releases must support overlap; preserve current authority and resolve compatibility")
        if argument(old, "-coordination-dir") != argument(new, "-coordination-dir"):
            raise RuntimeError("coordination directories differ")


def main():
    p = argparse.ArgumentParser(description=__doc__)
    for name in ("old-container", "new-container", "check-container", "old-release", "new-release",
                 "old-control", "new-control", "gateway-control", "new-target", "journal"):
        p.add_argument("--" + name, required=True)
    p.add_argument("--drain-seconds", type=float, default=20)
    p.add_argument("--start-seconds", type=float, default=20)
    for name in ("inference", "background", "rollback"):
        p.add_argument("--" + name + "-seconds", type=float,
                       help="overlap wait budget; defaults to --drain-seconds")
    p.add_argument("--mode", choices=("serial", "overlap"), default="serial")
    p.add_argument("--management-preheld", action="store_true",
                   help="require management already held for a controlled overlap configuration transition")
    p.add_argument("--management-held-since", type=float,
                   help="Unix timestamp of the existing management hold; required with --management-preheld")
    args = p.parse_args()
    budgets = [args.drain_seconds, args.start_seconds, args.inference_seconds,
               args.background_seconds, args.rollback_seconds]
    if args.old_release == args.new_release or any(v is not None and (not math.isfinite(v) or v <= 0) for v in budgets):
        p.error("distinct releases and positive budgets required")
    if args.management_preheld and args.mode != "overlap":
        p.error("--management-preheld requires --mode overlap")
    if args.management_held_since is not None and (not math.isfinite(args.management_held_since)
            or args.management_held_since <= 0 or not args.management_preheld):
        p.error("--management-held-since requires a finite positive timestamp and --management-preheld")
    os.umask(0o077)
    lock_path = os.path.realpath(args.gateway_control) + ".upgrade.lock"
    with open(lock_path, "a", encoding="utf-8") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        return release(args)


def release(args):
    if getattr(args, "management_preheld", False) and getattr(args, "mode", "serial") != "overlap":
        raise RuntimeError("--management-preheld requires --mode overlap")
    if getattr(args, "mode", "serial") == "overlap":
        return release_overlap(args)
    if os.path.exists(args.journal):
        raise RuntimeError("journal already exists; inspect recorded stage before recovery, use a fresh journal for a new attempt")
    phase = "prepare"

    def record(value):
        nonlocal phase
        phase = value
        with open(args.journal + ".tmp", "w", encoding="utf-8") as f:
            json.dump({"phase": value, "old": args.old_release, "new": args.new_release, "at": time.time()}, f)
            f.flush()
            os.fsync(f.fileno())
        os.replace(args.journal + ".tmp", args.journal)
        directory = os.open(os.path.dirname(args.journal) or ".", os.O_RDONLY)
        try:
            os.fsync(directory)
        finally:
            os.close(directory)
        print(value, flush=True)

    def wait_for(predicate, timeout):
        end = time.monotonic() + timeout
        while True:
            if predicate():
                return
            if time.monotonic() >= end:
                raise TimeoutError("release stage exceeded budget")
            time.sleep(0.1)

    validate_containers(args)
    gateway = call(args.gateway_control)
    if gateway["release"] != args.old_release or gateway["held"]:
        raise RuntimeError("gateway release/phase mismatch")
    if gateway["wait_seconds"] < args.drain_seconds + args.start_seconds + 15:
        raise RuntimeError("gateway wait must cover drain + startup + 15 seconds commit/exit margin; check client/proxy deadlines too")
    target = urllib.parse.urlsplit(args.new_target)
    if target.scheme != "http" or target.hostname not in ("127.0.0.1", "::1") or not target.port or target.path or target.query or target.fragment or target.username:
        raise RuntimeError("new target must be an explicit loopback HTTP origin")
    old_status = call(args.old_control)
    if old_status["release"] != args.old_release:
        raise RuntimeError("old control identity mismatch")
    if old_status.get("paused") or old_status.get("background_paused") or not old_status["ready"]:
        raise RuntimeError("old release must be serving before starting a new handoff")
    record("preflight")
    docker("start", args.check_container)
    wait_for(lambda: not inspect(args.check_container)["State"]["Running"], args.start_seconds)
    if inspect(args.check_container)["State"]["ExitCode"] != 0:
        raise RuntimeError("candidate preflight failed; old release unchanged")

    old_stopped = False
    try:
        record("hold")
        call(args.gateway_control, "hold", expected=args.old_release)
        drain_end = time.monotonic() + args.drain_seconds
        def drain_wait(predicate):
            wait_for(predicate, max(0, drain_end - time.monotonic()))
        # Allow already admitted requests (including late backend dial) to enter
        # A before closing its direct admission barrier.
        drain_wait(lambda: call(args.gateway_control)["active"] == 0)
        call(args.old_control, "pause", release=args.old_release)
        drain_wait(lambda: call(args.old_control)["active"] == 0)
        call(args.old_control, "quiesce", release=args.old_release)
        record("drain")
        drain_wait(lambda: call(args.old_control)["background"] == 0)
        record("finalize")
        call(args.old_control, "stop", release=args.old_release)
        # The stop acknowledgment commits us to waiting for actual exit.
        old_stopped = True
        record("old_stopping")
        wait_for(lambda: not inspect(args.old_container)["State"]["Running"], args.start_seconds)
        if inspect(args.old_container)["State"]["ExitCode"] != 0:
            raise RuntimeError("old release did not exit cleanly")
        record("activate")
        docker("start", args.new_container)

        def ready():
            if not inspect(args.new_container)["State"]["Running"]:
                raise RuntimeError("candidate exited; inspect protected logs")
            try:
                state = call(args.new_control)
                if state["release"] != args.new_release or not state["ready"]:
                    return False
                # Verify the actual target too, not just its separate control socket.
                opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
                with opener.open(args.new_target + "/readyz", timeout=2) as response:
                    return json.load(response)["release"] == args.new_release
            except (OSError, http.client.HTTPException):
                return False

        wait_for(ready, args.start_seconds)
        record("switch")
        call(args.gateway_control, "switch", expected=args.old_release, next=args.new_release, target=args.new_target)
        call(args.gateway_control, "resume", expected=args.new_release)
        record("serving")
    except BaseException:
        if not old_stopped and phase != "finalize":
            # No external work is replayed. A still owns its original state.
            call(args.old_control, "resume", release=args.old_release)
            call(args.gateway_control, "resume", expected=args.old_release)
            record("aborted_old_serving")
        else:
            # A failed/lost stop reply is ambiguous: never restart either writer
            # or restore a database snapshot automatically.
            record("recovery_required")
        raise


def release_overlap(args):
    """Switch relay traffic immediately; hold only the final management transfer."""
    if os.path.exists(args.journal):
        raise RuntimeError("journal already exists; inspect recorded stage before recovery")
    phase = "prepare"
    management_preheld = getattr(args, "management_preheld", False)
    hold_deadline = None
    hold_started_at = None
    stage_deadline = None
    recovery_reserve = 5
    history, observations = [], {}
    attempt_started = time.monotonic()
    expected_live = args.old_release
    old_target = None

    def budget(name):
        value = getattr(args, name + "_seconds", None)
        return args.drain_seconds if value is None else value

    def effective_deadline():
        limits = [d.end for d in (hold_deadline, stage_deadline) if d is not None]
        return Deadline(min(limits)) if limits else None

    def bounded(operation, *values, **params):
        deadline = effective_deadline()
        if deadline:
            deadline.remaining()
        result = operation(*values, deadline=deadline, **params)
        if deadline:
            deadline.remaining()
        return result

    def control(path, action="status", **params):
        result = bounded(call, path, action, **params)
        if action == "status":
            source = {args.old_control: "old", args.new_control: "new",
                      args.gateway_control: "gateway"}[path]
            # Never persist arbitrary control extensions, targets or errors.
            fields = ("release", "mode", "overlap_protocol", "ready", "paused", "active",
                      "background", "background_paused", "background_owner", "coordination_domain",
                      "management_commit_uncertain", "held", "management_release", "management_held",
                      "config_write_pending", "recovery_required", "transition")
            observations[source] = {key: result[key] for key in fields if key in result}
            observations[source]["observed_at"] = time.time()
            if source == "gateway":
                observations[source]["releases"] = {
                    name: {key: state[key] for key in ("relay_active", "management_active", "unknown") if key in state}
                    for name, state in result.get("releases", {}).items()}
        return result

    def container(name):
        result = bounded(inspect, name)
        source = {args.old_container: "old_container", args.new_container: "new_container",
                  args.check_container: "check_container"}[name]
        observations[source] = {key: result["State"][key] for key in ("Running", "ExitCode") if key in result["State"]}
        observations[source]["observed_at"] = time.time()
        return result

    def record(value):
        nonlocal phase
        phase = value
        history.append({"phase": value, "at": time.time(),
                        "elapsed_seconds": time.monotonic() - attempt_started})
        with open(args.journal + ".tmp", "w", encoding="utf-8") as f:
            json.dump({"phase": value, "mode": "overlap", "old": args.old_release,
                       "new": args.new_release, "at": time.time(),
                       "management_hold_started_at": hold_started_at,
                       "management_remaining_seconds": max(0, hold_deadline.end - time.monotonic())
                       if hold_deadline else None,
                       "history": history, "observations": observations}, f)
            f.flush()
            os.fsync(f.fileno())
        os.replace(args.journal + ".tmp", args.journal)
        directory = os.open(os.path.dirname(args.journal) or ".", os.O_RDONLY)
        try:
            os.fsync(directory)
        finally:
            os.close(directory)
        print(value, flush=True)

    def wait_for(predicate, seconds=None, deadline=None):
        nonlocal stage_deadline
        previous = stage_deadline
        limits = [d.end for d in (previous, deadline) if d is not None]
        if seconds is not None:
            limits.append(time.monotonic() + seconds)
        stage_deadline = Deadline(min(limits))
        try:
            while True:
                effective_deadline().remaining()
                done = predicate()
                effective_deadline().remaining()
                if done:
                    return
                time.sleep(min(0.1, effective_deadline().remaining()))
        finally:
            stage_deadline = previous

    def protocol(state):
        return state.get("mode") == "overlap" and state.get("overlap_protocol") == 1

    def backend_state(path, release, *, ready=False, owner=None, paused=None, background_paused=None):
        status = control(path)
        if (not protocol(status) or status.get("release") != release
                or status.get("coordination_domain") != domain
                or status.get("management_commit_uncertain", False) is not False
                or type(status.get("config_write_pending", False)) is not bool):
            raise RuntimeError("backend identity or management authority uncertain")
        for key in ("management_commit_uncertain", "config_write_pending"):
            if key in status and type(status[key]) is not bool:
                raise RuntimeError("backend persistence state unknown")
        for key, required in (("ready", True if ready else None), ("background_owner", owner),
                              ("paused", paused), ("background_paused", background_paused)):
            if required is not None and status.get(key) is not required:
                raise RuntimeError("backend state confirmation failed")
        for key in ("active", "background"):
            if type(status.get(key)) is not int or status[key] < 0:
                raise RuntimeError("backend work counts unknown")
        return status

    def gateway_state(live, management, members, *, held=None, transition=None):
        status = control(args.gateway_control)
        routes = status.get("releases", {})
        if (not protocol(status) or status.get("release") != live
                or status.get("management_release") != management or status.get("held") is not False
                or status.get("recovery_required") is not False or set(routes) != set(members)
                or held is not None and status.get("management_held") is not held
                or transition is not None and status.get("transition") is not transition):
            raise RuntimeError("gateway state confirmation failed")
        for state in routes.values():
            if state.get("unknown", False) is not False:
                raise RuntimeError("gateway route accounting unknown")
            for key in ("relay_active", "management_active"):
                if type(state.get(key)) is not int or state[key] < 0:
                    raise RuntimeError("gateway route counts unknown")
        for release, route in routes.items():
            expected_target = args.new_target if release == args.new_release else old_target
            if not expected_target or route.get("target") != expected_target:
                raise RuntimeError("gateway route target changed")
        return status

    def backend_ready():
        if not container(args.new_container)["State"]["Running"]:
            raise RuntimeError("candidate exited; inspect protected logs")
        try:
            status = backend_state(args.new_control, args.new_release, owner=False,
                                   paused=False, background_paused=True)
        except (OSError, http.client.HTTPException):
            return False
        if status.get("config_write_pending", False):
            raise RuntimeError("standby has pending configuration changes")
        if status.get("ready") is not True:
            return False
        try:
            return ready_target(args.new_target, args.new_release, effective_deadline())
        except (OSError, http.client.HTTPException):
            return False

    def release_counts(release):
        status = gateway_state(expected_live, args.old_release, (args.old_release, args.new_release), transition=True)
        return status["releases"][release]

    try:
        for value in (args.drain_seconds, args.start_seconds, budget("inference"),
                      budget("background"), budget("rollback")):
            if not math.isfinite(value) or value <= 0:
                raise RuntimeError("finite positive budgets required")
        stage_deadline = Deadline.after(args.start_seconds)
        if management_preheld:
            since = getattr(args, "management_held_since", None)
            now = time.time()
            if since is None or not math.isfinite(since) or since <= 0 or since > now:
                raise RuntimeError("preheld management requires its original, non-future hold timestamp")
            hold_started_at = since
            # Preserve the original start even while fetching the queue limit.
            held_start = time.monotonic() - (now - since)
            # Until status confirms the actual queue duration, only rely on
            # the minimum duration this controller's preflight can accept.
            # This may conservatively reject an older hold with a longer
            # queue, but never grants already queued requests a fresh timeout.
            minimum_queue = args.drain_seconds + 2 * args.start_seconds + 15
            stage_deadline = Deadline(min(time.monotonic() + args.start_seconds,
                                          held_start + minimum_queue - recovery_reserve))
            gateway = control(args.gateway_control)
            if not math.isfinite(gateway["wait_seconds"]) or gateway["wait_seconds"] <= 0:
                raise RuntimeError("gateway must report a finite positive management queue budget")
            hold_deadline = Deadline(held_start + gateway["wait_seconds"] - recovery_reserve)
            hold_deadline.remaining()
            stage_deadline = Deadline.after(args.start_seconds)
        else:
            gateway = control(args.gateway_control)
            if not math.isfinite(gateway["wait_seconds"]) or gateway["wait_seconds"] <= 0:
                raise RuntimeError("gateway must report a finite positive management queue budget")
        bounded(validate_containers, args)
        old = control(args.old_control)
        if (not protocol(gateway) or gateway.get("release") != args.old_release
                or gateway.get("management_release") != args.old_release or gateway.get("held")
                or gateway.get("management_held", False) != management_preheld or gateway.get("recovery_required")
                or gateway.get("transition") or set(gateway.get("releases", {})) != {args.old_release}):
            raise RuntimeError("gateway not in the required stable overlap management state")
        if not protocol(old) or old.get("release") != args.old_release or not old.get("ready") or not old.get("background_owner") or old.get("paused") or old.get("background_paused"):
            raise RuntimeError("old release must be the serving overlap owner")
        domain = old.get("coordination_domain")
        if not isinstance(domain, str) or not domain:
            raise RuntimeError("missing coordination domain")
        old_target = gateway.get("releases", {}).get(args.old_release, {}).get("target")
        gateway_state(args.old_release, args.old_release, (args.old_release,), held=management_preheld, transition=False)
        backend_state(args.old_control, args.old_release, ready=True, owner=True, paused=False, background_paused=False)
        if gateway["wait_seconds"] < args.drain_seconds + 2 * args.start_seconds + 15:
            raise RuntimeError("management queue budget must cover final drain, stop and promotion")
        target = urllib.parse.urlsplit(args.new_target)
        if target.scheme != "http" or target.hostname not in ("127.0.0.1", "::1") or not target.port or target.path or target.query or target.fragment or target.username is not None:
            raise RuntimeError("new target must be an explicit loopback HTTP origin")
        record("preflight")
        stage_deadline = Deadline.after(args.start_seconds)
        bounded(docker, "start", args.check_container)
        wait_for(lambda: not container(args.check_container)["State"]["Running"], deadline=stage_deadline)
        if container(args.check_container)["State"]["ExitCode"] != 0:
            raise RuntimeError("candidate preflight failed; old release unchanged")
        stage_deadline = None
    except BaseException:
        if management_preheld:
            record("recovery_required")
        raise
    started = switched = stop_committed = False
    try:
        record("standby")
        started = True
        stage_deadline = Deadline.after(args.start_seconds)
        bounded(docker, "start", args.new_container)
        wait_for(backend_ready, deadline=stage_deadline)
        stage_deadline = None
        if management_preheld:
            # Registration is complete: both members now fence management
            # writes, while the gateway requires management unheld to switch.
            record("resume_management")
            stage_deadline = Deadline.after(args.start_seconds)
            control(args.gateway_control, "resume-management", expected=args.old_release)
            gateway_state(args.old_release, args.old_release, (args.old_release,), held=False, transition=False)
            hold_deadline = None
            hold_started_at = None
        record("pause_background")
        stage_deadline = Deadline.after(args.start_seconds)
        control(args.old_control, "pause-background", release=args.old_release)
        backend_state(args.old_control, args.old_release, ready=True, owner=True, paused=False, background_paused=True)
        gateway_state(args.old_release, args.old_release, (args.old_release,), held=False, transition=False)
        record("switch_live")
        control(args.gateway_control, "switch-live", expected=args.old_release,
             next=args.new_release, target=args.new_target)
        gateway_state(args.new_release, args.old_release, (args.old_release, args.new_release), held=False, transition=True)
        switched = True
        expected_live = args.new_release
        stage_deadline = None
        record("drain_old_relay")
        wait_for(lambda: release_counts(args.old_release).get("relay_active") == 0, budget("inference"))
        wait_for(lambda: backend_state(args.old_control, args.old_release, owner=True,
                                      background_paused=True)["background"] == 0, budget("background"))
        record("hold_management")
        # Begin before sending hold: an acknowledgment may be delayed or lost.
        hold_started_at = time.time()
        hold_deadline = Deadline.after(gateway["wait_seconds"] - recovery_reserve)
        # Both drains and their control calls share one final-drain budget.
        stage_deadline = Deadline(min(time.monotonic() + args.drain_seconds,
                                      hold_deadline.end - 2 * args.start_seconds - 10))
        control(args.gateway_control, "hold-management", expected=args.old_release)
        gateway_state(args.new_release, args.old_release, (args.old_release, args.new_release), held=True, transition=True)
        wait_for(lambda: release_counts(args.old_release).get("management_active") == 0, deadline=stage_deadline)
        wait_for(lambda: backend_state(args.old_control, args.old_release, owner=True,
                                      background_paused=True)["active"] == 0, deadline=stage_deadline)
        control(args.old_control, "pause", release=args.old_release)
        control(args.old_control, "quiesce", release=args.old_release)
        old = backend_state(args.old_control, args.old_release, owner=True, paused=True, background_paused=True)
        if old["active"] or old["background"] or old.get("config_write_pending", False):
            raise RuntimeError("old release not quiescent or configuration persistence pending")
        # Standby may have lost its listener or shared state while the old
        # stream drained. Reconfirm both identities before crossing the last
        # reversible boundary, inside the same management drain budget.
        if not backend_ready():
            raise RuntimeError("candidate lost readiness before old stop")
        gateway_state(args.new_release, args.old_release, (args.old_release, args.new_release),
                      held=True, transition=True)
        effective_deadline().remaining()
        stage_deadline = None
        record("finalize")
        # An error or lost reply from stop has an ambiguous commit outcome.
        stop_committed = True
        stage_deadline = Deadline.after(args.start_seconds)
        control(args.old_control, "stop", release=args.old_release)
        record("old_stopping")
        wait_for(lambda: not container(args.old_container)["State"]["Running"], deadline=stage_deadline)
        if container(args.old_container)["State"]["ExitCode"] != 0:
            raise RuntimeError("old release did not exit cleanly")
        record("old_exited")
        record("promote")
        stage_deadline = Deadline.after(args.start_seconds + 10)
        control(args.new_control, "activate-management", release=args.new_release)
        control(args.new_control, "activate-background", release=args.new_release)
        backend_state(args.new_control, args.new_release, ready=True, owner=True, paused=False, background_paused=False)
        if not ready_target(args.new_target, args.new_release, effective_deadline()):
            raise RuntimeError("promoted HTTP target not ready")
        control(args.gateway_control, "switch-management", expected=args.old_release, next=args.new_release)
        gateway_state(args.new_release, args.new_release, (args.old_release, args.new_release), held=True, transition=True)
        control(args.gateway_control, "resume-management", expected=args.new_release)
        gateway_state(args.new_release, args.new_release, (args.old_release, args.new_release), held=False, transition=True)
        hold_deadline = None
        hold_started_at = None
        control(args.gateway_control, "retire", expected=args.new_release, release=args.old_release)
        control(args.gateway_control, "complete", expected=args.new_release)
        gateway_state(args.new_release, args.new_release, (args.new_release,), held=False, transition=False)
        record("serving")
    except BaseException:
        # A preheld configuration transition may have committed new authority
        # before this invocation. Its wrapper must reconcile any failure;
        # never replay owner actions or automatically restore configuration.
        if management_preheld or stop_committed or phase == "switch_live":
            record("recovery_required")
            raise
        try:
            stage_deadline = Deadline.after(2 * args.start_seconds + recovery_reserve)
            # Recovery may use the reserved tail, but cannot reset the hold.
            if hold_deadline:
                hold_deadline = Deadline(hold_deadline.end + recovery_reserve)
            gateway_state(expected_live, args.old_release,
                          (args.old_release, args.new_release) if switched else (args.old_release,),
                          transition=switched)
            if not container(args.old_container)["State"]["Running"]:
                raise RuntimeError("old release is no longer running")
            backend_state(args.old_control, args.old_release, owner=True)
            if switched:
                control(args.old_control, "resume", release=args.old_release)
                backend_state(args.old_control, args.old_release, ready=True, owner=True, paused=False, background_paused=False)
                control(args.gateway_control, "rollback-live", expected=args.new_release, next=args.old_release)
                expected_live = args.old_release
                gateway_state(args.old_release, args.old_release, (args.old_release, args.new_release), transition=True)
                control(args.gateway_control, "resume-management", expected=args.old_release)
                gateway_state(args.old_release, args.old_release, (args.old_release, args.new_release), held=False, transition=True)
                hold_deadline = None
                hold_started_at = None
                stage_deadline = None
                rollback_deadline = Deadline.after(budget("rollback"))
                wait_for(lambda: release_counts(args.new_release).get("relay_active") == 0, deadline=rollback_deadline)
            rollback_deadline = rollback_deadline if switched else Deadline.after(budget("rollback"))
            stage_deadline = rollback_deadline
            if started and container(args.new_container)["State"]["Running"]:
                backend_state(args.new_control, args.new_release, owner=False)
                control(args.new_control, "pause", release=args.new_release)
                wait_for(lambda: backend_state(args.new_control, args.new_release, owner=False, paused=True)["active"] == 0, deadline=rollback_deadline)
                control(args.new_control, "quiesce", release=args.new_release)
                wait_for(lambda: backend_state(args.new_control, args.new_release, owner=False, paused=True,
                                              background_paused=True)["background"] == 0, deadline=rollback_deadline)
                candidate = backend_state(args.new_control, args.new_release, owner=False, paused=True, background_paused=True)
                if candidate.get("config_write_pending", False):
                    raise RuntimeError("candidate configuration persistence pending")
                stage_deadline = Deadline.after(args.start_seconds)
                control(args.new_control, "stop", release=args.new_release)
                wait_for(lambda: not container(args.new_container)["State"]["Running"], deadline=stage_deadline)
                if container(args.new_container)["State"]["ExitCode"] != 0:
                    raise RuntimeError("candidate did not exit cleanly")
            stage_deadline = Deadline.after(args.start_seconds)
            control(args.old_control, "resume", release=args.old_release)
            restored = backend_state(args.old_control, args.old_release, ready=True, owner=True, paused=False, background_paused=False)
            if restored.get("config_write_pending", False):
                raise RuntimeError("restored owner configuration persistence pending")
            if not ready_target(old_target, args.old_release, effective_deadline()):
                raise RuntimeError("restored HTTP target not ready")
            if switched:
                control(args.gateway_control, "retire", expected=args.old_release, release=args.new_release)
                control(args.gateway_control, "complete", expected=args.old_release)
            gateway_state(args.old_release, args.old_release, (args.old_release,), held=False, transition=False)
            record("aborted_old_serving")
        except BaseException:
            record("recovery_required")
        raise


if __name__ == "__main__":
    main()
