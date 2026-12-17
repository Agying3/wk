#!/usr/bin/env python3
"""Controller failure-injection tests; no Docker daemon or provider access."""
import importlib.util
import io
import json
from pathlib import Path
import sys
import tempfile
import unittest
from types import SimpleNamespace
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("upgrade", Path(__file__).with_name("seamless-upgrade.py"))
upgrade = importlib.util.module_from_spec(spec)
spec.loader.exec_module(upgrade)


class FakeClock:
    def __init__(self):
        self.now = 0.0

    def monotonic(self):
        return self.now

    def time(self):
        return 2000000000.0 + self.now

    def sleep(self, seconds):
        self.now += seconds


class ControllerTest(unittest.TestCase):
    def validate_env(self, candidate_env, preflight_env, mutate=None, mode="serial"):
        containers = {}
        for name, release in [("old", "a"), ("new", "b"), ("check", "b")]:
            containers[name] = {
                "State": {"Status": "running" if name == "old" else "created", "Running": name == "old"},
                "Image": "previous" if name == "old" else "candidate",
                "Config": {"Cmd": ["-preflight"] if name == "check" else ["-release", release, "-state-lock", "/writer", "-control", name + ".sock"],
                           "Entrypoint": ["/app/wb2api", "-config", "/app/config.json"],
                           "User": "10001", "WorkingDir": "/app",
                           "Env": preflight_env if name == "check" else candidate_env},
                "HostConfig": {"RestartPolicy": {"Name": "no"}, "ReadonlyRootfs": name == "check"},
                "Mounts": [{"Source": "/data", "Destination": "/app/data", "RW": name != "check"}],
            }
        if mode == "overlap":
            for name in ("old", "new"):
                containers[name]["Config"]["Cmd"] += ["-upgrade-mode", "overlap", "-coordination-dir", "/app/data/members"]
            containers["check"]["Config"]["Cmd"] = containers["new"]["Config"]["Cmd"] + ["-preflight"]
        if mutate:
            mutate(containers)
        args = SimpleNamespace(old_container="old", new_container="new", check_container="check", old_release="a", new_release="b", mode=mode)
        with patch.object(upgrade, "inspect", side_effect=lambda name, **kw: containers[name]):
            upgrade.validate_containers(args)

    def test_preflight_accepts_environment_order_only_changes(self):
        env = ["WB2A_LISTEN=127.0.0.1:7864", "TZ=Asia/Shanghai", "PATH=/usr/bin"]
        self.validate_env(env, list(reversed(env)))

    def test_preflight_rejects_changed_missing_extra_and_duplicate_environment(self):
        env = ["WB2A_LISTEN=127.0.0.1:7864", "TZ=Asia/Shanghai"]
        for other in [["WB2A_LISTEN=127.0.0.1:7865", "TZ=Asia/Shanghai"], env[:-1], env + ["EXTRA=1"], env + [env[0]]]:
            with self.subTest(environment=other), self.assertRaisesRegex(RuntimeError, "preflight environment differs"):
                self.validate_env(env, other)

    def test_overlap_preflight_validates_full_candidate_contract(self):
        self.validate_env([], [], mode="overlap")
        for flags in (["-preflight"], ["-preflight", "-config", "/other.json"],
                      ["-preflight=false"], ["-preflight", "-preflight=false"],
                      ["-preflight", "-repair-shared-state"], ["-preflight", "-healthcheck"],
                      ["--", "-preflight"], ["ignored-position", "-preflight"]):
            with self.subTest(flags=flags), self.assertRaises(RuntimeError):
                self.validate_env([], [], mutate=lambda containers: containers["check"]["Config"].update(Cmd=flags), mode="overlap")

    def test_preflight_accepts_true_boolean_spelling_without_changing_candidate_args(self):
        def change(containers):
            containers["check"]["Config"]["Cmd"][-1] = "--preflight=true"
        self.validate_env([], [], mutate=change, mode="overlap")

    def test_preflight_rejects_writable_or_privileged_container(self):
        changes = [lambda c: c["check"]["Mounts"][0].update(RW=True),
                   lambda c: c["check"]["HostConfig"].update(ReadonlyRootfs=False),
                   lambda c: c["check"]["HostConfig"].update(Privileged=True),
                   lambda c: c["check"]["HostConfig"].update(CapAdd=["SYS_ADMIN"]),
                   lambda c: c["check"]["HostConfig"].update(CapAdd=["CAP_SYS_ADMIN"]),
                   lambda c: c["check"]["HostConfig"]["RestartPolicy"].update(Name="always")]
        for change in changes:
            with self.subTest(change=change), self.assertRaises(RuntimeError):
                self.validate_env([], [], mutate=change)

    def test_preflight_rejects_entrypoint_context_and_configuration_changes(self):
        changes = [lambda c: c["check"]["Config"].update(Entrypoint=["/bin/sh", "-c", "/app/wb2api"]),
                   lambda c: c["check"]["Config"].update(Entrypoint=["/app/wb2api", "-config", "/other.json"]),
                   lambda c: c["check"]["Config"].update(User="0"),
                   lambda c: c["check"]["Config"].update(WorkingDir="/other"),
                   lambda c: c["check"]["Config"].update(Cmd=["-config", "/other.json", "-preflight"]),
                   lambda c: c["new"]["Config"].update(Cmd=["-preflight"])]
        for change in changes:
            with self.subTest(change=change), self.assertRaises(RuntimeError):
                self.validate_env([], [], mutate=change)

    def simulate(self, failure=None):
        with tempfile.TemporaryDirectory() as tmp:
            journal = str(Path(tmp) / "release.json")
            argv = ["upgrade", "--old-container", "old", "--new-container", "new", "--check-container", "check",
                    "--old-release", "a", "--new-release", "b", "--old-control", "old.sock", "--new-control", "new.sock",
                    "--gateway-control", str(Path(tmp) / "gateway.sock"), "--new-target", "http://127.0.0.1:7865", "--journal", journal,
                    "--drain-seconds", "0.01"]
            states = {"old": True, "new": False, "check": False}
            events = []

            def inspect(name):
                return {"State": {"Running": states[name], "ExitCode": 0}}

            def docker(action, name):
                if action == "start":
                    states[name] = name != "check"
                return ""

            def call(path, action="status", **params):
                path = Path(path).name
                events.append((path, action))
                if path == "old.sock" and action == "stop":
                    states["old"] = False
                    if failure == "lost_stop":
                        raise OSError("injected lost acknowledgment")
                if action == "status":
                    if path == "gateway.sock":
                        return {"release": "a", "held": False, "active": 0, "wait_seconds": 90}
                    return {"release": "a" if path == "old.sock" else "b", "active": 0,
                            "background": 1 if failure == "busy" else 0, "ready": True}
                if action == "switch" and failure == "switch":
                    raise OSError("injected switch failure")

            class Opener:
                def open(self, *a, **kw):
                    return io.BytesIO(b'{"release":"b"}')

            with patch.object(sys, "argv", argv), patch.object(upgrade, "validate_containers"), \
                 patch.object(upgrade, "inspect", inspect), patch.object(upgrade, "docker", docker), \
                 patch.object(upgrade, "call", call), patch.object(upgrade.urllib.request, "build_opener", return_value=Opener()):
                if failure:
                    with self.assertRaises((TimeoutError, OSError)):
                        upgrade.main()
                else:
                    upgrade.main()
            return json.loads(Path(journal).read_text())["phase"], events, states

    def test_success(self):
        phase, events, states = self.simulate()
        self.assertEqual(phase, "serving")
        self.assertFalse(states["old"])
        self.assertTrue(states["new"])
        self.assertLess(events.index(("old.sock", "stop")), events.index(("gateway.sock", "switch")))

    def test_busy_drain_restores_old(self):
        phase, events, states = self.simulate("busy")
        self.assertEqual(phase, "aborted_old_serving")
        self.assertIn(("old.sock", "resume"), events)
        self.assertIn(("gateway.sock", "resume"), events)
        self.assertTrue(states["old"])
        self.assertFalse(states["new"])

    def test_ambiguous_stop_never_restarts_writer(self):
        phase, events, states = self.simulate("lost_stop")
        self.assertEqual(phase, "recovery_required")
        self.assertNotIn(("old.sock", "resume"), events)
        self.assertFalse(states["new"])

    def test_switch_failure_does_not_restore_old_database(self):
        phase, events, states = self.simulate("switch")
        self.assertEqual(phase, "recovery_required")
        self.assertTrue(states["new"])
        self.assertFalse(states["old"])
        self.assertNotIn(("old.sock", "resume"), events)

    def simulate_overlap(self, failure=None, management_preheld=False, initial_management_held=None,
                         overrides=None, costs=None):
        with tempfile.TemporaryDirectory() as tmp:
            clock = FakeClock()
            args = SimpleNamespace(old_container="old", new_container="new", check_container="check",
                old_release="a", new_release="b", old_control="old.sock", new_control="new.sock",
                gateway_control="gateway.sock", new_target="http://127.0.0.1:7865",
                journal=str(Path(tmp) / "overlap.json"), mode="overlap", drain_seconds=0.01, start_seconds=0.02,
                management_preheld=management_preheld,
                management_held_since=clock.time() - 1 if management_preheld else None)
            for key, value in (overrides or {}).items():
                setattr(args, key, value)
            running = {"old": True, "new": False, "check": False}
            initial_management_held = management_preheld if initial_management_held is None else initial_management_held
            gateway = {"release": "a", "management_release": "a", "held": False, "management_held": initial_management_held,
                       "recovery_required": False, "wait_seconds": 90, "mode": "overlap", "overlap_protocol": 1,
                       "transition": False}
            releases = {"a": {"relay_active": 1 if failure == "busy" else 0, "management_active": 0,
                              "target": "http://127.0.0.1:7864"}}
            owners = {"a": True, "b": False}
            paused = {"a": False, "b": False}
            background_paused = {"a": False, "b": True}
            pending = {"a": False, "b": False}
            uncertain = {"a": False, "b": False}
            events = []
            self.overlap_clock = clock
            self.overlap_deadlines = []

            def consume(key, deadline):
                if deadline:
                    self.overlap_deadlines.append((key, deadline.end))
                clock.sleep((costs or {}).get(key, 0))

            def inspect(name, *, deadline=None):
                consume((name, "inspect"), deadline)
                return {"State": {"Running": running[name], "ExitCode": 1 if
                        failure == "preflight" and name == "check" or failure == "dirty_candidate_exit" and name == "new" else 0}}

            def docker(action, name, *, deadline=None):
                consume((name, action), deadline)
                events.append((name, action))
                if action == "start": running[name] = name != "check"
                return ""

            def call(path, action="status", **params):
                consume((path, action), params.pop("deadline", None))
                events.append((path, action))
                if path == "gateway.sock":
                    if action == "status":
                        state = dict(gateway)
                        state["releases"] = dict(releases)
                        return state
                    if action == "switch-live":
                        if gateway["management_held"]:
                            raise RuntimeError("gateway refuses switch-live while management held")
                        if failure == "ignored_switch": return None
                        gateway["release"] = "b"
                        gateway["transition"] = True
                        releases["b"] = {"relay_active": 1 if failure == "rollback_busy" else 0, "management_active": 0,
                                         "target": "http://127.0.0.1:7999" if failure == "wrong_route_target" else args.new_target}
                        if failure == "unknown_old_route": releases["a"]["unknown"] = True
                        if failure == "missing_relay_count": del releases["a"]["relay_active"]
                        if failure == "lost_switch": raise OSError("injected lost live-switch reply")
                    elif action == "rollback-live": gateway["release"] = "a"
                    elif action == "hold-management":
                        gateway["management_held"] = True
                        if failure == "lost_hold": raise OSError("injected lost management-hold reply")
                    elif action == "switch-management" and failure != "ignored_management_switch": gateway["management_release"] = params["next"]
                    elif action == "resume-management":
                        gateway["management_held"] = False
                        if failure == "lost_resume": raise OSError("injected lost management-resume reply")
                    elif action == "retire": del releases[params["release"]]
                    elif action == "complete": gateway["transition"] = False
                    return None
                release = "a" if path == "old.sock" else "b"
                if action == "status":
                    owner_lost = failure == "old_owner_lost" and release == "a" and gateway["release"] == "b"
                    state = {"release": "wrong" if failure == "wrong_promoted_release" and release == "b" and owners["b"] else release,
                            "ready": not paused[release], "mode": "overlap", "overlap_protocol": 1,
                            "coordination_domain": "different" if failure == "domain" and release == "b" else "shared",
                            "background_owner": owners[release] and not owner_lost, "background_paused": background_paused[release],
                            "management_commit_uncertain": uncertain[release] or failure == "uncertain_old" and release == "a" and gateway["release"] == "b",
                            "config_write_pending": pending[release],
                            "paused": paused[release], "active": 0,
                            "background": 1 if release == "a" and failure in ("background_busy", "rollback_busy", "dirty_candidate_exit") else 0}
                    if release == "b":
                        if failure == "missing_standby_activity": state.pop("active")
                        if failure == "invalid_standby_pending": state["config_write_pending"] = "no"
                        if failure == "standby_unready_at_stop" and paused["a"]: state["ready"] = False
                    if getattr(args, "legacy_status", False):
                        state.pop("config_write_pending")
                        state.pop("management_commit_uncertain")
                    return state
                if action == "stop":
                    running["old" if release == "a" else "new"] = False
                    owners[release] = False
                    if failure == "lost_stop" and release == "a": raise OSError("injected lost stop reply")
                elif action == "activate-management" and failure == "lost_activate":
                    raise OSError("injected lost management-activation reply")
                elif action == "activate-background":
                    owners[release] = True
                    background_paused[release] = False
                elif action == "pause": paused[release] = True
                elif action == "pause-background" and failure != "ignored_background_pause": background_paused[release] = True
                elif action == "quiesce":
                    background_paused[release] = True
                    if release == "a" and failure in ("old_pending", "pending_flush_fails"):
                        pending[release] = True
                    if release == "a" and failure == "uncertain_quiesce": uncertain[release] = True
                elif action == "resume":
                    paused[release] = False
                    if owners[release]: background_paused[release] = False
                    if release == "a" and not running["new"] and failure != "pending_flush_fails":
                        pending[release] = False
                return None

            class Opener:
                def open(self, *a, **kw): return io.BytesIO(b'{"release":"b"}')

            with patch.object(upgrade, "validate_containers"), patch.object(upgrade, "inspect", inspect), \
                 patch.object(upgrade, "docker", docker), patch.object(upgrade, "call", call), \
                 patch.object(upgrade.time, "monotonic", clock.monotonic), \
                 patch.object(upgrade.time, "time", clock.time), patch.object(upgrade.time, "sleep", clock.sleep), \
                 patch.object(upgrade, "ready_target", side_effect=lambda *a: not (
                     failure == "standby_http_lost_at_stop" and paused["a"])), \
                 patch.object(upgrade.urllib.request, "build_opener", return_value=Opener()):
                if failure or initial_management_held != management_preheld or overrides and overrides.get("expect_failure"):
                    with self.assertRaises((TimeoutError, OSError, RuntimeError)): upgrade.release(args)
                else: upgrade.release(args)
            self.overlap_journal = json.loads(Path(args.journal).read_text()) if Path(args.journal).exists() else None
            phase = self.overlap_journal["phase"] if self.overlap_journal else None
            return phase, events, running, gateway

    def test_standby_must_still_be_ready_before_old_stop(self):
        for failure in ("standby_unready_at_stop", "standby_http_lost_at_stop"):
            with self.subTest(failure=failure):
                phase, events, running, gateway = self.simulate_overlap(failure)
                self.assertEqual(phase, "aborted_old_serving")
                self.assertIn(("gateway.sock", "rollback-live"), events)
                self.assertNotIn(("old.sock", "stop"), events)
                self.assertTrue(running["old"])
                self.assertEqual(gateway["release"], "a")

    def test_unknown_standby_state_blocks_switch(self):
        for failure in ("missing_standby_activity", "invalid_standby_pending"):
            with self.subTest(failure=failure):
                phase, events, running, _ = self.simulate_overlap(failure)
                self.assertEqual(phase, "recovery_required")
                self.assertNotIn(("gateway.sock", "switch-live"), events)
                self.assertNotIn(("old.sock", "stop"), events)
                self.assertTrue(running["old"])

    def test_overlap_switches_before_old_stop_without_global_hold(self):
        phase, events, running, gateway = self.simulate_overlap()
        self.assertEqual(phase, "serving")
        self.assertTrue(running["new"])
        self.assertFalse(running["old"])
        self.assertEqual(gateway["management_release"], "b")
        self.assertLess(events.index(("gateway.sock", "switch-live")), events.index(("old.sock", "stop")))
        self.assertLess(events.index(("old.sock", "stop")), events.index(("new.sock", "activate-background")))
        self.assertNotIn(("gateway.sock", "hold"), events)

    def test_overlap_busy_drain_rolls_back_before_stop(self):
        phase, events, running, gateway = self.simulate_overlap("busy")
        self.assertEqual(phase, "aborted_old_serving")
        self.assertTrue(running["old"])
        self.assertFalse(running["new"])
        self.assertEqual(gateway["release"], "a")
        self.assertIn(("gateway.sock", "rollback-live"), events)
        self.assertNotIn(("old.sock", "stop"), events)

    def test_overlap_ambiguous_switch_or_stop_requires_recovery(self):
        for failure in ["lost_switch", "lost_stop"]:
            with self.subTest(failure=failure):
                phase, events, _, _ = self.simulate_overlap(failure)
                self.assertEqual(phase, "recovery_required")
                self.assertNotIn(("gateway.sock", "rollback-live"), events)
                self.assertNotIn(("old.sock", "resume"), events)

    def test_overlap_candidate_domain_mismatch_never_switches(self):
        phase, events, running, gateway = self.simulate_overlap("domain")
        self.assertEqual(phase, "recovery_required")
        self.assertTrue(running["old"])
        self.assertTrue(running["new"])
        self.assertEqual(gateway["release"], "a")
        self.assertNotIn(("gateway.sock", "switch-live"), events)
        self.assertNotIn(("new.sock", "stop"), events)

    def test_management_preheld_requires_overlap_cli_before_work(self):
        argv = ["upgrade", "--management-preheld"]
        for name in ("old-container", "new-container", "check-container", "old-release", "new-release",
                     "old-control", "new-control", "gateway-control", "new-target", "journal"):
            argv.extend(["--" + name, "unused-" + name])
        with patch.object(sys, "argv", argv), patch.object(sys, "stderr", io.StringIO()) as stderr, \
             patch.object(upgrade, "release") as release:
            with self.assertRaises(SystemExit): upgrade.main()
            self.assertIn("--management-preheld requires --mode overlap", stderr.getvalue())
            release.assert_not_called()

    def test_overlap_preheld_resumes_management_only_after_standby_ready(self):
        phase, events, running, gateway = self.simulate_overlap(management_preheld=True)
        self.assertEqual(phase, "serving")
        self.assertTrue(running["new"])
        self.assertFalse(running["old"])
        self.assertEqual(gateway["management_release"], "b")
        self.assertFalse(gateway["management_held"])
        resume = events.index(("gateway.sock", "resume-management"))
        self.assertLess(events.index(("new.sock", "status")), resume)
        self.assertLess(resume, events.index(("old.sock", "pause-background")))
        self.assertLess(events.index(("old.sock", "pause-background")), events.index(("gateway.sock", "switch-live")))
        self.assertLess(events.index(("gateway.sock", "switch-live")), events.index(("old.sock", "stop")))
        self.assertNotIn(("gateway.sock", "hold"), events)

    def test_overlap_management_hold_must_match_explicit_flag(self):
        for management_preheld, initial_held in [(True, False), (False, True)]:
            with self.subTest(management_preheld=management_preheld):
                phase, events, running, _ = self.simulate_overlap(
                    management_preheld=management_preheld, initial_management_held=initial_held)
                self.assertEqual(phase, "recovery_required" if management_preheld else None)
                self.assertTrue(running["old"])
                self.assertFalse(running["new"])
                self.assertNotIn(("check", "start"), events)
                self.assertNotIn(("new", "start"), events)
                self.assertNotIn(("gateway.sock", "resume-management"), events)

    def test_overlap_preheld_failures_leave_recovery_to_wrapper(self):
        for failure in ["preflight", "domain", "lost_resume", "busy", "lost_switch", "lost_stop", "lost_activate"]:
            with self.subTest(failure=failure):
                phase, events, _, _ = self.simulate_overlap(failure, management_preheld=True)
                self.assertEqual(phase, "recovery_required")
                self.assertNotIn(("old.sock", "resume"), events)
                self.assertNotIn(("gateway.sock", "rollback-live"), events)
                self.assertNotIn(("new.sock", "stop"), events)
                self.assertLessEqual(events.count(("gateway.sock", "resume-management")), 1)
                self.assertLessEqual(events.count(("new.sock", "activate-management")), 1)
                if failure in ("preflight", "domain"):
                    self.assertNotIn(("gateway.sock", "resume-management"), events)
                if failure == "lost_resume":
                    self.assertNotIn(("old.sock", "pause-background"), events)
                    self.assertNotIn(("gateway.sock", "switch-live"), events)

    def test_overlap_independent_budgets_default_to_legacy_drain(self):
        for option in ("inference_seconds", "background_seconds", "rollback_seconds"):
            with self.subTest(option=option):
                phase, _, _, _ = self.simulate_overlap(overrides={option: None})
                self.assertEqual(phase, "serving")
        phase, _, _, _ = self.simulate_overlap("busy", overrides={"inference_seconds": 3})
        self.assertEqual(phase, "aborted_old_serving")
        self.assertAlmostEqual(self.overlap_clock.now, 3)
        phase, _, _, _ = self.simulate_overlap("background_busy", overrides={"background_seconds": 4})
        self.assertEqual(phase, "aborted_old_serving")
        self.assertAlmostEqual(self.overlap_clock.now, 4)

    def test_overlap_rollback_long_candidate_is_left_running(self):
        phase, events, running, gateway = self.simulate_overlap("rollback_busy",
            overrides={"background_seconds": 2, "rollback_seconds": 7})
        self.assertEqual(phase, "recovery_required")
        self.assertTrue(running["old"])
        self.assertTrue(running["new"])
        self.assertEqual(gateway["release"], "a")
        self.assertFalse(gateway["management_held"])
        self.assertAlmostEqual(self.overlap_clock.now, 9)
        self.assertNotIn(("new.sock", "stop"), events)
        self.assertNotIn(("old.sock", "stop"), events)

    def test_overlap_lost_hold_reply_recovers_before_stopping_old(self):
        phase, events, running, gateway = self.simulate_overlap("lost_hold")
        self.assertEqual(phase, "aborted_old_serving")
        self.assertTrue(running["old"])
        self.assertFalse(gateway["management_held"])
        self.assertEqual(gateway["release"], "a")
        self.assertNotIn(("old.sock", "stop"), events)

    def test_overlap_management_drains_and_hold_call_share_one_deadline(self):
        phase, events, running, gateway = self.simulate_overlap("budget",
            overrides={"drain_seconds": 1, "start_seconds": 2},
            costs={("gateway.sock", "hold-management"): 0.4,
                   ("gateway.sock", "status"): 0.4, ("old.sock", "status"): 0.4})
        self.assertEqual(phase, "aborted_old_serving")
        self.assertTrue(running["old"])
        self.assertFalse(gateway["management_held"])
        self.assertNotIn(("old.sock", "stop"), events)
        hold_ends = [end for key, end in self.overlap_deadlines if key == ("gateway.sock", "hold-management")]
        self.assertEqual(len(hold_ends), 1)
        self.assertIn((("gateway.sock", "status"), hold_ends[0]), self.overlap_deadlines)

    def test_overlap_inspect_overrun_cannot_stop_or_promote_twice(self):
        phase, events, _, _ = self.simulate_overlap("inspect_timeout",
            costs={("old", "inspect"): 0.03})
        self.assertEqual(phase, "recovery_required")
        self.assertNotIn(("old.sock", "resume"), events)
        self.assertNotIn(("new.sock", "activate-management"), events)

    def test_overlap_preheld_rejects_missing_expired_future_and_nonfinite_origin(self):
        for since in (None, 1999999800, 2000000001, float("nan"), float("inf")):
            with self.subTest(since=since):
                phase, events, running, _ = self.simulate_overlap(management_preheld=True,
                    overrides={"management_held_since": since, "expect_failure": True})
                self.assertEqual(phase, "recovery_required")
                self.assertTrue(running["old"])
                self.assertFalse(running["new"])
                self.assertNotIn(("check", "start"), events)
                self.assertNotIn(("gateway.sock", "resume-management"), events)

    def test_overlap_preheld_elapsed_time_is_not_restarted(self):
        phase, events, _, _ = self.simulate_overlap(management_preheld=True,
            overrides={"management_held_since": 1999999916, "start_seconds": 2,
                       "expect_failure": True}, costs={("check", "start"): 1.1})
        self.assertEqual(phase, "recovery_required")
        self.assertNotIn(("new", "start"), events)
        self.assertNotIn(("gateway.sock", "resume-management"), events)

    def test_overlap_preheld_initial_status_uses_conservative_remaining_queue(self):
        phase, events, _, _ = self.simulate_overlap(management_preheld=True,
            overrides={"management_held_since": 1999999989.96, "expect_failure": True},
            costs={("gateway.sock", "status"): 0.015})
        self.assertEqual(phase, "recovery_required")
        initial_end = self.overlap_deadlines[0][1]
        self.assertGreater(initial_end, 0)
        self.assertLess(initial_end, 0.011)
        self.assertNotIn(("check", "start"), events)

    def test_overlap_preheld_second_hold_has_a_separate_deadline(self):
        phase, events, _, gateway = self.simulate_overlap(management_preheld=True,
            overrides={"drain_seconds": 1, "start_seconds": 20,
                       "management_held_since": 1999999970},
            costs={("check", "start"): 10, ("new", "start"): 10,
                   ("old.sock", "pause-background"): 19, ("old.sock", "stop"): 3,
                   ("new.sock", "activate-management"): 19})
        self.assertEqual(phase, "serving")
        self.assertFalse(gateway["management_held"])
        self.assertGreater(self.overlap_clock.now, 60)
        self.assertEqual(events.count(("gateway.sock", "resume-management")), 2)

    def test_cli_rejects_nonpositive_and_nonfinite_budgets_before_work(self):
        base = ["upgrade"]
        for name in ("old-container", "new-container", "check-container", "old-release", "new-release",
                     "old-control", "new-control", "gateway-control", "new-target", "journal"):
            base.extend(["--" + name, "unused-" + name])
        for name in ("drain", "start", "inference", "background", "rollback"):
            for value in ("0", "-1", "nan", "inf"):
                with self.subTest(name=name, value=value), patch.object(sys, "argv", base + ["--" + name + "-seconds", value]), \
                     patch.object(sys, "stderr", io.StringIO()), patch.object(upgrade, "release") as release:
                    with self.assertRaises(SystemExit):
                        upgrade.main()
                    release.assert_not_called()

    def test_control_and_docker_use_the_remaining_absolute_deadline(self):
        clock = FakeClock()
        with patch.object(upgrade.time, "monotonic", clock.monotonic), \
             patch.object(upgrade, "UnixHTTP") as connection, patch.object(upgrade.subprocess, "run") as run, \
             patch.object(upgrade.threading, "Timer") as timer:
            connection.return_value.getresponse.return_value.status = 200
            connection.return_value.getresponse.return_value.read.return_value = b'{}'
            run.return_value.returncode = 0
            run.return_value.stdout = '[{"State": {"Running": true}}]'
            deadline = upgrade.Deadline.after(0.7)
            clock.sleep(0.2)
            upgrade.call("control.sock", deadline=deadline)
            self.assertAlmostEqual(connection.call_args.kwargs["timeout"], 0.5)
            self.assertAlmostEqual(timer.call_args.args[0], 0.5)
            timer.return_value.cancel.assert_called_once()
            upgrade.inspect("container", deadline=deadline)
            self.assertAlmostEqual(run.call_args.kwargs["timeout"], 0.5)
            clock.sleep(0.6)
            with self.assertRaises(TimeoutError):
                upgrade.call("control.sock", "stop", deadline=deadline)
            self.assertEqual(connection.call_count, 1)

    def test_ready_probe_slow_response_is_interrupted_at_absolute_deadline(self):
        clock = FakeClock()
        with patch.object(upgrade.time, "monotonic", clock.monotonic), \
             patch.object(upgrade.http.client, "HTTPConnection") as connection, \
             patch.object(upgrade.threading, "Timer") as timer:
            conn = connection.return_value
            conn.getresponse.return_value.status = 200

            def slow_read(_limit):
                clock.sleep(1.1)
                # Simulate the watchdog firing while the server keeps sending
                # bytes often enough to evade a socket inactivity timeout.
                timer.call_args.args[1]()
                return b'{"release":"b"}'

            conn.getresponse.return_value.read.side_effect = slow_read
            with self.assertRaises(TimeoutError):
                upgrade.ready_target("http://127.0.0.1:7865", "b", upgrade.Deadline.after(1))
            conn.sock.shutdown.assert_called_once_with(upgrade.socket.SHUT_RDWR)
            conn.close.assert_called_once()
            timer.return_value.cancel.assert_called_once()

    def test_ready_probe_checks_response_identity(self):
        clock = FakeClock()
        with patch.object(upgrade.time, "monotonic", clock.monotonic), \
             patch.object(upgrade.http.client, "HTTPConnection") as connection, \
             patch.object(upgrade.threading, "Timer"):
            conn = connection.return_value
            conn.getresponse.return_value.status = 200
            conn.getresponse.return_value.read.return_value = b'{"release":"other"}'
            self.assertFalse(upgrade.ready_target("http://127.0.0.1:7865", "b", upgrade.Deadline.after(1)))

    def test_ready_probe_requires_live_ready_and_release_header(self):
        clock = FakeClock()
        for body, header, expected in ((b'{"release":"b","ready":true}', "b", True),
                                        (b'{"release":"b","ready":false}', "b", False),
                                        (b'{"release":"b","ready":true}', "other", False),
                                        (b'{"release":"b"}', "b", False)):
            with self.subTest(body=body, header=header), patch.object(upgrade.time, "monotonic", clock.monotonic), \
                 patch.object(upgrade.http.client, "HTTPConnection") as connection, patch.object(upgrade.threading, "Timer"):
                response = connection.return_value.getresponse.return_value
                response.status = 200
                response.read.return_value = body
                response.getheader.return_value = header
                self.assertEqual(upgrade.ready_target("http://127.0.0.1:7865", "b", upgrade.Deadline.after(1)), expected)

    def test_overlap_ack_without_confirmed_live_switch_never_rolls_back(self):
        for failure in ("ignored_switch", "unknown_old_route", "missing_relay_count", "wrong_route_target"):
            with self.subTest(failure=failure):
                phase, events, running, _ = self.simulate_overlap(failure)
                self.assertEqual(phase, "recovery_required")
                self.assertTrue(running["old"])
                self.assertNotIn(("gateway.sock", "rollback-live"), events)
                self.assertNotIn(("old.sock", "stop"), events)

    def test_overlap_owner_or_commit_uncertainty_forbids_automatic_recovery(self):
        for failure in ("old_owner_lost", "uncertain_old", "uncertain_quiesce"):
            with self.subTest(failure=failure):
                phase, events, running, _ = self.simulate_overlap(failure)
                self.assertEqual(phase, "recovery_required")
                self.assertTrue(running["old"])
                self.assertTrue(running["new"])
                self.assertNotIn(("old.sock", "resume"), events)
                self.assertNotIn(("gateway.sock", "rollback-live"), events)
                self.assertNotIn(("old.sock", "stop"), events)

    def test_overlap_legacy_status_without_new_config_fields_remains_supported(self):
        phase, _, _, _ = self.simulate_overlap(overrides={"legacy_status": True})
        self.assertEqual(phase, "serving")

    def test_overlap_unconfirmed_background_pause_never_switches(self):
        phase, events, _, _ = self.simulate_overlap("ignored_background_pause")
        self.assertEqual(phase, "aborted_old_serving")
        self.assertNotIn(("gateway.sock", "switch-live"), events)

    def test_overlap_unconfirmed_promotion_or_management_switch_cannot_report_serving(self):
        for failure in ("wrong_promoted_release", "ignored_management_switch"):
            with self.subTest(failure=failure):
                phase, events, _, gateway = self.simulate_overlap(failure)
                self.assertEqual(phase, "recovery_required")
                self.assertNotIn(("gateway.sock", "complete"), events)
                self.assertNotIn(("old.sock", "resume"), events)
                self.assertTrue(gateway["management_held"])

    def test_overlap_dirty_candidate_exit_cannot_report_clean_abort(self):
        phase, _, _, _ = self.simulate_overlap("dirty_candidate_exit")
        self.assertEqual(phase, "recovery_required")

    def test_overlap_pending_configuration_resumes_old_then_flushes_after_candidate_exit(self):
        phase, events, running, _ = self.simulate_overlap("old_pending")
        self.assertEqual(phase, "aborted_old_serving")
        self.assertTrue(running["old"])
        self.assertFalse(running["new"])
        self.assertNotIn(("old.sock", "stop"), events)
        candidate_stop = events.index(("new.sock", "stop"))
        old_resumes = [i for i, event in enumerate(events) if event == ("old.sock", "resume")]
        self.assertLess(old_resumes[0], candidate_stop)
        self.assertGreater(old_resumes[-1], candidate_stop)
        self.assertFalse(self.overlap_journal["observations"]["old"]["config_write_pending"])

    def test_overlap_pending_configuration_flush_failure_requires_recovery(self):
        phase, events, running, _ = self.simulate_overlap("pending_flush_fails")
        self.assertEqual(phase, "recovery_required")
        self.assertTrue(running["old"])
        self.assertFalse(running["new"])
        self.assertNotIn(("old.sock", "stop"), events)
        self.assertTrue(self.overlap_journal["observations"]["old"]["config_write_pending"])

    def test_overlap_journal_contains_phase_timing_and_whitelisted_confirmations(self):
        self.simulate_overlap()
        journal = self.overlap_journal
        self.assertEqual(journal["phase"], "serving")
        self.assertEqual(journal["history"][-1]["phase"], "serving")
        self.assertIn("old_exited", [event["phase"] for event in journal["history"]])
        self.assertTrue(all(event["elapsed_seconds"] >= 0 for event in journal["history"]))
        self.assertEqual(journal["observations"]["gateway"]["release"], "b")
        self.assertEqual(set(journal["observations"]["gateway"]["releases"]), {"b"})
        self.assertFalse(journal["observations"]["old_container"]["Running"])
        self.assertTrue(journal["observations"]["new"]["background_owner"])
        self.assertNotIn("target", json.dumps(journal["observations"]))

    def test_overlap_preflight_status_calls_are_bounded_before_any_mutation(self):
        phase, events, _, _ = self.simulate_overlap(overrides={"expect_failure": True},
            costs={("gateway.sock", "status"): 0.03})
        self.assertIsNone(phase)
        self.assertNotIn(("check", "start"), events)
        self.assertTrue(self.overlap_deadlines)

    def test_default_deployment_lock_does_not_change_with_journal(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = ["upgrade"]
            for name in ("old-container", "new-container", "check-container", "old-release", "new-release",
                         "old-control", "new-control", "new-target"):
                base.extend(["--"+name, "unused-"+name])
            gateway = str(Path(tmp) / "gateway.sock")
            base.extend(["--gateway-control", gateway])
            stable_lock = Path(gateway + ".upgrade.lock")
            for journal in ("first.json", "second.json"):
                with patch.object(sys, "argv", base + ["--journal", str(Path(tmp) / journal)]), \
                     patch.object(upgrade, "release") as release:
                    upgrade.main()
                    release.assert_called_once()
                    self.assertTrue(stable_lock.exists())
                    self.assertFalse(Path(str(Path(tmp) / journal) + ".lock").exists())
            with stable_lock.open("a") as held:
                upgrade.fcntl.flock(held, upgrade.fcntl.LOCK_EX | upgrade.fcntl.LOCK_NB)
                with patch.object(sys, "argv", base + ["--journal", str(Path(tmp) / "third.json")]), \
                     patch.object(upgrade, "release") as release:
                    with self.assertRaises(BlockingIOError): upgrade.main()
                    release.assert_not_called()


if __name__ == "__main__":
    unittest.main()
