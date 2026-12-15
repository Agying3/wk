package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type codeArtsModelRefreshFunc func(context.Context) error

func (f codeArtsModelRefreshFunc) RefreshDueModels(ctx context.Context) error { return f(ctx) }

func TestCodeArtsModelLoopStartsImmediatelyAndRetriesOnTick(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ticks := make(chan time.Time)
	called := make(chan int, 3)
	var count atomic.Int32
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		runCodeArtsModelRefresh(ctx, codeArtsModelRefreshFunc(func(context.Context) error {
			called <- int(count.Add(1))
			return errors.New("synthetic catalog failure")
		}), ticks)
	}()
	await := func(want int) {
		t.Helper()
		select {
		case n := <-called:
			if n != want {
				t.Fatalf("refresh=%d want=%d", n, want)
			}
		case <-time.After(time.Second):
			t.Fatal("refresh loop did not dispatch")
		}
	}
	await(1)
	ticks <- time.Now()
	await(2)
	cancel()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("model loop did not stop on shutdown")
	}
	if count.Load() != 2 {
		t.Fatal("shutdown admitted another refresh")
	}
}

func TestCodeArtsModelLoopCancelledBeforeStartDoesNoWork(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runCodeArtsModelRefresh(ctx, codeArtsModelRefreshFunc(func(context.Context) error {
		t.Fatal("canceled owner started a refresh")
		return nil
	}), make(chan time.Time))
}

type codeArtsCollectorsFixture struct {
	cancel context.CancelFunc
	calls  []string
}

func (f *codeArtsCollectorsFixture) RefreshDueModels(context.Context) error {
	f.calls = append(f.calls, "models")
	if f.cancel != nil {
		f.cancel()
	}
	return nil
}
func (f *codeArtsCollectorsFixture) RefreshDueEntitlements(context.Context) error {
	f.calls = append(f.calls, "entitlements")
	return nil
}
func TestCodeArtsModelLoopDispatchesRightsOnlyWhileOwnerIsActive(t *testing.T) {
	for _, cancelDuringModels := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		ticks := make(chan time.Time)
		close(ticks)
		fixture := &codeArtsCollectorsFixture{}
		if cancelDuringModels {
			fixture.cancel = cancel
		}
		runCodeArtsModelRefresh(ctx, fixture, ticks)
		cancel()
		want := 2
		if cancelDuringModels {
			want = 1
		}
		if len(fixture.calls) != want {
			t.Fatalf("cancel=%v calls=%v", cancelDuringModels, fixture.calls)
		}
	}
}
