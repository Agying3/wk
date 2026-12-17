#!/usr/bin/env python3
"""Offline overlap handoff verification. No network, Docker or write operations.

The caller supplies two *normalized release strings* as ``pointers`` and the
supervisor's normalized ``supervisor_release``; this module does not parse any
private deployment files or claim to execute a deployment wrapper.

Each observation contains observed_at (the collector's monotonic completion
time), gateway (the actual /status schema), business_before/business_after and
containers_before/containers_after (maps keyed by old/new release), process_probe
{observed_at, exit_code} from a fresh in-container wb2api -healthcheck execution,
and probes {name: {observed_at, http_status, ready, release, header_release}} from
fresh /readyz reads. The old business status must be None after clean exit.
Container values are Docker inspect objects, limited to Id, RestartCount,
State{Status,Running,StartedAt,ExitCode,Restarting,Dead,OOMKilled} and
HostConfig.RestartPolicy.Name. Optional false State flags may be omitted.

Acquisition must bracket probes with the before/after snapshots and inventory
all deployment members. This checks the supplied scope, not unknown hosts,
unobserved history, data integrity, request settlement or supervisor internals.
Missing new persistence flags retain protocol-1 compatibility (false).

CLI input is {expected: {...}, now: <monotonic>, observation: {...}} for one
snapshot, or {expected: {...}, samples: [{now: ..., observation: {...}}, ...]}
for a complete stability window. It only reads JSON and emits static reason
codes. A new monitor must construct a new StabilityGate; no prior successful
window is restored. Optional expected start timestamps preserve lifetime
anchors across monitor restarts when supplied by the handoff collector.
"""
import argparse
from collections.abc import Mapping
from dataclasses import dataclass
import json
import math
import sys


def _number(value):
    try:
        return type(value) in (int, float) and math.isfinite(value)
    except OverflowError:
        return False


def _count(value):
    return type(value) is int and value >= 0


def _text(value):
    return isinstance(value, str) and bool(value) and value.strip() == value


@dataclass(frozen=True)
class Expectation:
    old_release: str
    new_release: str
    coordination_domain: str
    new_target: str
    old_container_id: str
    new_container_id: str
    required_probes: tuple = ("local",)
    old_started_at: str = None
    new_started_at: str = None

    def __post_init__(self):
        fields = (self.old_release, self.new_release, self.coordination_domain,
                  self.new_target, self.old_container_id, self.new_container_id)
        if (not all(_text(value) for value in fields) or self.old_release == self.new_release
                or self.old_container_id == self.new_container_id
                or not isinstance(self.required_probes, (tuple, list)) or not self.required_probes
                or not all(_text(value) for value in self.required_probes)
                or len(set(self.required_probes)) != len(self.required_probes)
                or any(value is not None and not _text(value) for value in (self.old_started_at, self.new_started_at))):
            raise ValueError("invalid observation expectation")
        object.__setattr__(self, "required_probes", tuple(self.required_probes))


def _fingerprints(observation, expected):
    containers = observation["containers_after"]
    return tuple((containers[release]["Id"], containers[release]["State"]["StartedAt"],
                  containers[release]["RestartCount"])
                 for release in (expected.old_release, expected.new_release))


