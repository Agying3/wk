package pool

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

func TestWaitQueueRechecksScopeAndRemovesTicket(t *testing.T) {
	for _, revoked := range []bool{false, true} {
		t.Run(map[bool]string{false: "changed", true: "revoked"}[revoked], func(t *testing.T) {
			p := modelTestPool(&auth.Auth{UID: "A"})
			p.SetMaxInFlight(1)
			p.Acquire("A")
			defer p.Release("A")
			var changed atomic.Bool
			recheck := func() (map[string]bool, error) {
				if changed.Load() {
					if revoked {
						return nil, ErrRouteScopeRevoked
					}
					return map[string]bool{"B": true}, nil
				}
				return map[string]bool{"A": true}, nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := p.WaitAndAcquireByUIDForRoute(ctx, "A", "m", 2, 2, RouteRequest{}, nil, map[string]bool{"A": true}, recheck)
				done <- err
			}()
			awaitQueue(t, p, 1)
			changed.Store(true)
			want := ErrRouteScopeChanged
			if revoked {
				want = ErrRouteScopeRevoked
			}
			select {
			case err := <-done:
				if !errors.Is(err, want) {
					t.Fatalf("got %v, want %v", err, want)
				}
			case <-ctx.Done():
				t.Fatal("scope change did not wake waiter")
			}
			awaitQueue(t, p, 0)
		})
	}
}

func TestScopeRecheckDistinguishesUnrestrictedFromEmpty(t *testing.T) {
	if err := recheckRouteScope(nil, []func() (map[string]bool, error){func() (map[string]bool, error) { return map[string]bool{}, nil }}); !errors.Is(err, ErrRouteScopeChanged) {
		t.Fatalf("nil and empty scope conflated: %v", err)
	}
}
