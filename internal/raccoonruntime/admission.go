package raccoonruntime

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/pool"
)

type activeSession struct{ ID, Key string }
type hotSession struct {
	ID          string
	Last, Until int64
	Gap         time.Duration
}

func hotKey(id string, r pool.RouteRequest) string {
	sum := sha256.Sum256([]byte(id + "\x00" + r.Tenant + "\x00" + r.Session + "\x00" + r.Prefix))
	return hex.EncodeToString(sum[:])
}
func (s *state) pruneRoutes(now time.Time) {
	if s.Active == nil {
		s.Active = map[string]activeSession{}
	}
	if s.Hot == nil {
		s.Hot = map[string]hotSession{}
	}
	if s.Turns == nil {
		s.Turns = map[string]pool.QueueTurn{}
	}
	active := map[string]bool{}
	for token, r := range s.Active {
		if a := s.Accounts[r.ID]; a == nil || a.Leases[token] <= now.Unix() {
			delete(s.Active, token)
		} else {
			active[r.Key] = true
		}
	}
	for k, r := range s.Hot {
		if a := s.Accounts[r.ID]; a == nil || a.Deleted || !a.Enabled || a.AuthFailed || !active[k] && r.Until <= now.UnixNano() {
			delete(s.Hot, k)
		}
	}
	for id, t := range s.Turns {
		present := map[string]bool{}
		for _, w := range s.Queue {
			if w.ID == id {
				present[w.Tenant] = true
			}
		}
		if len(present) == 0 {
			delete(s.Turns, id)
			continue
		}
		for k := range t.Sessions {
			if !present[k] {
				delete(t.Sessions, k)
			}
		}
	}
}
func (s *state) hot(id string, r pool.RouteRequest) bool {
	_, ok := s.Hot[hotKey(id, r)]
	return r.Related || ok
}
func (s *state) reserved(a *Account, req pool.RouteRequest, limit int, cfg cacheroute.Config) bool {
	if a.InFlight() < limit-min(limit-1, cfg.ReservedSlots) || s.hot(a.ID, req) {
		return false
	}
	for _, v := range s.Hot {
		if v.ID == a.ID {
			return true
		}
	}
	return false
}
func (s *state) renew(a activeSession, cfg cacheroute.Config, now time.Time) {
	old, exists := s.Hot[a.Key]
	if !exists && len(s.Hot) >= cfg.MaxEntries {
		running := map[string]bool{}
		for _, v := range s.Active {
			running[v.Key] = true
		}
		victim := ""
		for k, v := range s.Hot {
			if !running[k] && (victim == "" || v.Last < s.Hot[victim].Last) {
				victim = k
			}
		}
		if victim == "" {
			return
		}
		delete(s.Hot, victim)
	}
	gap := time.Duration(0)
	if old.Last > 0 && old.Last < now.UnixNano() {
		gap = now.Sub(time.Unix(0, old.Last))
		if old.Gap > 0 {
			gap = old.Gap/5*4 + gap/5
		}
	}
	ttl := max(cfg.LeaseMin, min(cfg.LeaseMax, gap+gap/2))
	s.Hot[a.Key] = hotSession{ID: a.ID, Last: now.UnixNano(), Until: now.Add(ttl).UnixNano(), Gap: gap}
}
func (w waiter) route() pool.RouteRequest {
	return pool.RouteRequest{Tenant: w.Tenant, Session: w.Session, Prefix: w.Prefix, Related: w.Related}
}
func (s *state) sessionFull(id string, r pool.RouteRequest, cfg cacheroute.Config) bool {
	if cfg.FairQueueDisabled || r.Session == "" {
		return false
	}
	count := 0
	for _, w := range s.Queue {
		if w.ID == id && w.Tenant == r.Tenant && w.Session == r.Session {
			count++
		}
	}
	return count >= cfg.MaxPendingPerSession
}
func (s *state) next(id, token string, cfg cacheroute.Config, now time.Time) bool {
	var q []waiter
	for _, w := range s.Queue {
		if w.ID == id {
			q = append(q, w)
		}
	}
	if len(q) == 0 {
		return true
	}
	i := pool.NextQueueIndex(len(q), !cfg.FairQueueDisabled, cfg.QueueAging, s.Turns[id], now, func(i int) (pool.RouteRequest, time.Time) {
		return q[i].route(), time.Unix(0, q[i].Enqueued)
	}, func(r pool.RouteRequest) bool { return s.hot(id, r) })
	return q[i].Token == token
}
func (s *state) advance(w waiter) {
	t := s.Turns[w.ID]
	if t.Sessions == nil {
		t.Sessions = map[string]string{}
	}
	t.Tenant = w.Tenant
	t.Sessions[w.Tenant] = w.Session
	if s.hot(w.ID, w.route()) {
		t.HotBurst++
	} else {
		t.HotBurst = 0
	}
	s.Turns[w.ID] = t
}