def evaluate_observation(observation, *, expected, now, max_age_seconds=5):
    """Return a current snapshot decision; success is not a stability window.

    All reasons are static codes. Input objects are neither mutated nor echoed.
    Any nonempty old business status, running old container, uncertain owner,
    persistence fence, incomplete commit or failed/stale probe is a veto.
    """
    if not isinstance(expected, Expectation) or not _number(max_age_seconds) or max_age_seconds <= 0:
        raise ValueError("invalid observation configuration")
    reasons = set()

    def reject(code):
        reasons.add(code)

    def mapping(value, code):
        if not isinstance(value, Mapping):
            reject(code)
            return {}
        return value

    def fresh(stamp, code):
        if not (_number(now) and _number(stamp) and 0 <= now - stamp <= max_age_seconds):
            reject(code)

    sample = mapping(observation, "observation.missing")
    stamp = sample.get("observed_at")
    fresh(stamp, "observation.stale_or_invalid_time")
    pointers = sample.get("pointers")
    if (not isinstance(pointers, (tuple, list)) or len(pointers) != 2
            or any(not _text(value) or value != expected.new_release for value in pointers)):
        reject("commit.pointers_incomplete")
    if sample.get("supervisor_release") != expected.new_release:
        reject("commit.supervisor_mismatch")

    gateway = mapping(sample.get("gateway"), "gateway.missing")
    if gateway.get("mode") != "overlap" or type(gateway.get("overlap_protocol")) is not int or gateway.get("overlap_protocol") != 1:
        reject("gateway.protocol")
    if gateway.get("release") != expected.new_release or gateway.get("management_release") != expected.new_release:
        reject("gateway.release")
    if any(gateway.get(key) is not False for key in ("held", "management_held", "transition", "recovery_required")):
        reject("gateway.fenced_or_transitioning")
    if not _count(gateway.get("pending")) or gateway["pending"] != 0:
        reject("gateway.pending")
    if not _count(gateway.get("active")):
        reject("gateway.counts_unknown")
    routes = mapping(gateway.get("releases"), "gateway.routes_missing")
    if set(routes) != {expected.new_release}:
        reject("gateway.members")
    route = mapping(routes.get(expected.new_release), "gateway.active_route_missing")
    if route.get("target") != expected.new_target:
        reject("gateway.target")
    if route.get("unknown", False) is not False or any(not _count(route.get(key)) for key in ("relay_active", "management_active")):
        reject("gateway.route_accounting_unknown")

    members = {expected.old_release, expected.new_release}
    container_samples = []
    for phase in ("before", "after"):
        businesses = mapping(sample.get("business_" + phase), "business.inventory_missing")
        if set(businesses) != members:
            reject("business.inventory_mismatch")
        if businesses.get(expected.old_release) is not None:
            reject("business.old_still_observable")
        business = mapping(businesses.get(expected.new_release), "business.new_missing")
        if (business.get("release") != expected.new_release or business.get("coordination_domain") != expected.coordination_domain
                or business.get("mode") != "overlap" or type(business.get("overlap_protocol")) is not int
                or business.get("overlap_protocol") != 1):
            reject("business.identity")
        if (business.get("ready") is not True or business.get("background_owner") is not True
                or business.get("paused") is not False or business.get("background_paused") is not False):
            reject("business.owner_or_readiness")
        if any(business.get(key, False) is not False for key in ("management_commit_uncertain", "config_write_pending")):
            reject("business.persistence_pending")
        if any(not _count(business.get(key)) for key in ("active", "background")):
            reject("business.counts_unknown")

        containers = mapping(sample.get("containers_" + phase), "container.inventory_missing")
        container_samples.append(containers)
        if set(containers) != members:
            reject("container.inventory_mismatch")
        for release, identity, running, lifetime in (
                (expected.old_release, expected.old_container_id, False, expected.old_started_at),
                (expected.new_release, expected.new_container_id, True, expected.new_started_at)):
            label = "new" if running else "old"
            container = mapping(containers.get(release), "container." + label + ".missing")
            if container.get("Id") != identity:
                reject("container." + label + ".identity")
            state = mapping(container.get("State"), "container." + label + ".state_missing")
            if state.get("Running") is not running or state.get("Status") != ("running" if running else "exited"):
                reject("container." + label + ".running_state")
            if any(state.get(key, False) is not False for key in ("Restarting", "Dead", "OOMKilled")):
                reject("container." + label + ".unhealthy_state")
            if not _count(state.get("ExitCode")) or state["ExitCode"] != 0:
                reject("container." + label + ".unclean_exit")
            if not _text(state.get("StartedAt")) or state.get("StartedAt", "").startswith("0001-01-01"):
                reject("container." + label + ".lifetime_unknown")
            if lifetime is not None and state.get("StartedAt") != lifetime:
                reject("container." + label + ".lifetime_changed")
            if not _count(container.get("RestartCount")):
                reject("container." + label + ".restart_count_unknown")
            host = mapping(container.get("HostConfig"), "container." + label + ".host_missing")
            policy = mapping(host.get("RestartPolicy"), "container." + label + ".restart_policy_missing")
            if policy.get("Name") not in ("", "no"):
                reject("container." + label + ".restart_policy")
    for release in members:
        before = container_samples[0].get(release, {})
        after = container_samples[1].get(release, {})
        if isinstance(before, Mapping) and isinstance(after, Mapping):
            before_state, after_state = before.get("State", {}), after.get("State", {})
            if (isinstance(before_state, Mapping) and isinstance(after_state, Mapping)
                    and (before.get("Id") != after.get("Id") or before.get("RestartCount") != after.get("RestartCount")
                         or before_state.get("StartedAt") != after_state.get("StartedAt"))):
                reject("container.changed_during_probes")

    process = mapping(sample.get("process_probe"), "probe.process_missing")
    fresh(process.get("observed_at"), "probe.process_stale")
    if type(process.get("exit_code")) is not int or process.get("exit_code") != 0:
        reject("probe.process_failed")
    probes = mapping(sample.get("probes"), "probe.http_missing")
    for name in expected.required_probes:
        probe = mapping(probes.get(name), "probe.required_missing")
        fresh(probe.get("observed_at"), "probe.http_stale")
        if (type(probe.get("http_status")) is not int or probe.get("http_status") != 200 or probe.get("ready") is not True
                or probe.get("release") != expected.new_release or probe.get("header_release") != expected.new_release):
            reject("probe.http_failed_or_wrong_identity")
        if _number(stamp) and _number(probe.get("observed_at")) and probe["observed_at"] > stamp:
            reject("probe.not_bracketed")
    if _number(stamp) and _number(process.get("observed_at")) and process["observed_at"] > stamp:
        reject("probe.not_bracketed")
    return {"ok": not reasons, "reasons": sorted(reasons), "scope": "snapshot_only"}


