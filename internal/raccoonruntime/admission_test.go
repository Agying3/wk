package raccoonruntime

import (
	"testing"
	"time"

	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/pool"
)

func TestRaccoonQueuePolicy(t *testing.T) {
	now := time.Now()
	cfg := cacheroute.Config{QueueAging: time.Second, MaxPendingPerSession: 1}
	s := state{Queue: []waiter{
		{Token: "a", ID: "1", Tenant: "a", Session: "x", Enqueued: now.UnixNano(), Related: true},
		{Token: "b", ID: "1", Tenant: "a", Session: "y", Enqueued: now.UnixNano()},
		{Token: "c", ID: "1", Tenant: "b", Session: "x", Enqueued: now.UnixNano()},
	}}
	s.pruneRoutes(now)
	if !s.next("1", "a", cfg, now) || s.next("1", "new", cfg, now) {
		t.Fatal("new arrival jumped queue")
	}
	s.advance(s.Queue[0])
	if !s.next("1", "c", cfg, now) || !s.next("1", "a", cfg, now.Add(time.Second)) {
		t.Fatal("tenant rotation or aging")
	}
	if !s.sessionFull("1", s.Queue[0].route(), cfg) || s.sessionFull("2", s.Queue[0].route(), cfg) {
		t.Fatal("session cap scope")
	}
	s.Queue = s.Queue[:2]
	if !s.next("1", "b", cfg, now) {
		t.Fatal("session rotation")
	}
	s.Turns["1"] = pool.QueueTurn{HotBurst: 2}
	if !s.next("1", "b", cfg, now) {
		t.Fatal("hot burst")
	}
	cfg.FairQueueDisabled = true
	if !s.next("1", "a", cfg, now) || s.sessionFull("1", s.Queue[0].route(), cfg) {
		t.Fatal("fifo")
	}
	s.Queue = nil
	s.pruneRoutes(now)
	if len(s.Turns) != 0 {
		t.Fatal("stale tenant state")
	}
}
func TestRaccoonReservationLifetime(t *testing.T) {
	now := time.Now()
	cfg := cacheroute.Config{ReservedSlots: 1, LeaseMin: time.Second, LeaseMax: 3 * time.Second, MaxEntries: 1}
	a := &Account{ID: "1", Enabled: true, Leases: map[string]int64{"l": now.Unix() + 60}}
	s := state{Accounts: map[string]*Account{"1": a}}
	s.pruneRoutes(now)
	req := pool.RouteRequest{Tenant: "a", Session: "s", Prefix: "p"}
	hot := activeSession{ID: a.ID, Key: hotKey(a.ID, req)}
	s.renew(hot, cfg, now)
	if s.reserved(a, req, 2, cfg) {
		t.Fatal("own turn reserved")
	}
	req.Tenant = "b"
	if !s.reserved(a, req, 2, cfg) {
		t.Fatal("tenant isolation")
	}
	s.Active["l"] = hot
	s.pruneRoutes(now.Add(2 * time.Second))
	if len(s.Hot) != 1 {
		t.Fatal("lost active route")
	}
	s.renew(hot, cfg, now.Add(2*time.Second))
	if s.Hot[hot.Key].Until != now.Add(5*time.Second).UnixNano() {
		t.Fatal("dynamic lease")
	}
	delete(a.Leases, "l")
	s.pruneRoutes(now.Add(6 * time.Second))
	if len(s.Active) != 0 || len(s.Hot) != 0 {
		t.Fatal("stale reservation")
	}
}
