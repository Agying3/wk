#!/usr/bin/env python3
"""Synthetic outer-commit faults; this does not execute a production wrapper.

Run offline with python3 scripts/test-overlap-pointer.py. Fixtures use the real
gateway/business control and Docker inspect schemas, but the two pointer values
and supervisor selection are explicitly normalized synthetic release strings.
No service, provider, Docker daemon or deployment files are accessed.
"""
from copy import deepcopy
import io
import json
import sys
import unittest
from unittest.mock import patch

from overlap_observation import Expectation, StabilityGate, evaluate_observation, main


def expected(**changes):
    values = dict(old_release="old-release", new_release="new-release", coordination_domain="synthetic-domain",
                  new_target="http://127.0.0.1:17864", old_container_id="old-container-immutable-id",
                  new_container_id="new-container-immutable-id", required_probes=("local", "gateway"))
    values.update(changes)
    return Expectation(**values)


def fixture(now=1000):
    contract = expected()
    old, new = contract.old_release, contract.new_release
    business = {"release": new, "mode": "overlap", "overlap_protocol": 1, "ready": True,
                "coordination_domain": contract.coordination_domain, "background_owner": True,
                "paused": False, "background_paused": False, "active": 0, "background": 0,
                "management_commit_uncertain": False, "config_write_pending": False}
    containers = {}
    for release, identity, running, started in ((old, contract.old_container_id, False, "2026-12-16T00:00:01Z"),
                                                (new, contract.new_container_id, True, "2026-12-16T00:10:01Z")):
        containers[release] = {"Id": identity, "RestartCount": 0,
                               "State": {"Running": running, "Status": "running" if running else "exited",
                                         "ExitCode": 0, "StartedAt": started, "Dead": False,
                                         "Restarting": False, "OOMKilled": False},
                               "HostConfig": {"RestartPolicy": {"Name": "no"}}}
    probe = {"observed_at": now - 0.1, "http_status": 200, "ready": True, "release": new, "header_release": new}
    return {"observed_at": now, "pointers": [new, new], "supervisor_release": new,
            "gateway": {"release": new, "management_release": new, "mode": "overlap", "overlap_protocol": 1,
                        "held": False, "management_held": False, "transition": False, "recovery_required": False,
                        "active": 0, "pending": 0, "releases": {
                            new: {"target": contract.new_target, "relay_active": 0, "management_active": 0}}},
            "business_before": {old: None, new: deepcopy(business)},
            "business_after": {old: None, new: deepcopy(business)},
            "containers_before": deepcopy(containers), "containers_after": deepcopy(containers),
            "process_probe": {"observed_at": now - 0.1, "exit_code": 0},
            "probes": {"local": deepcopy(probe), "gateway": deepcopy(probe)}}


