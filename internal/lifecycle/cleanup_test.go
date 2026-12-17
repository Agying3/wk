package lifecycle

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestCleanupOrdersDependenciesAndAggregatesErrors(t *testing.T) {
	var cleanup Cleanup
	var got []string
	first, second := errors.New("flush failed"), errors.New("close failed")
	add := func(phase Phase, name string, failure error) {
		cleanup.Add(phase, name, func() error { got = append(got, name); return failure })
	}
	add(ReleaseMembership, "member", nil)
	add(CloseResources, "database", second)
	add(CloseResources, "history", nil)
	add(FlushState, "pool", first)
	add(WaitTasks, "slow-write", nil)
	add(DrainRequests, "SSE", nil)
	add(StopControl, "control", nil)
	add(StopAdmission, "admission", nil)
	err := cleanup.Run()
	want := []string{"control", "admission", "SSE", "slow-write", "pool", "history", "database", "member"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cleanup order %v, want %v", got, want)
	}
	if !errors.Is(err, first) || !errors.Is(err, second) || !strings.Contains(err.Error(), "flush pool") || !strings.Contains(err.Error(), "close database") {
		t.Fatalf("lost component error: %v", err)
	}
	if again := cleanup.Run(); again != err || !reflect.DeepEqual(got, want) {
		t.Fatalf("repeated shutdown ran twice or lost error: %v, %v", got, again)
	}
}

func TestCleanupReportsBlockedStepAndStopsProgressTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cleanup Cleanup
		reports := make(chan Progress, 8)
		cleanup.Observe(time.Second, func(p Progress) { reports <- p })
		release, entered := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(release) })
		cleanup.AddWithActive(WaitTasks, "late writers", func() error { close(entered); <-release; return nil }, func() int { return 2 })
		finished := make(chan struct{})
		go func() { _ = cleanup.Run(); close(finished) }()
		<-entered
		time.Sleep(1100 * time.Millisecond)
		synctest.Wait()
		select {
		case p := <-reports:
			if p.Phase != WaitTasks || p.Component != "late writers" || p.Active != 2 {
				t.Fatalf("wrong blocked-step report: %+v", p)
			}
		default:
			t.Fatal("blocked shutdown produced no progress report")
		}
		releaseOnce.Do(func() { close(release) })
		<-finished
		synctest.Wait()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		select {
		case p := <-reports:
			t.Fatalf("progress timer survived completed shutdown: %+v", p)
		default:
		}
	})
}

func TestCleanupFastStepDoesNotWaitForProgressInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cleanup Cleanup
		cleanup.Observe(time.Hour, func(Progress) { t.Error("fast shutdown was reported blocked") })
		cleanup.Add(CloseResources, "database", func() error { return nil })
		started := time.Now()
		if err := cleanup.Run(); err != nil {
			t.Fatal(err)
		}
		if time.Since(started) != 0 {
			t.Fatal("monitor added a shutdown delay")
		}
		synctest.Wait()
	})
}

func TestCleanupConcurrentShutdownSharesResult(t *testing.T) {
	var cleanup Cleanup
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	failure := errors.New("close failed")
	cleanup.Add(CloseResources, "database", func() error { calls.Add(1); close(entered); <-release; return failure })
	const callers = 16
	results := make(chan error, callers)
	var callersWG sync.WaitGroup
	for i := 0; i < callers; i++ {
		callersWG.Add(1)
		go func() { defer callersWG.Done(); results <- cleanup.Run() }()
	}
	<-entered
	select {
	case err := <-results:
		t.Fatalf("returned while resource close was still blocked: %v", err)
	default:
	}
	releaseOnce.Do(func() { close(release) })
	callersWG.Wait()
	close(results)
	for err := range results {
		if !errors.Is(err, failure) {
			t.Errorf("caller lost close failure: %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("resource closed %d times", calls.Load())
	}
}
