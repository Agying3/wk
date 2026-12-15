package server

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

func enableWithRaccoonCatalog(t *testing.T, rt *rr.Runtime, id string) {
	t.Helper()
	if err := rt.Control(t.Context(), id, "enable", ""); err != nil {
		t.Fatal(err)
	}
	if err := rt.Refresh(t.Context(), id, "models", false); err != nil {
		t.Fatal(err)
	}
}
func rotatedMockAuthorization(sub string, n int) (*http.Response, error) {
	return mockRaccoonResponse(200, fmt.Sprintf(`{"data":{"access_token":%q,"refresh_token":"next-%d"}}`, fakeRaccoon(sub).AccessToken+fmt.Sprintf("-new-%d", n), n))
}
func TestRaccoonExpiredPoolFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, id := renewableRaccoon(t)
		ctx := t.Context()
		b := fakeRaccoon("backup")
		b.RefreshToken = "backup-mock"
		id2, e := rt.Import(ctx, b, "", "")
		if e != nil {
			t.Fatal(e)
		}
		subs := map[string]string{id: "rotating", id2: "backup"}
		calls := 0
		rt.Transport = func(ctx context.Context, who, why string) (*http.Client, error) {
			return &http.Client{Transport: raccoonStub(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == rc.CatalogPath {
					return mockRaccoonResponse(200, testRaccoonCatalog)
				}
				calls++
				if calls == 1 {
					return mockRaccoonResponse(401, "{}")
				}
				return rotatedMockAuthorization(subs[who], calls)
			})}, nil
		}
		enableWithRaccoonCatalog(t, rt, id)
		enableWithRaccoonCatalog(t, rt, id2)
		time.Sleep(61 * time.Minute)
		first, e := rt.Acquire(ctx, "paid", "", nil)
		n := calls
		if first != nil {
			_ = first.Finish(nil, true)
		}
		all, _ := rt.List(ctx)
		due := 0
		for _, a := range all {
			if a.RenewDue(time.Now()) {
				due++
			}
		}
		next, e2 := rt.Acquire(ctx, "paid", "", nil)
		if next != nil {
			_ = next.Finish(nil, true)
		}
		if e != nil || first == nil || n != 2 || due != 0 || e2 != nil || calls != 2 {
			t.Fatal("failed exchange blocked a usable backup or replayed the failed account", e, e2, n, due, calls)
		}
	})
}
func TestRaccoonRenewBackoffAnd401(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rt, id := renewableRaccoon(t)
		rt.RenewBefore = 24 * time.Hour
		calls := 0
		renewalTransport(rt, func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == rc.CatalogPath {
				return mockRaccoonResponse(200, testRaccoonCatalog)
			}
			calls++
			return rotatedMockAuthorization("rotating", calls)
		})
		enableWithRaccoonCatalog(t, rt, id)
		l, e := rt.Acquire(ctx, "free", "", nil)
		if e != nil {
			t.Fatal(e)
		}
		if e = l.Finish(rc.Classify(401, nil, ""), false); e != nil {
			t.Fatal(e)
		}
		e = rt.RecoverUnauthorized(ctx, l.Account)
		a, _ := rt.Get(ctx, id)
		if e != nil || a.AuthFailed || a.RenewRequested || a.Version != 3 || calls != 2 || a.RenewDue(time.Now()) {
			t.Fatal("proactive wait prevented urgent recovery or caused a loop", e, calls)
		}
	})
}
func TestRaccoonLostStoreReplacement(t *testing.T) {
	ctx := t.Context()
	rt, id := renewableRaccoon(t)
	a, _ := rt.Get(ctx, id)
	if e := rt.Secrets.Delete(ctx, a.Ref); e != nil {
		t.Fatal(e)
	}
	n := 0
	renewalTransport(rt, func(*http.Request) (*http.Response, error) { n++; return mockRaccoonResponse(200, testRaccoonCatalog) })
	c := fakeRaccoon("rotating")
	c.AccessToken += "repaired"
	c.RefreshToken = "fresh-mock"
	_, e := rt.Import(ctx, c, "", id)
	b, _ := rt.Get(ctx, id)
	if e != nil || n != 1 || b.Version != a.Version+1 || b.Ref == a.Ref || b.Enabled || b.Scheduling.Weight != 2 || !b.Renewable || len(b.PendingCleanup) != 0 {
		t.Fatal("could not repair missing credential", e, n)
	}
}
func TestRaccoonCancelledInference(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, id := renewableRaccoon(t)
		ctx := t.Context()
		call, cancel := context.WithCancel(ctx)
		defer cancel()
		started := make(chan struct{})
		renewalTransport(rt, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == rc.CatalogPath {
				return mockRaccoonResponse(200, testRaccoonCatalog)
			}
			close(started)
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-time.After(1 * time.Second):
				return rotatedMockAuthorization("rotating", 1)
			}
		})
		enableWithRaccoonCatalog(t, rt, id)
		time.Sleep(51 * time.Minute)
		go func() { <-started; cancel() }()
		_, e := rt.Acquire(call, "paid", "", nil)
		a, _ := rt.Get(ctx, id)
		if e != context.Canceled || a.RenewError != "" || !a.CanRenew() || a.Version != 2 || !a.RenewDue(time.Now().Add(time.Hour)) || len(a.Leases) != 0 {
			t.Fatal("caller cancellation discarded credential or started inference", e)
		}
	})
}
func TestRaccoonInFlightExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, id := renewableRaccoon(t)
		ctx := t.Context()
		rt.MaxInFlight = 2
		rt.RenewBefore = time.Minute
		calls := 0
		renewalTransport(rt, func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == rc.CatalogPath {
				return mockRaccoonResponse(200, testRaccoonCatalog)
			}
			calls++
			return rotatedMockAuthorization("rotating", calls)
		})
		enableWithRaccoonCatalog(t, rt, id)
		time.Sleep(59*time.Minute - 5*time.Second)
		held, e := rt.Acquire(ctx, "paid", "", nil)
		if e != nil {
			t.Fatal(e)
		}
		time.Sleep(66 * time.Second)
		start := time.Now()
		go func() { time.Sleep(200 * time.Millisecond); _ = held.Finish(nil, true) }()
		l, e := rt.AcquireRoute(ctx, "paid", "", nil, rr.Route{Wait: time.Second})
		if l != nil {
			_ = l.Finish(nil, true)
		}
		delay := time.Since(start)
		time.Sleep(300 * time.Millisecond)
		l, e2 := rt.Acquire(ctx, "paid", "", nil)
		if l != nil {
			_ = l.Finish(nil, true)
		}
		if e != nil || e2 != nil || delay < 200*time.Millisecond || delay >= time.Second || calls != 1 {
			t.Fatal("did not wait for in-flight request before renewal", e, e2, delay, calls)
		}
	})
}
func TestRaccoonSummaryAfter402(t *testing.T) {
	ctx := t.Context()
	rt, id := renewableRaccoon(t)
	renewalTransport(rt, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == rc.BalancePath {
			return mockRaccoonResponse(200, `{"data":{"available_points":37}}`)
		}
		return mockRaccoonResponse(200, testRaccoonCatalog)
	})
	enableWithRaccoonCatalog(t, rt, id)
	if err := rt.Refresh(ctx, id, "balance", false); err != nil {
		t.Fatal(err)
	}
	lease, e := rt.Acquire(ctx, "paid", "", nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = lease.Finish(rc.Classify(402, nil, ""), false); e != nil {
		t.Fatal(e)
	}
	a, _ := rt.Get(ctx, id)
	if a.Balance == nil || *a.Balance != 37 || a.EffectiveBalance() != nil || !a.BalanceUnconfirmed() || !a.Exhausted || a.Reason("free") != "" || a.Reason("paid") == "" || raccoonRow(a)["balance_unconfirmed"] != true {
		t.Fatal("unverified balance was treated as known")
	}
	if e = rt.Refresh(ctx, id, "balance", false); e != nil {
		t.Fatal(e)
	}
	a, _ = rt.Get(ctx, id)
	if a.BalanceUnconfirmed() || a.EffectiveBalance() == nil || *a.EffectiveBalance() != 37 || a.Reason("paid") != "" {
		t.Fatal("successful balance check did not recover")
	}
}
func TestRaccoonRenewalHonorsRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rt, id := renewableRaccoon(t)
		calls := 0
		renewalTransport(rt, func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == rc.CatalogPath {
				return mockRaccoonResponse(200, testRaccoonCatalog)
			}
			calls++
			if calls == 1 {
				resp, e := mockRaccoonResponse(429, "{}")
				resp.Header = http.Header{"Retry-After": []string{"120"}}
				return resp, e
			}
			return rotatedMockAuthorization("rotating", calls)
		})
		enableWithRaccoonCatalog(t, rt, id)
		if err := rt.Renew(ctx, id, true); err == nil || rr.Failure(err).Code != "rate_limited" {
			t.Fatal("expected rate limit")
		}
		l, e := rt.Acquire(ctx, "paid", "", nil)
		if e != nil {
			t.Fatal(e)
		}
		if e = l.Finish(rc.Classify(401, nil, ""), false); e != nil {
			t.Fatal(e)
		}
		_ = rt.RecoverUnauthorized(ctx, l.Account)
		a, _ := rt.Get(ctx, id)
		if slices.Contains(raccoonRow(a)["capabilities"].(map[string]any)["actions"].([]string), "keepalive") {
			t.Fatal("keepalive offered during provider backoff")
		}
		time.Sleep(119 * time.Second)
		if err := rt.Renew(ctx, id, true); err == nil || calls != 1 {
			t.Fatal("bypassed Retry-After")
		}
		time.Sleep(time.Second)
		if err := rt.Renew(ctx, id, false); err != nil || calls != 2 {
			t.Fatal("authorization recovery failed after Retry-After", err)
		}
	})
}

