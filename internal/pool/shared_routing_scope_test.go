package pool

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestSharedWaitQueueRechecksScopeAndRemovesTicket(t *testing.T) {
	p, _, _, _ := sharedTestPools(t)
	p.SetMaxInFlight(1)
	a, lease, err := p.AcquireShared("m", RouteRequest{}, nil, nil, "A", false)
	if err != nil || a == nil {
		t.Fatalf("acquire: %v", err)
	}
	defer p.ReleaseLease(lease)
	var revoked atomic.Bool
	recheck := func() (map[string]bool, error) {
		if revoked.Load() {
			return nil, ErrRouteScopeRevoked
		}
		return map[string]bool{"A": true}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := p.WaitAcquireShared(ctx, "A", "m", 2, 2, RouteRequest{}, nil, map[string]bool{"A": true}, recheck)
		done <- err
	}()
	awaitQueue(t, p, 1)
	revoked.Store(true)
	select {
	case err := <-done:
		if !errors.Is(err, ErrRouteScopeRevoked) {
			t.Fatalf("got %v", err)
		}
	case <-ctx.Done():
		t.Fatal("revoked shared waiter did not exit")
	}
	awaitQueue(t, p, 0)
}
