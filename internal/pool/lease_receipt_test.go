package pool

import (
	"context"
	"errors"
	"testing"
	"time"

	"workbuddy2api/internal/accountpolicy"
)

func TestLeaseAdmissionCancellationDuringCommit(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "released"
		if fail {
			name = "release_unconfirmed"
		}
		t.Run(name, func(t *testing.T) {
			p, _, store, _ := sharedTestPools(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			shared := p.shared.Load()
			shared.observe = func(phase string, _ time.Duration, _ int) {
				if phase == "encode" {
					cancel()
				}
			}
			proofs := 0
			shared.alive = func(string) (bool, error) {
				proofs++
				if fail {
					return false, errors.New("injected proof failure")
				}
				return true, nil
			}
			a, l, err := p.WaitAcquireShared(ctx, "A", "m", 1, 1, RouteRequest{}, nil, nil)
			var receipt *accountpolicy.LeaseAdmissionError
			if a != nil || l.ID != "" || !errors.Is(err, context.Canceled) || !errors.As(err, &receipt) || receipt.ReleaseConfirmed == fail || proofs != 1 {
				t.Fatalf("release receipt %v, proof count %d", err, proofs)
			}
			state, _ := sharedRuntime(t, store)
			if (len(state.Leases) == 1) != fail || len(state.Waiters) != 0 || (p.SharedError() != nil) != fail {
				t.Fatal("unexpected lease or fencing outcome")
			}
		})
	}
}

func TestLeaseAdmissionCommitErrorOnlyAfterReservation(t *testing.T) {
	p, _, _, _ := sharedTestPools(t)
	shared := p.shared.Load()
	shared.observe = func(phase string, _ time.Duration, _ int) {
		if phase == "encode" {
			shared.cancel()
		}
	}
	a, l, err := p.AcquireShared("m", RouteRequest{}, nil, nil, "A", false)
	var receipt *accountpolicy.LeaseAdmissionError
	if a != nil || l.ID != "" || !errors.As(err, &receipt) || receipt.ReleaseConfirmed || p.SharedError() == nil {
		t.Fatal("missing failed commit receipt")
	}
	_, _, err = p.AcquireShared("m", RouteRequest{}, nil, nil, "A", false)
	if err == nil || errors.As(err, &receipt) {
		t.Fatal("rejection before reservation should not create another receipt")
	}
}