class ObservationTest(unittest.TestCase):
    def assess(self, sample, now=1000):
        return evaluate_observation(sample, expected=expected(), now=now)

    def test_valid_snapshot_is_not_a_completed_stability_window(self):
        sample = fixture()
        original = deepcopy(sample)
        with patch("builtins.open", side_effect=AssertionError("pure verification opened a file")):
            report = self.assess(sample)
        self.assertTrue(report["ok"])
        self.assertEqual(report["scope"], "snapshot_only")
        self.assertNotIn("stable", report)
        self.assertEqual(sample, original)
        self.assertFalse(StabilityGate(expected()).observe(sample, now=1000)["stable"])

    def test_simulated_outer_commit_interrupted_between_two_pointers(self):
        # The controller has completed the handoff. This synthetic outer commit
        # changes one normalized pointer and then fails; no real files are used.
        sample = fixture()
        old, new = expected().old_release, expected().new_release
        sample["pointers"], sample["supervisor_release"] = [new, old], old
        report = self.assess(sample)
        self.assertIn("commit.pointers_incomplete", report["reasons"])
        self.assertIn("commit.supervisor_mismatch", report["reasons"])
        sample["pointers"] = [new, new]
        self.assertFalse(self.assess(sample)["ok"])
        sample["supervisor_release"] = new
        self.assertTrue(self.assess(sample)["ok"])

    def test_same_release_different_container_id_is_rejected(self):
        for release in (expected().old_release, expected().new_release):
            sample = fixture()
            for phase in ("before", "after"):
                sample["containers_" + phase][release]["Id"] = "replacement-with-same-release"
            self.assertFalse(self.assess(sample)["ok"])
        with self.assertRaises(ValueError):
            expected(new_container_id=expected().old_container_id)

    def test_old_container_must_be_exited_with_a_clean_exit(self):
        for mutation in ({"Running": True, "Status": "running"}, {"Status": "created"},
                         {"ExitCode": 137}, {"Restarting": True}, {"OOMKilled": True}):
            with self.subTest(mutation=mutation):
                sample = fixture()
                sample["containers_after"][expected().old_release]["State"].update(mutation)
                self.assertFalse(self.assess(sample)["ok"])
        sample = fixture()
        sample["containers_after"][expected().old_release]["HostConfig"]["RestartPolicy"]["Name"] = "always"
        self.assertFalse(self.assess(sample)["ok"])

    def test_old_or_third_business_owner_cannot_be_ignored(self):
        sample = fixture()
        sample["business_after"][expected().old_release] = deepcopy(sample["business_after"][expected().new_release])
        self.assertIn("business.old_still_observable", self.assess(sample)["reasons"])
        sample = fixture()
        sample["business_after"]["third-release"] = deepcopy(sample["business_after"][expected().new_release])
        self.assertIn("business.inventory_mismatch", self.assess(sample)["reasons"])
        sample = fixture()
        sample["business_after"][expected().new_release]["background_owner"] = False
        self.assertIn("business.owner_or_readiness", self.assess(sample)["reasons"])

    def test_pending_fence_or_unready_business_vetoes_either_side_of_probe(self):
        for phase in ("before", "after"):
            for key, value in (("config_write_pending", True), ("management_commit_uncertain", True),
                               ("paused", True), ("background_paused", True), ("ready", False),
                               ("coordination_domain", "wrong-domain"), ("active", -1)):
                with self.subTest(phase=phase, key=key):
                    sample = fixture()
                    sample["business_" + phase][expected().new_release][key] = value
                    self.assertFalse(self.assess(sample)["ok"])

    def test_legacy_protocol_one_may_omit_new_persistence_flags(self):
        sample = fixture()
        for phase in ("before", "after"):
            for key in ("management_commit_uncertain", "config_write_pending"):
                del sample["business_" + phase][expected().new_release][key]
        self.assertTrue(self.assess(sample)["ok"])

    def test_gateway_transition_unknown_accounting_pending_and_wrong_target_veto(self):
        mutations = [lambda g: g.update(transition=True), lambda g: g.update(held=True),
                     lambda g: g.update(management_held=True), lambda g: g.update(recovery_required=True),
                     lambda g: g.update(pending=1), lambda g: g.update(management_release="old-release"),
                     lambda g: g["releases"][expected().new_release].update(unknown=True),
                     lambda g: g["releases"][expected().new_release].update(relay_active=None),
                     lambda g: g["releases"][expected().new_release].update(target="http://127.0.0.1:1"),
                     lambda g: g["releases"].update({"old-release": {"relay_active": 0, "management_active": 0}})]
        for mutate in mutations:
            with self.subTest(mutate=mutate):
                sample = fixture()
                mutate(sample["gateway"])
                self.assertFalse(self.assess(sample)["ok"])

    def test_live_work_does_not_need_to_be_zero_after_handoff(self):
        sample = fixture()
        sample["gateway"]["active"] = 4
        sample["gateway"]["releases"][expected().new_release]["relay_active"] = 4
        for phase in ("before", "after"):
            sample["business_" + phase][expected().new_release].update(active=4, background=2)
        self.assertTrue(self.assess(sample)["ok"])

    def test_required_probes_must_be_current_successful_and_identified(self):
        for key, value in (("http_status", 503), ("ready", False), ("release", "old-release"),
                           ("header_release", "other-instance"), ("observed_at", 990), ("observed_at", 1001)):
            with self.subTest(key=key, value=value):
                sample = fixture()
                sample["probes"]["gateway"][key] = value
                self.assertFalse(self.assess(sample)["ok"])
        for process in ({"observed_at": 1000, "exit_code": 1}, {"observed_at": 990, "exit_code": 0}):
            sample = fixture()
            sample["process_probe"] = process
            self.assertFalse(self.assess(sample)["ok"])
        sample = fixture()
        del sample["probes"]["gateway"]
        self.assertFalse(self.assess(sample)["ok"])

    def test_container_lifetime_must_not_change_between_probe_brackets(self):
        for release in (expected().old_release, expected().new_release):
            for key, value in (("StartedAt", "2026-12-16T01:00:01Z"), ("RestartCount", 1)):
                sample = fixture()
                container = sample["containers_after"][release]
                (container["State"] if key == "StartedAt" else container)[key] = value
                self.assertIn("container.changed_during_probes", self.assess(sample)["reasons"])

    def test_explicit_lifetime_anchor_survives_monitor_restart(self):
        sample = fixture()
        contract = expected(old_started_at="2026-12-16T00:00:00Z")
        self.assertFalse(evaluate_observation(sample, expected=contract, now=1000)["ok"])

    def test_malformed_or_boolean_counts_never_pass(self):
        for sample in (None, {}, {"observed_at": float("nan")}):
            self.assertFalse(self.assess(sample)["ok"])
        sample = fixture()
        sample["gateway"]["active"] = False
        self.assertFalse(self.assess(sample)["ok"])


