package main

import (
	"testing"
	"time"
)

func TestReadinessObservationMeasuresStepsAndPreservesVeto(t *testing.T) {
	clock := time.Unix(100, 0)
	observer := readinessObserver{now: func() time.Time { return clock }}
	calls := 0
	check := func(ready bool, elapsed time.Duration) func() bool {
		return func() bool { calls++; clock = clock.Add(elapsed); return ready }
	}
	if observer.check(readinessCheck{"serving", check(true, time.Millisecond)},
		readinessCheck{"management_commit", check(false, 4*time.Millisecond)},
		readinessCheck{"shared_state", check(true, time.Second)}) {
		t.Fatal("live veto was replaced by an observation")
	}
	got := observer.snapshot()
	if got.Sequence != 1 || got.Ready || calls != 2 || got.DurationMilliseconds != 5 ||
		len(got.Steps) != 3 || !got.Steps[1].Checked || got.Steps[1].DurationMilliseconds != 4 || got.Steps[2].Checked {
		t.Fatalf("unexpected observation: %+v calls=%d", got, calls)
	}
	got.Steps[0].Name = "changed snapshot"
	if observer.snapshot().Steps[0].Name != "serving" {
		t.Fatal("caller mutated observer evidence")
	}
	// A prior failure or success is never reused as the next ready result.
	if !observer.check(readinessCheck{"shared_state", check(true, 2*time.Millisecond)}) || calls != 3 {
		t.Fatal("next evaluation did not read live state")
	}
	if observer.check(readinessCheck{"paused", check(false, time.Millisecond)}) || calls != 4 {
		t.Fatal("prior successful observation bypassed a live veto")
	}
}

func TestReadinessObservationConcurrentCompletionKeepsNewerEvidence(t *testing.T) {
	var observer readinessObserver
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		observer.check(readinessCheck{"older_slow_success", func() bool {
			close(entered)
			<-release
			return true
		}})
		close(done)
	}()
	<-entered
	if observer.check(readinessCheck{"newer_live_veto", func() bool { return false }}) {
		t.Fatal("veto accepted")
	}
	close(release)
	<-done
	got := observer.snapshot()
	if got.Sequence != 2 || got.Ready || got.Steps[0].Name != "newer_live_veto" {
		t.Fatalf("older completion replaced newer evidence: %+v", got)
	}
}
