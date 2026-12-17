#!/usr/bin/env python3
"""Real overlap controller with isolated Docker members and a host gateway.

Linux only. Supply host-built static server binaries and a disposable, empty
wb_overlap_* database on a wb.task-labelled local PostgreSQL container.
Only the supplied binaries are imported. No image downloads or compilation.
"""
import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import hashlib
import http.client
import importlib.util
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import urllib.parse


def module(name, script):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(script))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


fixture = module("overlap_fixture", "test-overlap-server.py")
controller = module("overlap_controller", "seamless-upgrade.py")


def docker(*args, env=None, stdin=None):
    result = subprocess.run(["docker", *args], env=env, stdin=stdin,
                            capture_output=True, text=True, timeout=60)
    if result.returncode:
        raise RuntimeError(f"docker {args[0]} failed (exit {result.returncode})")
    return result.stdout.strip()


def isolated_pool(pg, task, dsn):
    url = urllib.parse.urlsplit(dsn)
    if (url.hostname != "127.0.0.1" or not url.port or url.password is not None
            or not re.fullmatch(r"/wb_overlap_[a-z0-9_]+", url.path)
            or url.query != "sslmode=disable" or url.fragment):
        raise ValueError("expected an isolated wb_overlap_* database on IPv4 loopback")
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]*", task) or pg != task + "-pg":
        raise ValueError("invalid isolated task")
    info = controller.inspect(pg)
    if ((info["Config"]["Labels"] or {}).get("wb.task") != task
            or docker("port", info["Id"], "5432/tcp") != f"127.0.0.1:{url.port}"):
        raise ValueError("database identity mismatch")
    def sql(query):
        return docker("exec", info["Id"], "psql", "-X", "-U", "postgres", "-d", url.path[1:],
                      "-Atq", "-v", "ON_ERROR_STOP=1", "-c", query)
    if sql("SELECT count(*) FROM pg_tables WHERE schemaname='public'") != "0":
        raise ValueError("test database must be empty")
    def counts():
        raw = sql("""SELECT (SELECT count(*) FROM jsonb_object_keys(value->'Accounts')),
                    (SELECT count(*) FROM jsonb_object_keys(value->'Leases')),
                    (SELECT coalesce(sum((r.value->>'Active')::int),0)
                     FROM jsonb_each(value->'Routes') a, LATERAL jsonb_each(a.value) r)
                    FROM wb2api_coordination_state WHERE key='pool/runtime'""")
        return tuple(map(int, raw.split("|")))
    return counts


class Members:
    def __init__(self, cleanup, root, task):
        self.cleanup = cleanup
        self.root = root
        self.tag = task + "-" + secrets.token_hex(6)
        self.ids = {}
        self.images = {}

    def remove(self, kind, ident):
        data = json.loads(docker(kind, "inspect", ident))[0]
        if data["Id"] != ident or data["Config"]["Labels"].get("wb.overlap.test") != self.tag:
            raise RuntimeError("refusing to remove an unrelated Docker object")
        if kind == "container" and data["State"]["Running"]:
            docker("stop", "--time=15", ident)
        docker(kind, "rm", ident)

    def image(self, binary):
        if binary not in self.images:
            with tempfile.TemporaryFile(dir=self.root) as stream:
                with tarfile.open(fileobj=stream, mode="w") as archive:
                    entry = archive.gettarinfo(str(binary), "app/wb2api")
                    entry.mode = 0o755
                    with binary.open("rb") as src:
                        archive.addfile(entry, src)
                stream.seek(0)
                ident = docker("image", "import", "--change", "LABEL wb.overlap.test=" + self.tag,
                               "--change", 'ENTRYPOINT ["/app/wb2api"]', "-", stdin=stream)
            if not re.fullmatch("sha256:[0-9a-f]{64}", ident):
                raise RuntimeError("missing isolated image id")
            self.images[binary] = ident
            self.cleanup.callback(self.remove, "image", ident)
        return self.images[binary]

    def create(self, key, binary, port, env, config, lock, coordination):
        preflight = key == "check"
        release = "b" if preflight else key
        mode = "ro" if preflight else "rw"
        args = ["create", "--name", self.tag + "-" + key, "--label", "wb.overlap.test=" + self.tag,
                "--restart=no", "--network=host", "--cap-drop=ALL", "--security-opt=no-new-privileges",
                "--user", f"{os.getuid()}:{os.getgid()}", "--workdir", str(self.root),
                "-v", f"{self.root}:{self.root}:{mode}", "-v", f"{config}:{config}:{mode}",
                "-e", "WB2A_POSTGRES_DSN", "-e", "PGPASSWORD", "-e", f"WB2A_LISTEN=127.0.0.1:{port}"]
        if preflight:
            args.append("--read-only")
        args.extend([self.image(binary), "-config", str(config), "-release", release,
                     "-state-lock", str(lock), "-control", str(self.root / (release + ".sock")),
                     "-upgrade-mode", "overlap", "-coordination-dir", str(coordination)])
        if preflight:
            args.append("-preflight")
        ident = docker(*args, env=env)
        if not re.fullmatch("[0-9a-f]{64}", ident):
            raise RuntimeError("missing isolated container id")
        self.ids[key] = ident
        self.cleanup.callback(self.remove, "container", ident)
        return ident


