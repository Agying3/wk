package raccoonruntime

import (
	"context"
	"errors"
	"maps"
	"math"
	"workbuddy2api/internal/accountpolicy"

	"slices"
	"sync"

	"strings"
	"time"
	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/pool"
	rc "workbuddy2api/internal/providers/raccoon"
)

// ErrSettlementSkipped means capacity was already reclaimed or the account
// was replaced. No charge for the old call can be acknowledged or replayed.
var ErrSettlementSkipped = errors.New("raccoon settlement cannot be verified")

type Lease struct {
	settleOnce sync.Once
	settleErr  error
	Account    Account
	key, model string
	r          *Runtime
	Predicted  int
	cfg        cacheroute.Config
}

func (r *Runtime) pick(available []*Account, now time.Time) *Account {
	maxBalance := 0.0
	for _, a := range available {
		if a.Balance != nil {
			maxBalance = max(maxBalance, *a.Balance-a.Spent)
		}
	}
	var choices []accountpolicy.Candidate[*Account]
	for _, a := range available {
		balance := maxBalance / 2
		if a.Balance != nil {
			balance = max(0, *a.Balance-a.Spent)
		}
		hourly, capWeight := r.IdlePerHour, r.IdleMax
		if hourly <= 0 {
			hourly = 0.5
		}
		if capWeight <= 0 {
			capWeight = 5
		}
		score := pool.AccountWeight(balance, maxBalance, time.Unix(0, a.LastUsed), now, hourly, capWeight, int64(a.Success), int64(a.Failures))
		choices = append(choices, accountpolicy.Candidate[*Account]{Value: a, ID: a.ID, LastUsed: time.Unix(0, a.LastUsed), Score: score * a.Scheduling.WeightFactor()})
	}
	return accountpolicy.Choose(choices, now, 100*time.Millisecond, nil)
}

func (r *Runtime) Acquire(ctx context.Context, model, key string, allow map[string]bool) (*Lease, error) {
	return r.AcquireRoute(ctx, model, key, allow, Route{})
}

type Route struct {
	DisableBinding bool
	Tenant         string
	Recheck        func() (map[string]bool, error)
	Router         *cacheroute.Router
	Trace          cacheroute.Trace
	Tried          map[string]bool
	Wait           time.Duration
}

type waiter struct {
	Tenant, Prefix     string
	Enqueued           int64
	Related            bool
	Token, ID, Session string
	Until              int64
}

func (s *state) waiting(id string) int {
	n := 0
	for _, w := range s.Queue {
		if w.ID == id {
			n++
		}
	}
	return n
}

// Renewal may change only the auth gates. Keep the rest of admission intact.
func (a Account) eligibleAfterRenewal(model string, now time.Time) bool {
	a.AuthFailed = false
	a.RenewAttempt = ""
	a.Expires = now.Add(time.Minute).Unix()
	return a.Reason(model) == ""
}

