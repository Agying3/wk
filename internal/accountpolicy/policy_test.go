package accountpolicy

import (
	"testing"
	"time"
)

func TestSharedSelection(t *testing.T) {
	now := time.Unix(500, 0)
	gap := 100 * time.Millisecond
	candidates := func(recent int) []Candidate[int] {
		var in []Candidate[int]
		for i := 0; i < 7; i++ {
			last := now.Add(-time.Duration(i+1) * time.Second)
			if i < recent {
				last = now.Add(-time.Duration(i) * time.Millisecond)
			}
			in = append(in, Candidate[int]{Value: i, Score: float64(7 - i), LastUsed: last})
		}
		return in
	}
	last := func(n int64) int64 { return n - 1 }
	if v := Choose(candidates(0), now, gap, last); v != 4 {
		t.Fatalf("shortlist included %d", v)
	}
	if v := Choose(candidates(5), now, gap, func(int64) int64 { return 0 }); v != 5 {
		t.Fatalf("overflow choice %d", v)
	}
	if v := Choose(candidates(7), now, gap, last); v != 6 {
		t.Fatalf("LRU %d", v)
	}
	huge := candidates(0)
	for i := range huge {
		huge[i].Score = 1e16
	}
	Choose(huge, now, gap, func(n int64) int64 {
		if n <= 0 {
			t.Fatal("weight overflow")
		}
		return 0
	})
}

func TestSharedDecisionBoundaries(t *testing.T) {
	if BreakerDelay(time.Second, 7*time.Second, 2) != 4*time.Second || BreakerDelay(time.Hour, 6*time.Hour, 600) != 6*time.Hour {
		t.Fatal("backoff")
	}
	for _, d := range []Delivery{Uncertain, Started, NotSent, Refused} {
		if CanRotate(d, 1, 2) != (d == NotSent || d == Refused) || CanRotate(d, 2, 2) {
			t.Fatalf("replay %d", d)
		}
	}
	v := 5.0
	s := Scheduling{ReserveCredits: &v, DisabledModels: []string{"blocked"}}
	if s.Block("blocked", 0, false, true) != "model_disabled" || s.Block("ok", 0, false, true) != "" || s.Block("ok", 0, false, false) != "reserve_credits" || s.Block("ok", 5, true, false) != "reserve_credits" {
		t.Fatal("admission boundary")
	}
	now := time.Unix(500, 0)
	if !Due(1100, now, 10*time.Minute) || Due(1101, now, 10*time.Minute) {
		t.Fatal("renewal boundary")
	}
}
