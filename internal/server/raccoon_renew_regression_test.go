package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"workbuddy2api/internal/groups"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

func renewalTransport(rt *rr.Runtime, cb func(*http.Request) (*http.Response, error)) {
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		return &http.Client{Transport: raccoonStub(cb)}, nil
	}
}
func TestRaccoonRegressionAfterExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rt, id := renewableRaccoon(t)
		calls := 0
		renewalTransport(rt, func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Path == rc.RefreshPath {
				return mockRaccoonResponse(200, fmt.Sprintf(`{"data":{"access_token":%q,"refresh_token":"mock-new"}}`, fakeRaccoon("rotating").AccessToken))
			}
			return mockRaccoonResponse(200, testRaccoonCatalog)
		})
		if e := rt.Control(ctx, id, "enable", ""); e != nil {
			t.Fatal(e)
		}
		time.Sleep(61 * time.Minute)
		a, _ := rt.Get(ctx, id)
		before := a.RenewDue(time.Now())
		e := rt.Refresh(ctx, id, "credential", false)
		if e != nil {
			t.Fatal(e)
		}
		a, _ = rt.Get(ctx, id)
		if !before || a.RenewDue(time.Now()) || a.AuthFailed || calls != 2 || a.Version != 2 {
			t.Fatal("expired credential not recovered before collection")
		}
	})
}
func TestRaccoonRegressionSameAccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rt, id := renewableRaccoon(t)
		rt.Control(ctx, id, "enable", "")
		old := fakeRaccoon("rotating").AccessToken
		renewalTransport(rt, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == rc.RefreshPath {
				return mockRaccoonResponse(200, fmt.Sprintf(`{"data":{"access_token":%q,"refresh_token":"mock-new"}}`, old))
			}
			if r.URL.Path == rc.CatalogPath {
				return mockRaccoonResponse(200, testRaccoonCatalog)
			}
			return mockRaccoonResponse(401, "{}")
		})
		if e := rt.Refresh(ctx, id, "models", false); e != nil {
			t.Fatal(e)
		}
		if e := rt.Refresh(ctx, id, "balance", false); e == nil {
			t.Fatal("expected 401")
		}
		b, _ := rt.Get(ctx, id)
		rec, _ := rt.Secrets.Load(ctx, b.Ref)
		var saved rc.Credential
		_ = json.Unmarshal(rec.Payload, &saved)
		if !b.AuthFailed || b.LastRenewAt != 0 || b.RenewError != "refresh_unchanged" || b.Reason("paid") == "" || saved.RefreshToken != "mock-new" || b.CanRenew() {
			t.Fatal("unchanged rejected access treated as renewed or rotation lost")
		}
	})
}
func TestRaccoonRegressionBindingAfter401(t *testing.T) {
	ctx := t.Context()
	rt, id := renewableRaccoon(t)
	rt.Control(ctx, id, "enable", "")
	renewalTransport(rt, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == rc.CatalogPath {
			return mockRaccoonResponse(200, testRaccoonCatalog)
		}
		t.Fatal("unexpected renewal")
		return nil, nil

	})
	if e := rt.Refresh(ctx, id, "models", false); e != nil {
		t.Fatal(e)
	}
	rt.MaxInFlight = 2
	first, _ := rt.Acquire(ctx, "free", "", nil)
	second, _ := rt.Acquire(ctx, "free", "", nil)
	if first == nil || second == nil {
		t.Fatal("leases")
	}
	_ = first.Finish(rc.Classify(401, nil, ""), false)
	a, _ := rt.Get(ctx, id)
	_ = second.Finish(rc.Classify(401, []byte(`{"code":200811}`), ""), false)
	b, _ := rt.Get(ctx, id)
	if !a.RenewRequested || b.RenewDue(time.Now()) || !b.AuthFailed || b.RenewRequested || b.CanRenew() {
		t.Fatal("binding rejection lost")
	}
}
func TestRaccoonRegressionReimportAfterUncertain(t *testing.T) {
	ctx := t.Context()
	rt, id := renewableRaccoon(t)
	rt.Control(ctx, id, "enable", "")
	a, _ := rt.Get(ctx, id)
	rec, _ := rt.Secrets.Load(ctx, a.Ref)
	var c rc.Credential
	if json.Unmarshal(rec.Payload, &c) != nil {
		t.Fatal("decode")
	}
	sends := 0
	renewalTransport(rt, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == rc.RefreshPath {
			sends++
			return mockRaccoonResponse(503, "{}")
		}
		return mockRaccoonResponse(200, testRaccoonCatalog)
	})
	_ = rt.Renew(ctx, id, true)
	failed, _ := rt.Get(ctx, id)
	_, e := rt.ImportChecked(ctx, c, "", id, rr.Scheduling{}, nil, nil, a.ImportRevision())
	updated, _ := rt.Get(ctx, id)
	_ = rt.Renew(ctx, id, true)
	if failed.RenewError != "refresh_uncertain" || e == nil || updated.RenewError == "" || sends != 1 {
		t.Fatal("stale preview replayed")
	}
	if _, e = rt.Import(ctx, c, "", id); e == nil {
		t.Fatal("manual import replayed")
	}
	c.RefreshToken = "different"
	if _, e = rt.Import(ctx, c, "", id); e != nil {
		t.Fatal(e)
	}
}
func TestRaccoonRegressionAccessOnlyReply(t *testing.T) {
	ctx := t.Context()
	rt, id := renewableRaccoon(t)
	rt.Control(ctx, id, "enable", "")
	renewalTransport(rt, func(r *http.Request) (*http.Response, error) {
		return mockRaccoonResponse(200, fmt.Sprintf(`{"data":{"access_token":%q}}`, fakeRaccoon("rotating").AccessToken+"B"))
	})
	e := rt.Renew(ctx, id, true)
	a, _ := rt.Get(ctx, id)
	rec, _ := rt.Secrets.Load(ctx, a.Ref)
	var c rc.Credential
	_ = json.Unmarshal(rec.Payload, &c)
	if e != nil || c.RefreshToken != "" || a.CanRenew() || a.Renewable || a.LastRenewAt == 0 {
		t.Fatal("missing refresh reused")
	}
	c.RefreshToken = "mock-old"
	if _, err := rt.Import(ctx, c, "", id); err == nil {
		t.Fatal("retired token reimported")
	}
}
func TestRaccoonRegressionSameCredentialBalance(t *testing.T) {
	ctx := t.Context()
	rt, id := renewableRaccoon(t)
	rt.Control(ctx, id, "enable", "")
	renewalTransport(rt, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == rc.BalancePath {
			return mockRaccoonResponse(200, `{"data":{"available_points":0}}`)
		}
		return mockRaccoonResponse(200, testRaccoonCatalog)
	})
	_ = rt.Refresh(ctx, id, "models", false)
	_ = rt.Refresh(ctx, id, "balance", false)
	a, _ := rt.Get(ctx, id)
	rec, _ := rt.Secrets.Load(ctx, a.Ref)
	var c rc.Credential
	_ = json.Unmarshal(rec.Payload, &c)
	_, e := rt.ImportChecked(ctx, c, "", id, rr.Scheduling{}, nil, nil, a.ImportRevision())
	b, _ := rt.Get(ctx, id)
	if !a.Exhausted || e != nil || !b.Exhausted || b.Reason("paid") != "insufficient_balance" || b.BalanceAt != a.BalanceAt || b.Reason("free") != "" {
		t.Fatal("replacement erased financial state")
	}
}