class StabilityGate:
    """Require fresh, uninterrupted valid samples; never resume a saved window.

    Any probe/commit failure, gap, duplicate sample or clock regression resets
    elapsed time. Container lifetime drift remains a veto against the original
    successful sample (or explicit Expectation anchors), not a new baseline.
    """
    def __init__(self, expected, *, stable_seconds=300, max_gap_seconds=10, max_age_seconds=5):
        if (not isinstance(expected, Expectation) or any(not _number(value) or value <= 0
                for value in (stable_seconds, max_gap_seconds, max_age_seconds))):
            raise ValueError("invalid stability configuration")
        self.expected = expected
        self.stable_seconds = stable_seconds
        self.max_gap_seconds = max_gap_seconds
        self.max_age_seconds = max_age_seconds
        self._started = self._previous_now = self._previous_stamp = None
        self._samples = 0
        self._identity = None

    def observe(self, observation, *, now):
        decision = evaluate_observation(observation, expected=self.expected, now=now, max_age_seconds=self.max_age_seconds)
        reasons = set(decision["reasons"])
        stamp = observation.get("observed_at") if isinstance(observation, Mapping) else None
        gap = False
        if self._previous_now is not None:
            if not _number(now) or now <= self._previous_now:
                reasons.add("window.clock_not_advancing")
            elif now - self._previous_now > self.max_gap_seconds:
                gap = True
            if not _number(stamp) or not _number(self._previous_stamp) or stamp <= self._previous_stamp:
                reasons.add("window.sample_replayed")
            elif stamp - self._previous_stamp > self.max_gap_seconds:
                gap = True
        if decision["ok"]:
            identity = _fingerprints(observation, self.expected)
            if self._identity is None:
                self._identity = identity
            elif identity != self._identity:
                reasons.add("window.container_lifetime_changed")
        if reasons or gap:
            self._started = None
            self._samples = 0
        if not reasons:
            if self._started is None:
                self._started = stamp
            self._samples += 1
        self._previous_now, self._previous_stamp = now, stamp
        elapsed = max(0, stamp - self._started) if not reasons and self._started is not None else 0
        return {"current_ok": not reasons, "stable": not reasons and self._samples >= 2 and elapsed >= self.stable_seconds,
                "elapsed_seconds": elapsed, "accepted_samples": self._samples,
                "window_restarted_for_gap": gap, "reasons": sorted(reasons)}


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--input", default="-", help="offline JSON receipt, or - for stdin")
    parser.add_argument("--stable-seconds", type=float, default=300)
    parser.add_argument("--max-gap-seconds", type=float, default=10)
    parser.add_argument("--max-age-seconds", type=float, default=5)
    args = parser.parse_args(argv)
    try:
        if args.input == "-":
            receipt = json.load(sys.stdin)
        else:
            with open(args.input, encoding="utf-8") as source:
                receipt = json.load(source)
        expected = Expectation(**receipt["expected"])
        if "samples" in receipt:
            gate = StabilityGate(expected, stable_seconds=args.stable_seconds,
                                 max_gap_seconds=args.max_gap_seconds, max_age_seconds=args.max_age_seconds)
            reports = [gate.observe(frame["observation"], now=frame["now"]) for frame in receipt["samples"]]
            result = {"scope": "supplied_stability_window", "reports": reports,
                      "stable": bool(reports) and reports[-1]["stable"]}
            success = result["stable"]
        else:
            result = evaluate_observation(receipt["observation"], expected=expected, now=receipt["now"],
                                          max_age_seconds=args.max_age_seconds)
            success = result["ok"]
    except (KeyError, TypeError, ValueError, OSError):
        print(json.dumps({"ok": False, "reasons": ["input.invalid"]}))
        return 2
    print(json.dumps(result, separators=(",", ":")))
    return 0 if success else 1


if __name__ == "__main__":
    sys.exit(main())
