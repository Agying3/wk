package server

import (
	"fmt"
	"testing"
	"time"
)

func TestRestrictionGateDistinctAccountsRegionsAndWindow(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var gate restrictionGate
	if gate.noteAt("cn", "one", time.Hour, 20, now) || gate.noteAt("cn", "one", time.Hour, 20, now.Add(time.Second)) {
		t.Fatal("a single UID activated cross-account protection")
	}
	if gate.noteAt("global", "other", time.Hour, 20, now) {
		t.Fatal("independent regions were combined")
	}
	if !gate.noteAt("cn", "two", time.Hour, 20, now.Add(2*time.Second)) {
		t.Fatal("two distinct regional accounts did not activate protection")
	}
	if got := gate.remainingAt("cn", now.Add(2*time.Second)); got != 30*time.Second {
		t.Fatalf("initial hold=%s", got)
	}
	if got := gate.remainingAt("global", now.Add(2*time.Second)); got != 0 {
		t.Fatalf("CN hold affected global: %s", got)
	}
	until := now.Add(32 * time.Second)
	gate.noteAt("cn", "in-flight", time.Hour, 20, now.Add(5*time.Second))
	if got := gate.remainingAt("cn", now.Add(5*time.Second)); got != until.Sub(now.Add(5*time.Second)) {
		t.Fatal("in-flight restriction extended active hold")
	}
	var expired restrictionGate
	expired.noteAt("cn", "old", time.Hour, 2, now)
	if expired.noteAt("cn", "new", time.Hour, 2, now.Add(restrictionWaveWindow)) {
		t.Fatal("expired account was retained in the wave window")
	}
	var disabled restrictionGate
	if disabled.noteAt("cn", "one", 0, 2, now) || disabled.noteAt("cn", "two", 0, 2, now) {
		t.Fatal("disabled cross-account hold activated")
	}
}

func TestRestrictionGateThresholdBackoffCapAndCalm(t *testing.T) {
	for healthy, want := range map[int]int{0: 2, 9: 2, 20: 2, 30: 3, 340: 34} {
		if got := restrictionThreshold(healthy); got != want {
			t.Fatalf("threshold(%d)=%d want=%d", healthy, got, want)
		}
	}
	now := time.Unix(1700000000, 0)
	var scaled restrictionGate
	for i := 0; i < 34; i++ {
		if active := scaled.noteAt("cn", fmt.Sprint(i), time.Hour, 340, now); active != (i == 33) {
			t.Fatalf("scaled gate activated at %d accounts", i+1)
		}
	}
	var gate restrictionGate
	for wave, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute} {
		gate.noteAt("cn", fmt.Sprintf("a-%d", wave), time.Hour, 2, now)
		if !gate.noteAt("cn", fmt.Sprintf("b-%d", wave), time.Hour, 2, now) {
			t.Fatal("wave did not activate")
		}
		if got := gate.remainingAt("cn", now); got != want {
			t.Fatalf("wave=%d hold=%s want=%s", wave, got, want)
		}
		now = now.Add(want + time.Second)
	}
	now = now.Add(restrictionCalmReset)
	gate.noteAt("cn", "calm-a", time.Hour, 2, now)
	gate.noteAt("cn", "calm-b", time.Hour, 2, now)
	if got := gate.remainingAt("cn", now); got != restrictionHoldBase {
		t.Fatalf("calm reset hold=%s", got)
	}
	var capped restrictionGate
	capped.noteAt("cn", "a", 7*time.Second, 2, now)
	capped.noteAt("cn", "b", 7*time.Second, 2, now)
	if got := capped.remainingAt("cn", now); got != 7*time.Second {
		t.Fatalf("configuration cap ignored: %s", got)
	}
}

func TestWAFGateDistinctUIDExpiryAndNoExtension(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var gate wafIPGate
	if gate.noteAt("one", now) || gate.noteAt("one", now.Add(time.Second)) {
		t.Fatal("one account activated WAF gate")
	}
	if !gate.noteAt("two", now.Add(2*time.Second)) {
		t.Fatal("two accounts did not activate WAF gate")
	}
	until := now.Add(2*time.Second + wafIPWindow)
	gate.noteAt("three", now.Add(10*time.Second))
	if got := gate.remainingAt(now.Add(10 * time.Second)); got != until.Sub(now.Add(10*time.Second)) {
		t.Fatal("active WAF gate was extended")
	}
	if got := gate.remainingAt(until); got != 0 {
		t.Fatalf("expired WAF gate=%s", got)
	}
	if gate.noteAt("fresh", until) {
		t.Fatal("old WAF evidence survived activation")
	}
	var expired wafIPGate
	expired.noteAt("one", now)
	if expired.noteAt("two", now.Add(wafIPWindow)) {
		t.Fatal("expired WAF evidence activated gate")
	}
}