func TestRaccoonCollectionRefreshRetryAndPacing(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		rt, id := renewableRaccoon(t)
		ctx := t.Context()
		if !disabled {
			if err := rt.Control(ctx, id, "enable", ""); err != nil {
				t.Fatal(err)
			}
		}
		calls, waits := 0, 0
		renewalTransport(rt, func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return mockRaccoonResponse(401, "{}")
			}
			if calls == 2 && r.URL.Path == rc.RefreshPath {
				return mockRaccoonResponse(200, fmt.Sprintf(`{"data":{"access_token":%q,"refresh_token":"next"}}`, fakeRaccoon("rotating").AccessToken+"new"))
			}
			if calls != 3 || !strings.HasSuffix(r.Header.Get("Authorization"), "new") {
				t.Fatal("unbounded retry or stale credentials")
			}
			return mockRaccoonResponse(200, `{"data":{"available_points":12}}`)
		})
		e := rt.RefreshPaced(ctx, id, "balance", true, func(context.Context) error { waits++; return nil })
		a, _ := rt.Get(ctx, id)
		if waits != calls || disabled && (e == nil || calls != 1 || a.Enabled) || !disabled && (e != nil || calls != 3 || a.Balance == nil || *a.Balance != 12 || a.AuthFailed) {
			t.Fatalf("disabled=%v calls=%d wait=%d err=%v", disabled, calls, waits, e)
		}
	}
}
func TestRaccoonRouteRenewalGuards(t *testing.T) {
	for _, elapsed := range []time.Duration{51 * time.Minute, 61 * time.Minute} {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			rt, id := renewableRaccoon(t)
			if e := rt.Control(ctx, id, "enable", ""); e != nil {
				t.Fatal(e)
			}
			rotations := 0
			renewalTransport(rt, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == rc.CatalogPath {
					return mockRaccoonResponse(200, testRaccoonCatalog)
				}
				rotations++
				return mockRaccoonResponse(200, fmt.Sprintf(`{"data":{"access_token":%q,"refresh_token":"next"}}`, fakeRaccoon("rotating").AccessToken))
			})
			if e := rt.Refresh(ctx, id, "models", false); e != nil {
				t.Fatal(e)
			}
			time.Sleep(elapsed)
			_, _ = rt.Acquire(ctx, "free", "", map[string]bool{})
			_, _ = rt.Acquire(ctx, "missing", "", nil)
			if rotations != 0 {
				t.Fatal("unauthorized or unrelated account rotated")
			}
			lease, e := rt.Acquire(ctx, "free", "", nil)
			if e != nil || lease.Account.Version != 2 || rotations != 1 {
				t.Fatal("expected one preflight renewal", e)
			}
			_ = lease.Finish(nil, true)
		})
	}
}
func TestRaccoonRenewWindowAndOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rt, id := renewableRaccoon(t)
		if e := rt.Control(ctx, id, "enable", ""); e != nil {
			t.Fatal(e)
		}
		rt.RenewBefore = 2 * time.Minute
		time.Sleep(54 * time.Minute)
		a, _ := rt.Get(ctx, id)
		if a.RenewDue(time.Now()) {
			t.Fatal("early refresh")
		}
		time.Sleep(5 * time.Minute)
		a, _ = rt.Get(ctx, id)
		if !a.RenewDue(time.Now()) {
			t.Fatal("window ignored")
		}
		rt.RenewBefore = -1
		time.Sleep(2 * time.Minute)
		_ = rt.Refresh(ctx, id, "balance", false)
		a, _ = rt.Get(ctx, id)
		if a.AuthFailed || a.RenewDue(time.Now()) || !a.CanRenew() {
			t.Fatal("local expiry blocked manual renewal or ignored off")
		}
	})
}
func TestRaccoonImportProgress(t *testing.T) {
	rt := testRaccoon()
	gs, e := groups.New(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Groups: gs, Raccoon: rt, RaccoonEnabled: true})
	raw := fmt.Sprintf(`{"accounts":[{"access_token":%q},{"access_token":%q}]}`, fakeRaccoon("p1").AccessToken, fakeRaccoon("p2").AccessToken)
	req := httptest.NewRequest("POST", "/admin/providers/raccoon/accounts/import", strings.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("Accept", "application/x-ndjson")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 || !w.Flushed || strings.Contains(w.Body.String(), "synthetic.") {
		t.Fatal("invalid stream", w.Code)
	}
	dec := json.NewDecoder(w.Body)
	for i := 1; i <= 2; i++ {
		var event struct{ Completed, Total, Success int }
		if dec.Decode(&event) != nil || event.Total != 2 || event.Completed != i || event.Success != i {
			t.Fatal("missing progress", i)
		}
	}
	var result struct {
		Success int
		Results []raccoonImportRow
	}
	if dec.Decode(&result) != nil || result.Success != 2 || len(result.Results) != 2 {
		t.Fatal("missing receipt")
	}
}

