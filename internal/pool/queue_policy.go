package pool

import "time"

// QueueTurn holds only opaque routing keys. The caller commits the turn
// together with the lease, never during a read-only queue inspection.
type QueueTurn struct {
	Tenant   string
	Sessions map[string]string
	HotBurst int
}

// NextQueueIndex is shared by both providers. Oldest aged request wins,
// otherwise rotate tenants and sessions, with at most two hot turns in a row
// when a cold request is eligible in the same rotation.
func NextQueueIndex(n int, fair bool, aging time.Duration, turn QueueTurn, now time.Time, entry func(int) (RouteRequest, time.Time), hot func(RouteRequest) bool) int {
	if n == 0 {
		return -1
	}
	first, _ := entry(0)
	if !fair || first.Tenant == "" {
		return 0
	}
	tenant := first.Tenant
	for i := 0; i < n; i++ {
		r, at := entry(i)
		if now.Sub(at) >= aging {
			return i
		}
		if tenant == turn.Tenant && r.Tenant != turn.Tenant {
			tenant = r.Tenant
		}
	}
	previous := turn.Sessions[tenant]
	rotate := false
	for i := 0; i < n; i++ {
		r, _ := entry(i)
		if r.Tenant == tenant && r.Session != previous {
			rotate = true
			break
		}
	}
	fallback := 0
	found := false
	for i := 0; i < n; i++ {
		r, _ := entry(i)
		if r.Tenant != tenant || rotate && r.Session == previous {
			continue
		}
		if !found {
			fallback = i
			found = true
		}
		if hot(r) == (turn.HotBurst < 2) {
			return i
		}
	}
	return fallback
}