class WindowTest(unittest.TestCase):
    def test_300_seconds_are_simulated_without_sleep(self):
        gate = StabilityGate(expected())
        for second in range(0, 301, 10):
            report = gate.observe(fixture(1000 + second), now=1000 + second)
            self.assertEqual(report["stable"], second == 300)
        self.assertEqual(report["elapsed_seconds"], 300)

    def test_one_failed_probe_restarts_the_entire_window(self):
        gate = StabilityGate(expected())
        for second in range(0, 461, 10):
            sample = fixture(1000 + second)
            if second == 150:
                sample["probes"]["local"]["http_status"] = 503
            report = gate.observe(sample, now=1000 + second)
            self.assertEqual(report["stable"], second == 460)
        self.assertEqual(report["elapsed_seconds"], 300)

    def test_monitor_restart_does_not_restore_previous_success(self):
        gate = StabilityGate(expected())
        for second in range(0, 301, 10):
            report = gate.observe(fixture(1000 + second), now=1000 + second)
        self.assertTrue(report["stable"])
        restarted = StabilityGate(expected())
        report = restarted.observe(fixture(1301), now=1301)
        self.assertFalse(report["stable"])
        self.assertEqual(report["elapsed_seconds"], 0)

    def test_collection_gap_and_replayed_sample_do_not_fill_window(self):
        gate = StabilityGate(expected())
        gate.observe(fixture(1000), now=1000)
        report = gate.observe(fixture(1300), now=1300)
        self.assertFalse(report["stable"])
        self.assertTrue(report["window_restarted_for_gap"])
        self.assertEqual(report["elapsed_seconds"], 0)
        replay = fixture(1300)
        report = gate.observe(replay, now=1301)
        self.assertIn("window.sample_replayed", report["reasons"])

    def test_same_container_restarted_during_window_is_not_a_new_baseline(self):
        gate = StabilityGate(expected())
        gate.observe(fixture(1000), now=1000)
        for now in (1001, 1002):
            sample = fixture(now)
            for phase in ("before", "after"):
                sample["containers_" + phase][expected().old_release]["State"]["StartedAt"] = "2026-12-16T01:00:01Z"
            report = gate.observe(sample, now=now)
            self.assertIn("window.container_lifetime_changed", report["reasons"])
            self.assertFalse(report["stable"])

    def test_clock_regression_is_a_veto(self):
        gate = StabilityGate(expected())
        gate.observe(fixture(1000), now=1000)
        report = gate.observe(fixture(999), now=999)
        self.assertIn("window.clock_not_advancing", report["reasons"])


class OfflineCLITest(unittest.TestCase):
    def invoke(self, receipt):
        output = io.StringIO()
        with patch.object(sys, "stdin", io.StringIO(json.dumps(receipt))), patch.object(sys, "stdout", output):
            result = main([])
        return result, json.loads(output.getvalue())

    def test_snapshot_and_window_receipts_are_distinct(self):
        contract = dict(expected().__dict__)
        code, report = self.invoke({"expected": contract, "now": 1000, "observation": fixture()})
        self.assertEqual(code, 0)
        self.assertEqual(report["scope"], "snapshot_only")
        frames = [{"now": 1000 + second, "observation": fixture(1000 + second)} for second in range(0, 301, 10)]
        code, report = self.invoke({"expected": contract, "samples": frames})
        self.assertEqual(code, 0)
        self.assertTrue(report["stable"])
        sample = fixture()
        sample["pointers"][0] = expected().old_release
        code, report = self.invoke({"expected": contract, "now": 1000, "observation": sample})
        self.assertEqual(code, 1)
        self.assertIn("commit.pointers_incomplete", report["reasons"])

    def test_invalid_receipt_does_not_echo_raw_input(self):
        code, report = self.invoke({"expected": {"not_a_private_schema": "DO_NOT_ECHO"}})
        self.assertEqual(code, 2)
        self.assertEqual(report, {"ok": False, "reasons": ["input.invalid"]})


if __name__ == "__main__":
    unittest.main()