// Queue admission and lease allocation share the same authority, including
// during overlap. Poll only the read side while waiting for capacity.
func (r *Runtime) AcquireRoute(ctx context.Context, model, key string, allow map[string]bool, route Route) (*Lease, error) {
	l := &Lease{key: nonce(), model: model, r: r}
	var cfg cacheroute.Config
	if route.Router != nil {
		cfg = route.Router.Config()
		l.cfg = cfg
	}
	request := pool.RouteRequest{Tenant: route.Tenant, Session: key, Prefix: route.Trace.Root}
	var ticket waiter
	// A warm wait may borrow a cold slot once its budget expires. A normal
	// capacity wait retains the existing queue_timeout behavior.
	warmWait := false
	// Bound credential exchanges per acquisition, independently of inference
	// retries. Never exchange the same account twice for one request.
	const maxRenewals = 3
	renewalTried := make(map[string]bool, maxRenewals)
	// Keep the read-only wait predicate in sync with allocation. A pending
	// rotation can unblock this request even if it belongs to another caller.
	renewalState := func(a *Account, reason string, now time.Time) (ready, pending bool) {
		switch reason {
		case "refreshing":
			return false, a.RenewUntil > now.Unix() && a.eligibleAfterRenewal(model, now)
		case "authorization_required":
			if len(renewalTried) < maxRenewals && !renewalTried[a.ID] && a.needsRenewal(now) && a.eligibleAfterRenewal(model, now) {
				return len(a.Leases) == 0, len(a.Leases) > 0
			}
		}
		return false, false
	}
	until := time.Now().Add(route.Wait)
	defer func() {
		if ticket.Token == "" {
			return
		}
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = r.change(c, func(s *state) error {
			s.Queue = slices.DeleteFunc(s.Queue, func(w waiter) bool { return w.Token == l.key })
			return nil
		})
	}()
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var renew *Account
		waitingForAuth := false
		err := r.change(ctx, func(s *state) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			now := time.Now()
			var candidates, busy, recoverable []*Account
			var states []pool.RoutingState
			var selected *Account
			primary := ""
			if !r.BindingsDisabled && !route.DisableBinding && key != "" {
				primary = s.Bindings[key].ID
			}
			busyPrimary := false
			known, missing, limited, catalog := false, false, false, false
			for _, a := range s.Accounts {
				if allow != nil && !allow[a.ID] || !a.Enabled || a.Deleted || route.Tried[a.ID] {
					continue
				}
				reason := a.Reason(model)
				if ready, pending := renewalState(a, reason, now); ready {
					recoverable = append(recoverable, a)
				} else if pending {
					waitingForAuth = true
				}
				switch reason {
				case "model_not_found", "model_disabled":
					missing = true
					continue
				case "catalog_required":
					catalog = true
				case "model_rate_limited", "account_restricted":
					limited = true
				}
				if len(a.Models) > 0 {
					known = true
				}
				if reason != "" {
					continue
				}
				waiting := s.waiting(a.ID)
				states = append(states, pool.RoutingState{UID: a.ID, Healthy: true, InFlight: a.InFlight(), Limit: r.MaxInFlight, Waiting: waiting})
				if r.MaxInFlight > 0 && (a.InFlight() >= r.MaxInFlight || waiting > 0 && !s.next(a.ID, l.key, cfg, now)) {
					busy = append(busy, a)
					if primary == a.ID {
						busyPrimary = true
					}
					continue
				}
				if primary == a.ID {
					selected = a
				}
				candidates = append(candidates, a)
			}
			l.Predicted = 0
			related := map[string]bool{}
			var plans []cacheroute.Plan
			if route.Router != nil && !cfg.Shadow {
				plans = route.Router.Plans(primary, route.Trace, states, route.Tried)
				for _, plan := range plans {
					related[plan.UID] = plan.CacheTokens >= 512
				}
				if !cfg.ProtectionDisabled && r.MaxInFlight > 1 && len(candidates) > 1 {
					free := make([]*Account, 0, len(candidates))
					for _, a := range candidates {
						if related[a.ID] || !s.reserved(a, request, r.MaxInFlight, cfg) {
							free = append(free, a)
						}
					}
					if len(free) > 0 {
						if selected != nil && !slices.Contains(free, selected) {
							selected = nil
							busyPrimary = true
						}
						candidates = free
					}
				}
				for _, plan := range plans {
					if a := s.Accounts[plan.UID]; slices.Contains(candidates, a) {
						selected, l.Predicted = a, plan.CacheTokens
						break
					}
				}
			}
			// Respect the cache planner's shortlist before borrowing a cold
			// account. A full queue or a wait beyond the budget must not block
			// an otherwise eligible idle alternative.
			var preferred *Account
			if ticket.Token == "" && len(plans) > 0 && route.Wait > 0 && now.Before(until) {
				best := plans[0]
				a := s.Accounts[best.UID]
				if (related[best.UID] || s.hot(best.UID, request)) && slices.Contains(busy, a) && best.QueueSeconds <= until.Sub(now).Seconds() &&
					len(s.Queue) < cfg.MaxPendingTotal && s.waiting(a.ID) < cfg.MaxPending && !s.sessionFull(a.ID, request, cfg) {
					preferred = a
				}
			}
			if len(candidates) == 0 && len(recoverable) > 0 {
				renew = r.pick(recoverable, now)
				return nil
			}
			if len(candidates) == 0 || preferred != nil {
				if len(busy) > 0 {
					if route.Router == nil || cfg.Shadow || route.Wait <= 0 {
						return rc.Fail(503, "no_capacity")
					}
					if !now.Before(until) {
						return rc.Fail(503, "queue_timeout")
					}
					if ticket.Token != "" {
						if slices.Contains(busy, s.Accounts[ticket.ID]) {
							return nil
						}
						s.Queue = slices.DeleteFunc(s.Queue, func(w waiter) bool { return w.Token == l.key })
					}
					if len(s.Queue) >= cfg.MaxPendingTotal {
						return rc.Fail(503, "queue_full")
					}
					var target *Account
					for _, a := range busy {
						if s.waiting(a.ID) >= cfg.MaxPending || s.sessionFull(a.ID, request, cfg) {
							continue
						}
						if a == preferred {
							target = a
							break
						}
						if target == nil || a.ID == primary || target.ID != primary && s.waiting(a.ID) < s.waiting(target.ID) {
							target = a
						}
					}
					if target == nil {
						return rc.Fail(503, "queue_full")
					}
					if ticket.Enqueued == 0 {
						ticket.Enqueued = now.UnixNano()
					}
					warmWait = target == preferred
					ticket = waiter{Token: l.key, ID: target.ID, Session: key, Until: until.UnixNano(), Enqueued: ticket.Enqueued, Tenant: route.Tenant, Prefix: route.Trace.Root, Related: related[target.ID]}
					s.Queue = append(s.Queue, ticket)
					return nil
				}
				if waitingForAuth && route.Wait > 0 {
					if !now.Before(until) {
						return rc.Fail(503, "queue_timeout")
					}
					return nil
				}
				if limited {
					return rc.Fail(429, "upstream_limited")
				}
				if !known && catalog {
					return rc.Fail(503, "catalog_required")
				}
				if !known && missing {
					return rc.Fail(404, "model_not_found")
				}
				return rc.Fail(503, "no_healthy_account")
			}
			if selected == nil {
				selected = r.pick(candidates, now)
			}
			if len(renewalTried) == 0 && selected.RenewDue(now) {
				renew = selected
				return nil
			}
			if ticket.Token != "" {
				if !warmWait && !now.Before(until) {
					return rc.Fail(503, "queue_timeout")
				}
				s.Queue = slices.DeleteFunc(s.Queue, func(w waiter) bool { return w.Token == l.key })
			}
			if ticket.Token != "" && ticket.ID == selected.ID && !cfg.FairQueueDisabled {
				s.advance(ticket)
			}
			if route.Router != nil && !cfg.Shadow && !cfg.ProtectionDisabled && key != "" && request.Prefix != "" {
				s.Active[l.key] = activeSession{ID: selected.ID, Key: hotKey(selected.ID, request)}
			}
			if !r.BindingsDisabled && !route.DisableBinding && key != "" && !busyPrimary && (primary == selected.ID || !slices.Contains(candidates, s.Accounts[primary])) {
				maxEntries := r.BindingMaxEntries
				if maxEntries <= 0 {
					maxEntries = 10000
				}
				for len(s.Bindings) >= maxEntries && primary == "" {
					var oldest string
					for k, v := range s.Bindings {
						if oldest == "" || v.Until < s.Bindings[oldest].Until {
							oldest = k
						}
					}
					delete(s.Bindings, oldest)
				}
				ttl := r.BindingTTL
				if ttl <= 0 {
					ttl = 30 * time.Minute
				}
				s.Bindings[key] = binding{selected.ID, now.Add(ttl).Unix()}
			}
			selected.LastUsed = now.UnixNano()
			selected.Leases[l.key] = now.Unix() + 120
			l.Account = *selected
			return nil
		})
		if err != nil {
			if l.Account.ID != "" {
				return nil, &accountpolicy.LeaseAdmissionError{Cause: err}
			}
			return nil, err
		}
		if renew != nil {
			// Never hold the authority or an inference lease over the exchange.
			// Even when renewal fails a still-valid access token can remain usable.
			renewalTried[renew.ID] = true
			if route.Recheck != nil {
				allow, err = route.Recheck()
				if err != nil {
					return nil, err
				}
			}
			if allow == nil || allow[renew.ID] {
				if e := r.renewFor(ctx, renew.ID, false, renew.Ref); e != nil && Failure(e).Code == "account_busy" && time.Now().Before(until) {
					// A lease can win the race between selection and the durable
					// renewal claim. No token was sent in this case.
					delete(renewalTried, renew.ID)
				}
			}
			if route.Recheck != nil {
				allow, err = route.Recheck()
				if err != nil {
					return nil, err
				}
			}
			continue
		}
		if l.Account.ID != "" {
			ticket = waiter{}
			return l, nil
		}
		// A live lease may be draining, or another owner may be rotating.
		// Use the same deadline and read-only permission checks as queue waits.
		for {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(min(80*time.Millisecond, time.Until(until))):
			}
			// Re-evaluate the principal outside the authority transaction. Newly
			// granted accounts and revocations must both wake a blocked waiter.
			if route.Recheck != nil {
				latest, err := route.Recheck()
				if err != nil {
					return nil, err
				}
				changed := (latest == nil) != (allow == nil) || !maps.Equal(latest, allow)
				allow = latest
				if changed {
					warmWait = false
					break
				}
			}
			if !time.Now().Before(until) {
				if warmWait {
					break
				}
				return nil, rc.Fail(503, "queue_timeout")
			}
			raw, e := r.Authority.View(ctx, StateKey)
			if e != nil {
				return nil, e
			}
			s, e := r.decode(raw)
			if e != nil {
				return nil, e
			}
			if waitingForAuth && ticket.Token == "" {
				// Avoid authority writes during the wait. Wake for any usable account,
				// not just the first one that happened to be rotating.
				pending := false
				ready := false
				now := time.Now()
				for _, a := range s.Accounts {
					if allow != nil && !allow[a.ID] || route.Tried[a.ID] || !a.Enabled || a.Deleted {
						continue
					}
					reason := a.Reason(model)
					canRenew, wait := renewalState(a, reason, now)
					if reason == "" || canRenew {
						ready = true
						break
					}
					pending = pending || wait
				}
				if ready || !pending {
					break
				}
				continue
			}
			a := s.Accounts[ticket.ID]
			if a == nil || a.Reason(model) != "" || a.InFlight() < r.MaxInFlight && s.next(a.ID, l.key, cfg, time.Now()) {
				break
			}
			// Until the preferred slot opens, keep a single queue ticket and
			// poll read-only. Eligibility changes above force a fresh allocation.
			if warmWait {
				continue
			}
			ready := false
			for _, other := range s.Accounts {
				if (allow == nil || allow[other.ID]) && !route.Tried[other.ID] && other.Reason(model) == "" && other.InFlight() < r.MaxInFlight && s.waiting(other.ID) == 0 {
					ready = true
					break
				}
			}
			if ready {
				break
			}
		}
	}
}
func (a *Account) InFlight() int {
	n := len(a.Leases)
	for k := range a.Leases {
		if strings.HasPrefix(k, "refresh/") {
			n--
		}
	}
	return n
}
func (l *Lease) Keep(ctx context.Context, cancel context.CancelFunc) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c, stop := context.WithTimeout(ctx, 10*time.Second)
			err := l.r.edit(c, l.Account.ID, func(a *Account) error {
				if a.Leases[l.key] == 0 {
					return rc.Fail(409, "lease_lost")
				}
				a.Leases[l.key] = time.Now().Unix() + 120
				return nil
			})
			stop()
			if err != nil {
				cancel()
				return
			}
		}
	}
}
func (l *Lease) Finish(failure *rc.Failure, aborted bool) error {
	return l.Settle(failure, aborted, 0, false)
}