func TestRaccoonMissingSecretMustBeVerified(t *testing.T) {
	ctx := t.Context()
	rt, id := renewableRaccoon(t)
	a, _ := rt.Get(ctx, id)
	unavailable := &raccoonFaultStore{Store: rt.Secrets, failLoad: true}
	rt.Secrets = unavailable
	calls := 0
	renewalTransport(rt, func(*http.Request) (*http.Response, error) { calls++; return mockRaccoonResponse(401, "{}") })
	c := fakeRaccoon("rotating")
	c.RefreshToken = "fresh-mock"
	if _, e := rt.Import(ctx, c, "", id); e == nil || rr.Failure(e).Code != "credential_unavailable" || calls != 0 {
		t.Fatal("transient failure mistaken for missing secret")
	}
	unavailable.failLoad = false
	if e := rt.Secrets.Delete(ctx, a.Ref); e != nil {
		t.Fatal(e)
	}
	if _, e := rt.Import(ctx, c, "", id); e == nil || rr.Failure(e).Code != "authorization_required" || calls != 1 {
		t.Fatal("unverified replacement")
	}
	b, _ := rt.Get(ctx, id)
	if b.Ref != a.Ref || b.Version != a.Version {
		t.Fatal("failed recovery altered original")
	}
}

func TestRaccoonExpiredPoolRenewalBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rt := testRaccoon()
		attempts := map[string]int{}
		rt.Transport = func(ctx context.Context, who, why string) (*http.Client, error) {
			return &http.Client{Transport: raccoonStub(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == rc.CatalogPath {
					return mockRaccoonResponse(200, testRaccoonCatalog)
				}
				attempts[who]++
				return mockRaccoonResponse(401, "{}")
			})}, nil
		}
		for i := 0; i < 5; i++ {
			c := fakeRaccoon(fmt.Sprint("expired-", i))
			c.RefreshToken = fmt.Sprint("mock-", i)
			id, e := rt.Import(ctx, c, "", "")
			if e != nil {
				t.Fatal(e)
			}
			enableWithRaccoonCatalog(t, rt, id)
		}
		time.Sleep(61 * time.Minute)
		if _, e := rt.Acquire(ctx, "paid", "", nil); e == nil || len(attempts) != 3 {
			t.Fatal("wrong number of attempted accounts", len(attempts))
		}
		for _, n := range attempts {
			if n != 1 {
				t.Fatal("repeated a credential exchange")
			}
		}
	})
}

func TestRaccoonRenewManualDuringProactiveWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rt, id := renewableRaccoon(t)
		calls := 0
		rt.RenewBefore = 24 * time.Hour
		renewalTransport(rt, func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == rc.CatalogPath {
				return mockRaccoonResponse(200, testRaccoonCatalog)
			}
			calls++
			return rotatedMockAuthorization("rotating", calls)
		})
		enableWithRaccoonCatalog(t, rt, id)
		a, err := rt.Get(ctx, id)
		if err != nil || calls != 1 || a.RenewDue(time.Now()) || a.RenewNotBefore(false) <= time.Now().Unix() || !slices.Contains(raccoonRow(a)["capabilities"].(map[string]any)["actions"].([]string), "keepalive") {
			t.Fatal("manual renewal unavailable while proactive renewal paused", err, calls)
		}
		if err := rt.Renew(ctx, id, true); err != nil || calls != 2 {
			t.Fatal("manual renewal blocked", err, calls)
		}
	})
}

func TestRaccoonRenewMissingHistory(t *testing.T) {
	ctx := t.Context()
	rt, id := renewableRaccoon(t)
	if err := rt.Control(ctx, id, "enable", ""); err != nil {
		t.Fatal(err)
	}
	calls := 0
	renewalTransport(rt, func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Path == rc.CatalogPath {
			return mockRaccoonResponse(200, testRaccoonCatalog)
		}
		return mockRaccoonResponse(401, "{}")
	})
	if e := rt.Renew(ctx, id, true); e == nil || rr.Failure(e).Code != "refresh_rejected" {
		t.Fatal("expected rejection", e)
	}
	a, _ := rt.Get(ctx, id)
	if err := rt.Secrets.Delete(ctx, a.Ref); err != nil {
		t.Fatal(err)
	}
	c := fakeRaccoon("rotating")
	c.RefreshToken = "mock-old"
	if _, err := rt.Import(ctx, c, "", id); err == nil || rr.Failure(err).Code != "refresh_history_missing" || calls != 1 {
		t.Fatal("accepted unverifiable history", err, calls)
	}
	c.RefreshToken = ""
	if _, err := rt.Import(ctx, c, "", id); err != nil || calls != 2 {
		t.Fatal("access-only repair failed", err, calls)
	}
	c.RefreshToken = "fresh-mock"
	if _, err := rt.Import(ctx, c, "", id); err != nil || calls != 3 {
		t.Fatal("new authorization unavailable", err, calls)
	}
}