def stop_gateway(child):
    if child.poll() is None:
        child.terminate()
        child.wait(timeout=10)


def open_chat(port, release):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=30)
    conn.request("POST", "/v1/chat/completions", json.dumps({"model": fixture.MODEL,
        "messages": [{"role": "user", "content": "overlap"}], "stream": True}),
        {"Authorization": "Bearer " + fixture.API_KEY, "Content-Type": "application/json"})
    response = conn.getresponse()
    assert response.status == 200 and response.getheader("X-WorkBuddy-Release") == release
    for _ in range(32):
        if b"before-switch" in response.readline():
            return conn, response
    raise AssertionError("missing first frame")


def observe_handoff(root, members, port, gateway_port, domain, seconds):
    # Pointer and supervisor values are supplied by a synthetic outer wrapper.
    # All gateway, backend, process and container evidence comes from this run.
    import overlap_observation as obs
    def containers():
        result = {}
        for release in ("a", "b"):
            obj = controller.inspect(members.ids[release])
            result[release] = {"Id": obj["Id"], "RestartCount": obj["RestartCount"],
                "State": {key: obj["State"][key] for key in
                          ("Status", "Running", "StartedAt", "Restarting", "Dead", "OOMKilled", "ExitCode")},
                "HostConfig": {"RestartPolicy": {"Name": obj["HostConfig"]["RestartPolicy"]["Name"]}}}
        return result

    def businesses():
        try:
            old = fixture.control(root / "a.sock")
        except (FileNotFoundError, ConnectionRefusedError):
            old = None
        return {"a": old, "b": fixture.control(root / "b.sock")}

    def acquire():
        before, old_status = containers(), businesses()
        docker("exec", members.ids["b"], "/app/wb2api", "-healthcheck")
        process = {"observed_at": time.monotonic(), "exit_code": 0}
        http = {}
        for name, target in (("local", port), ("ingress", gateway_port)):
            code, headers, raw = fixture.request(target, "/readyz")
            body = json.loads(raw)
            http[name] = {"observed_at": time.monotonic(), "http_status": code,
                          "ready": body["ready"], "release": body["release"],
                          "header_release": headers["x-workbuddy-release"]}
        gateway = fixture.control(root / "gateway.sock")
        after, new_status = containers(), businesses()
        return dict(containers_before=before, containers_after=after, business_before=old_status,
                    business_after=new_status, observed_at=time.monotonic(), process_probe=process,
                    probes=http, gateway=gateway, pointers=["b", "b"], supervisor_release="b")

    expected = obs.Expectation("a", "b", domain, f"http://127.0.0.1:{port}",
                               members.ids["a"], members.ids["b"], ("local", "ingress"))
    sample = acquire()
    interrupted = dict(sample, pointers=["b", "a"], supervisor_release="a")
    partial = obs.evaluate_observation(interrupted, expected=expected, now=time.monotonic())
    assert not partial["ok"] and "commit.pointers_incomplete" in partial["reasons"], partial["reasons"]
    gate = obs.StabilityGate(expected, stable_seconds=seconds)
    while True:
        result = gate.observe(sample, now=time.monotonic())
        assert result["current_ok"] and not result["window_restarted_for_gap"], result["reasons"]
        if result["stable"]:
            print("PASS simulated interrupted pointer rejected, real samples", result["accepted_samples"],
                  "elapsed_s", round(result["elapsed_seconds"], 1), flush=True)
            return
        time.sleep(min(4, max(0.1, seconds - result["elapsed_seconds"])))
        sample = acquire()