// Settle records the charge exactly once, in the same commit that frees capacity.
func (l *Lease) Settle(failure *rc.Failure, aborted bool, points float64, known bool) error {
	return l.settle(failure, aborted, points, known, failure == nil && !aborted)
}

// SettleDispatched records costs even when an accepted request loses its
// response. Explicit rejections and local failures still use Finish.
func (l *Lease) SettleDispatched(failure *rc.Failure, aborted bool, points float64, known bool) error {
	return l.settle(failure, aborted, points, known, true)
}

func (l *Lease) settle(failure *rc.Failure, aborted bool, points float64, known, charge bool) error {
	// A lost commit acknowledgement is stable for this handle. Retrying the
	// transaction could turn a vanished lease into a false acknowledgement.
	l.settleOnce.Do(func() {
		l.settleErr = ErrSettlementSkipped
		l.settleErr = l.commitSettlement(failure, aborted, points, known, charge)
	})
	return l.settleErr
}

func (l *Lease) commitSettlement(failure *rc.Failure, aborted bool, points float64, known, charge bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var skipped bool
	err := l.r.change(ctx, func(s *state) error {
		a := s.Accounts[l.Account.ID]
		if a == nil || a.Deleted {
			return rc.Fail(404, "account_not_found")
		}
		if a.Leases[l.key] == 0 {
			skipped = charge
			return nil
		}
		if active, ok := s.Active[l.key]; ok && !aborted && failure == nil && l.Account.Ref == a.Ref {
			s.renew(active, l.cfg, time.Now())
		}
		delete(s.Active, l.key)
		delete(a.Leases, l.key)
		if l.Account.Ref != a.Ref {
			skipped = charge
			return nil
		}
		if charge {
			a.ChargeRevision++
			if known && points >= 0 && !math.IsInf(a.Spent+points, 0) {
				a.Spent += points
			} else if !l.Account.Free(l.model) {
				a.UnknownCharges++
			}
		}
		if aborted {
			return nil
		}
		if failure == nil {
			a.Success++
			a.LastSuccess = time.Now().Unix()
			a.Backoff = 0
			a.Consecutive = 0
			a.LastError = ""
			return nil
		}
		a.LastError = failure.Code
		now := time.Now().Unix()
		switch failure.Code {
		case "invalid_request", "invalid_messages":
			return nil
		case "credential_unavailable":
			// Local backend errors do not invalidate the session or affect
			// provider success rates. The next request can try the store again.
			return nil
		case "authorization_required":
			a.rejectAuthorization(failure)
		case "insufficient_balance":
			a.Exhausted = true
			a.ChargeRevision++
		case "model_rate_limited":
			a.Blocked[l.model] = max(a.Blocked[l.model], now+60, failure.RetryAt)
		case "account_restricted", "rate_limited":
			a.limit(failure, now)
		default:
			a.Consecutive++
			threshold, base, ceiling := l.r.BreakerThreshold, l.r.BreakerCooldown, l.r.BreakerMax
			if threshold <= 0 {
				threshold = 3
			}
			if a.Consecutive >= threshold {
				d := accountpolicy.BreakerDelay(base, ceiling, a.Backoff)
				a.Cooling = now + max(1, int64(d/time.Second))
				a.Backoff++
				a.Consecutive = 0
			}
		}
		a.LastFailure = now
		a.Failures++
		return nil
	})
	if err == nil && skipped {
		return ErrSettlementSkipped
	}
	return err
}