func TestRaccoonChat401DoesNotReplay(t *testing.T) {
	ctx := t.Context()
	rt, id := renewableRaccoon(t)
	if e := rt.Control(ctx, id, "enable", ""); e != nil {
		t.Fatal(e)
	}
	var chats, rotations atomic.Int32
	renewalTransport(rt, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case rc.CatalogPath:
			return mockRaccoonResponse(200, testRaccoonCatalog)
		case rc.RefreshPath:
			rotations.Add(1)
			return mockRaccoonResponse(200, fmt.Sprintf(`{"data":{"access_token":%q,"refresh_token":"new"}}`, fakeRaccoon("rotating").AccessToken+"B"))
		default:
			chats.Add(1)
			return mockRaccoonResponse(401, "{}")
		}
	})
	if e := rt.Refresh(ctx, id, "models", false); e != nil {
		t.Fatal(e)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: rt, RaccoonEnabled: true})
	w := codeArtsRequest(h, "POST", "/v1/chat/completions", testAPIKey, parityChat)
	if w.Code == 200 {
		t.Fatal("rejected inference returned success")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		a, e := rt.Get(ctx, id)
		if e == nil && a.Version == 2 && !a.AuthFailed && len(a.PendingCleanup) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no immediate background renewal")
		}
		time.Sleep(time.Millisecond)
	}
	if chats.Load() != 1 || rotations.Load() != 1 {
		t.Fatal("chat or credential exchange replayed")
	}
}

