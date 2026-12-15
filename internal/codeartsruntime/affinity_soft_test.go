package codeartsruntime

import (
	"context"
	"testing"
	"time"
)

func TestCodeArtsSoftAffinityExpiresAndNeverReservesARealSlot(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	ctx := context.Background()
	seedAccount(t, r, p, "ca_a", false)
	seedAccount(t, r, p, "ca_b", false)
	first, e := r.PickLeaseWithAffinity(ctx, "shared-model", nil, "session-one")
	if e != nil {
		t.Fatal(e)
	}
	original := first.Account.ID
	_ = first.Release(ctx)
	next, e := r.PickLeaseWithAffinity(ctx, "shared-model", nil, "session-two")
	if e != nil {
		t.Fatal(e)
	}
	if next.Account.ID == original {
		t.Fatal("new session ignored recently reserved capacity")
	}
	_ = next.Release(ctx)
	// Both soft preferences are occupied; an unrelated request still proceeds.
	third, e := r.PickLeaseWithAffinity(ctx, "shared-model", nil, "session-three")
	if e != nil {
		t.Fatal("soft preference caused starvation", e)
	}
	_ = third.Release(ctx)
	state, _ := r.view(ctx)
	if len(state.Leases) != 0 {
		t.Fatal("soft reservation held real concurrency")
	}
	counts := map[string]int{}
	for _, binding := range state.Affinities {
		if r.now().Before(binding.SoftUntil) {
			counts[binding.AccountID]++
		}
	}
	for _, n := range counts {
		if n > r.opts.SoftReserveLimit {
			t.Fatal("soft reservation cap exceeded")
		}
	}
	if e = r.update(ctx, func(state *runtimeState) error {
		for key, binding := range state.Affinities {
			binding.SoftUntil = r.now().Add(-time.Second)
			state.Affinities[key] = binding
		}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	reused, e := r.PickLeaseWithAffinity(ctx, "shared-model", nil, "session-one")
	if e != nil {
		t.Fatal(e)
	}
	defer reused.Release(ctx)
	if reused.Account.ID != original {
		t.Fatal("expiring a soft preference changed persistent affinity")
	}
}
