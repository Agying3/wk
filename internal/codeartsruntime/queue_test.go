package codeartsruntime

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"
	"workbuddy2api/internal/providers/codearts"
)

func waitQueue(t *testing.T, r *Runtime, n int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		s, e := r.view(context.Background())
		if e != nil {
			t.Fatal(e)
		}
		if len(s.Waiters) == n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("queue did not reach expected size")
}
func TestCodeArtsQueueSharedCapacityCancellationAndScope(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	other := testRuntime(t, a, s, p)
	r.opts.QueueCapacity = 1
	other.opts.QueueCapacity = 1
	seedAccount(t, r, p, "ca_a", false)
	held, e := r.PickLease(context.Background(), "shared-model", nil)
	if e != nil {
		t.Fatal(e)
	}
	defer held.Release(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		l, e := r.AcquireLease(ctx, "shared-model", nil, "")
		if l != nil {
			_ = l.Release(context.Background())
		}
		done <- e
	}()
	waitQueue(t, r, 1)
	if l, e := other.AcquireLease(context.Background(), "shared-model", nil, ""); !errors.Is(e, ErrBusy) {
		if l != nil {
			l.Release(context.Background())
		}
		t.Fatalf("shared queue overfilled: %v", e)
	}
	cancel()
	if e := <-done; !errors.Is(e, context.Canceled) {
		t.Fatalf("cancel: %v", e)
	}
	waitQueue(t, r, 0)
	var revoked atomic.Bool
	scope := func() (map[string]bool, error) {
		if revoked.Load() {
			return map[string]bool{}, nil
		}
		return map[string]bool{"ca_a": true}, nil
	}
	go func() {
		l, e := other.AcquireLease(context.Background(), "shared-model", scope, "")
		if l != nil {
			l.Release(context.Background())
		}
		done <- e
	}()
	waitQueue(t, r, 1)
	revoked.Store(true)
	_ = held.Release(context.Background())
	if e := <-done; !errors.Is(e, ErrUnavailable) {
		t.Fatalf("revoked scope admitted: %v", e)
	}
	waitQueue(t, r, 0)
}
func TestCodeArtsQueueFIFOAndNoWaitingLease(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	seedAccount(t, r, p, "ca_a", false)
	held, _ := r.PickLease(context.Background(), "shared-model", nil)
	order := make(chan int, 2)
	release := make(chan struct{})
	for i := 1; i <= 2; i++ {
		go func(i int) {
			l, e := r.AcquireLease(context.Background(), "shared-model", nil, "")
			if e != nil {
				order <- -i
				return
			}
			order <- i
			<-release
			_ = l.Release(context.Background())
		}(i)
		waitQueue(t, r, i)
	}
	state, _ := r.view(context.Background())
	if len(state.Leases) != 1 {
		t.Fatal("waiters reserved inference slots")
	}
	_ = held.Release(context.Background())
	if got := <-order; got != 1 {
		t.Fatalf("FIFO: %d", got)
	}
	release <- struct{}{}
	if got := <-order; got != 2 {
		t.Fatalf("FIFO: %d", got)
	}
	release <- struct{}{}
	waitQueue(t, r, 0)
}
func TestCodeArtsQueueBudgetAndProbeReservation(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	r.opts.QueueWait = 30 * time.Millisecond
	seedAccount(t, r, p, "ca_a", false)
	held, _ := r.PickLease(context.Background(), "shared-model", nil)
	if _, e := r.AcquireLease(context.Background(), "shared-model", nil, ""); !errors.Is(e, ErrBusy) {
		t.Fatalf("budget: %v", e)
	}
	body := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "fixture"}}}
	for i := 0; i < 3; i++ {
		rc, e := held.ProbeStream(context.Background(), body, "")
		if e != nil {
			t.Fatal(e)
		}
		_, _ = io.Copy(io.Discard, rc)
		_ = rc.Close()
		state, _ := r.view(context.Background())
		if len(state.Leases) != 1 {
			t.Fatal("diagnostic released reservation between steps")
		}
	}
	if p.chats.Load() != 3 {
		t.Fatal("wrong probe request count")
	}
	_ = held.Release(context.Background())
}
func TestCodeArtsSafeRetryBoundary(t *testing.T) {
	for _, e := range []error{context.DeadlineExceeded, &codearts.Error{Kind: codearts.KindRateLimit, HTTPStatus: 429}, &codearts.Error{Kind: codearts.KindQueue, Code: "TM.00001041", HTTPStatus: 200}, &codearts.Error{Kind: codearts.KindQueue, Code: "TM.00001041", HTTPStatus: 429, UnknownResult: true}} {
		if safeAdmissionRetry(e) {
			t.Fatalf("unsafe replay: %v", e)
		}
	}
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	seedAccount(t, r, p, "ca_a", false)
	p.chat = func(context.Context, codearts.Credential, codearts.ChatRequest) (io.ReadCloser, error) {
		return nil, &codearts.Error{Kind: codearts.KindQueue, Code: "TM.00001041", HTTPStatus: 429}
	}
	l, _ := r.PickLease(context.Background(), "shared-model", nil)
	defer l.Release(context.Background())
	_, e := l.ChatStream(context.Background(), map[string]any{"messages": []any{map[string]any{"role": "user", "content": "fixture"}}}, "")
	if e == nil || p.chats.Load() != 2 || p.refreshes.Load() != 0 {
		t.Fatal("retry/auth budgets multiplied")
	}
}