func TestRaccoonReconcilePartialRotation(t *testing.T) {
	for _, accessOnly := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			rt, id := renewableRaccoon(t)
			if e := rt.Control(ctx, id, "enable", ""); e != nil {
				t.Fatal(e)
			}
			rt.Secrets = reacquireStore{rt.Secrets}
			calls := 0
			renewalTransport(rt, func(*http.Request) (*http.Response, error) {
				calls++
				if accessOnly {
					return mockRaccoonResponse(200, fmt.Sprintf(`{"data":{"access_token":%q,"refresh_token":"mock-old"}}`, fakeRaccoon("rotating").AccessToken+"B"))
				}
				return mockRaccoonResponse(200, `{"data":{"refresh_token":"replacement-only"}}`)
			})
			if e := rt.Renew(ctx, id, true); e == nil || rr.Failure(e).Code != "refresh_uncertain" {
				t.Fatal("lost write not pending")
			}
			time.Sleep(3 * time.Minute)
			restarted := *rt
			err := restarted.Renew(ctx, id, false)
			a, _ := rt.Get(ctx, id)
			if calls != 1 || a.Version != 2 || a.RenewAttempt != "" || a.CanRenew() {
				t.Fatal("incorrect recovery or token replay")
			}
			if accessOnly {
				if err != nil || a.Renewable || a.LastRenewAt == 0 {
					t.Fatal("access-only rotation lost")
				}
			} else if err == nil || a.RenewError != "refresh_unchanged" || a.LastRenewAt != 0 || !a.Renewable {
				t.Fatal("refresh-only response treated as success")
			}
		})
	}
}

func TestRaccoonReauthorizationRejectsConcurrentChange(t *testing.T) {
	ctx := t.Context()
	rt, id := renewableRaccoon(t)
	if e := rt.Control(ctx, id, "enable", ""); e != nil {
		t.Fatal(e)
	}
	a, _ := rt.Get(ctx, id)
	renewalTransport(rt, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == rc.RefreshPath {
			return mockRaccoonResponse(502, "{}")
		}
		if e := rt.Renew(ctx, id, true); e == nil {
			t.Fatal("expected uncertain renewal")
		}
		return mockRaccoonResponse(200, testRaccoonCatalog)
	})
	c := fakeRaccoon("rotating")
	c.RefreshToken = "mock-old"
	_, err := rt.ImportChecked(ctx, c, "", id, rr.Scheduling{}, nil, nil, a.ImportRevision())
	b, _ := rt.Get(ctx, id)
	if err == nil || rr.Failure(err).Code != "account_changed" || b.Ref != a.Ref || b.RenewError != "refresh_uncertain" {
		t.Fatal("late import erased failed exchange")
	}
}

func TestRaccoonRouteWaitsForExistingExchange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rt, id := renewableRaccoon(t)
		if e := rt.Control(ctx, id, "enable", ""); e != nil {
			t.Fatal(e)
		}
		started := make(chan struct{})
		renewalTransport(rt, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == rc.CatalogPath {
				return mockRaccoonResponse(200, testRaccoonCatalog)
			}
			close(started)
			time.Sleep(200 * time.Millisecond)
			return mockRaccoonResponse(200, fmt.Sprintf(`{"data":{"access_token":%q,"refresh_token":"next"}}`, fakeRaccoon("rotating").AccessToken+"B"))
		})
		if e := rt.Refresh(ctx, id, "models", false); e != nil {
			t.Fatal(e)
		}
		done := make(chan error, 1)
		go func() { done <- rt.Renew(ctx, id, true) }()
		<-started
		lease, e := rt.AcquireRoute(ctx, "paid", "", nil, rr.Route{Wait: time.Second})
		if e != nil || lease.Account.Version != 2 {
			t.Fatal("did not wait for rotation", e)
		}
		_ = lease.Finish(nil, true)
		if e := <-done; e != nil {
			t.Fatal(e)
		}
	})
}