def exercise(root, members, gateway_port, pool, counts, upstream, rollback, cookie, b_port, window):
    ctl, get = fixture.control, fixture.request
    gateway = root / "gateway.sock"
    a, b = root / "a.sock", root / "b.sock"
    headers = {"Cookie": cookie}
    journal = root / "journal.json"
    live = "a" if rollback else "b"
    original = controller.call
    times = {}
    queued = stream = None

    def finish():
        upstream.finish_first.set()
        tail = stream[1].read()
        stream[0].close()
        assert b"after-switch" in tail and b"[DONE]" in tail
        fixture.wait_for(lambda: counts() == (1, 0, 0), "lease settlement", 8)

    def call(path, action="status", **kwargs):
        nonlocal queued, stream
        if action == "pause-background":
            docker("exec", members.ids["b"], "/app/wb2api", "-healthcheck")
            assert ctl(b)["background_owner"] is False
            assert get(gateway_port, "/admin/config", headers=headers)[0] == 200
            assert get(gateway_port, "/admin/config", "POST", {}, headers)[0] == 503
            times["write_block_observed"] = time.monotonic()
            if not rollback:
                stream = open_chat(gateway_port, "a")
                active = counts()
                assert active == (1, 1, 1), active
        result = original(path, action, **kwargs)
        if action == "switch-live":
            if rollback:
                stream = open_chat(gateway_port, "b")
                active = counts()
                assert active == (1, 1, 1), active
            else:
                assert ctl(a)["active"] > 0
                status, reply, _ = get(gateway_port, "/v1/models")
                assert status == 200 and reply["x-workbuddy-release"] == "b"
                finish()
        if action == "hold-management":
            times["queue"] = time.monotonic()
            queued = pool.submit(get, gateway_port, "/admin/config", headers=headers)
            fixture.wait_for(lambda: ctl(gateway)["pending"] == 1, "queued read", 5)
            assert not queued.done()
            status, reply, _ = get(gateway_port, "/v1/models")
            assert status == 200 and reply["x-workbuddy-release"] == "b"
            if rollback:
                raise OSError("injected lost hold acknowledgement")
        if action == "resume-management":
            status, reply, body = queued.result(timeout=5)
            times["queue_end"] = time.monotonic()
            assert status == 200 and reply["x-workbuddy-release"] == live
            assert json.loads(body)["max_request_body"]["mb"] == 17
            if rollback:
                assert ctl(b)["active"] > 0
                assert get(gateway_port, "/admin/config", "POST", {}, headers)[0] == 503
                finish()
        return result

    args = ["seamless-upgrade.py", "--mode", "overlap", "--old-release", "a", "--new-release", "b",
            "--journal", str(journal), "--old-control", str(a), "--new-control", str(b),
            "--gateway-control", str(gateway), "--new-target", f"http://127.0.0.1:{b_port}",
            "--old-container", members.ids["a"], "--new-container", members.ids["b"],
            "--check-container", members.ids["check"], "--drain-seconds", "8", "--start-seconds", "25",
            "--inference-seconds", "30", "--background-seconds", "12", "--rollback-seconds", "15"]
    previous_args = sys.argv
    try:
        sys.argv = args
        controller.call = call
        try:
            controller.main()
            assert not rollback, "failure injection did not run"
        except OSError as exc:
            if not rollback or str(exc) != "injected lost hold acknowledgement":
                raise
    finally:
        sys.argv, controller.call = previous_args, original
        upstream.finish_first.set()
        if stream:
            stream[0].close()
    state = json.loads(journal.read_text())
    assert state["phase"] == ("aborted_old_serving" if rollback else "serving")
    assert state["history"][-1]["phase"] == state["phase"]
    gw = ctl(gateway)
    assert set(gw["releases"]) == {live} and not gw["management_held"] and gw["pending"] == 0
    owner = a if rollback else b
    owner_status = ctl(owner)
    assert owner_status["ready"] and owner_status["background_owner"] and not owner_status["background_paused"]
    if not rollback:
        assert owner_status["readiness"]["ready"] and all(s["checked"] for s in owner_status["readiness"]["steps"])
    status, reply, _ = get(gateway_port, "/admin/config", "POST", {"max_request_body": {"mb": 18}}, headers)
    times["write_confirmed"] = time.monotonic()
    assert status == 200 and reply["x-workbuddy-management-commit"] in ("committed", "reconciled")
    assert json.loads((root / "config.json").read_text())["max_request_body_mb"] == 18
    assert counts() == (1, 0, 0) and upstream.chat_count == 1
    if window:
        observe_handoff(root, members, b_port, gateway_port, owner_status["coordination_domain"], window)
    ctl(owner, "pause", release=live)
    ctl(owner, "quiesce", release=live)
    fixture.wait_for(lambda: ctl(owner)["background"] == 0, "final drain")
    ctl(owner, "stop", release=live)
    assert docker("wait", members.ids[live]) == "0"
    print("PASS", state["phase"], "queue_ms", round(1000 * (times["queue_end"] - times["queue"]), 2),
          "observed_503_to_200_ms", round(1000 * (times["write_confirmed"] - times["write_block_observed"]), 2),
          "PG leases 1 -> 0, route activity 1 -> 0", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("server", type=Path)
    parser.add_argument("candidate", type=Path)
    parser.add_argument("gateway", type=Path)
    parser.add_argument("--task", required=True)
    parser.add_argument("--rollback", action="store_true")
    parser.add_argument("--observe-seconds", type=int, default=0,
                        help="observe a successful forward handoff for this many seconds")
    args = parser.parse_args()
    if args.observe_seconds < 0 or (args.rollback and args.observe_seconds):
        parser.error("observation requires a positive forward interval")
    if not __debug__ or not sys.platform.startswith("linux") or os.getuid() == 0:
        raise RuntimeError("run as a non-root Linux user with assertions enabled")
    dsn = fixture.local_test_dsn()
    counts = isolated_pool(args.task + "-pg", args.task, dsn)
    for path in (args.server, args.candidate, args.gateway):
        with path.open("rb") as binary:
            print("binary", path.name, hashlib.file_digest(binary, "sha256").hexdigest(), flush=True)
    with tempfile.TemporaryDirectory(prefix="ctr-") as tmp, ExitStack() as cleanup:
        root = Path(tmp)
        upstream = fixture.FakeUpstream()
        threading.Thread(target=upstream.serve_forever, daemon=True).start()
        cleanup.callback(upstream.server_close)
        cleanup.callback(upstream.shutdown)
        config, lock, coordination, env = fixture.prepare_fixture(root, upstream, dsn)
        # Route counters are present only when cache routing is enabled.
        document = json.loads(config.read_text())
        document["cache_routing"]["enabled"] = True
        config.write_text(json.dumps(document))
        members = Members(cleanup, root, args.task)
        a_port, b_port, g_port = fixture.free_port(), fixture.free_port(), fixture.free_port()
        assert len({a_port, b_port, g_port}) == 3
        for key, binary, port in (("a", args.server, a_port), ("b", args.candidate, b_port),
                                  ("check", args.candidate, b_port)):
            members.create(key, binary.resolve(), port, env, config, lock, coordination)
        docker("start", members.ids["a"])
        def ready():
            if not (root / "a.sock").exists():
                return False
            try:
                return fixture.control(root / "a.sock")["ready"]
            except OSError:
                return False
        fixture.wait_for(ready, "initial Docker member", 30)
        gateway = root / "gateway.sock"
        child = subprocess.Popen([str(args.gateway.resolve()), "-listen", f"127.0.0.1:{g_port}",
            "-target", f"http://127.0.0.1:{a_port}", "-release", "a", "-control", str(gateway),
            "-state", str(root / "gateway.state"), "-overlap", "-wait", "90s"], cwd=root, env=env,
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        cleanup.callback(stop_gateway, child)
        fixture.wait_for(lambda: fixture.gateway_ready(gateway, g_port), "stable gateway", 10)
        status, headers, _ = fixture.request(g_port, "/admin/unlock", "POST", {"password": fixture.PASSWORD})
        assert status == 200 and "set-cookie" in headers
        cookie = headers["set-cookie"].split(";", 1)[0]
        with ThreadPoolExecutor(max_workers=1) as pool:
            exercise(root, members, g_port, pool, counts, upstream, args.rollback, cookie, b_port, args.observe_seconds)


if __name__ == "__main__":
    main()
