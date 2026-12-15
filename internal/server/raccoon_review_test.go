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

	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/collection"
	"workbuddy2api/internal/collectionservice"
	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

func TestRaccoonOptionalForbidden(t *testing.T) {
	for _, tc := range []struct {
		resource           string
		status             int
		body, code, reason string
	}{
		{"usage", 403, `{"error":{"code":"feature_forbidden"}}`, "resource_forbidden", ""},
		{"tasks", 403, `{}`, "resource_forbidden", ""},
		{"session", 403, `{}`, "resource_forbidden", ""},
		{"usage", 403, `{"code":"invalid_token"}`, "authorization_required", "authorization_required"},
		{"session", 401, `{}`, "authorization_required", "authorization_required"},
		{"tasks", 403, `{"code":200108}`, "account_restricted", "disabled"},
		{"models", 403, `{}`, "authorization_required", "authorization_required"},
	} {
		t.Run(tc.resource+"/"+tc.code, func(t *testing.T) {
			rt, id, _ := raccoonRegressionFixture(t)
			rt.Transport = func(context.Context, string, string) (*http.Client, error) {
				return &http.Client{Transport: raccoonStub(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == rc.CatalogPath && tc.resource != "models" {
						return mockRaccoonResponse(200, testRaccoonCatalog)
					}
					return mockRaccoonResponse(tc.status, tc.body)
				})}, nil
			}
			ctx := t.Context()
			err := rt.Refresh(ctx, id, tc.resource, false)
			if err == nil || rr.Failure(err).Code != tc.code {
				t.Fatal("wrong failure", err)
			}
			if tc.reason == "" {
				if err := rt.Refresh(ctx, id, "models", false); err != nil {
					t.Fatal(err)
				}
			}
			a, err := rt.Get(ctx, id)
			if err != nil || a.Reason("paid") != tc.reason || a.RefreshErrors[tc.resource] != tc.code {
				t.Fatal("incorrect scope of resource error", err)
			}
		})
	}
}

func TestRaccoonScheduleAfterQueueFull(t *testing.T) {
	rt := testRaccoon()
	rt.AutoInterval = 30 * time.Minute
	rt.CheckSession = true
	rt.CollectBills = true
	rt.CollectClaim = true
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	id, e := rt.Import(ctx, fakeRaccoon("review"), "", "")
	if e != nil {
		t.Fatal(e)
	}
	if e = rt.Control(ctx, id, "enable", ""); e != nil {
		t.Fatal(e)
	}
	calls := 0
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		return &http.Client{Transport: raccoonStub(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Path != rc.UserInfoPath {
				t.Fatal("wrong path")
			}
			return mockRaccoonResponse(200, `{"data":{"trusted_device":true}}`)
		})}, nil
	}
	hold := make(chan struct{})
	m, e := collection.New(collection.Options{Store: growthSnapshotFixture{}, Run: func(ctx context.Context, target collection.Target, snap collection.Snapshot) (json.RawMessage, error) {
		select {
		case <-hold:
		case <-ctx.Done():
		}
		return json.RawMessage("null"), nil
	}})
	if e != nil {
		t.Fatal(e)
	}
	defer m.Close()
	for i := 0; i < 20; i++ {
		_, e = m.Submit(collection.Request{UIDs: []string{fmt.Sprint(i)}, Resources: []string{"balance"}})
		if e != nil {
			t.Fatal(e)
		}
	}
	waitDrain := func() {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			jobs, _ := m.List()
			finished := true
			for _, job := range jobs {
				if job.Done != job.Total {
					finished = false
					break
				}
			}
			if finished {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatal("collection queue did not drain")
	}
	tick := func(now time.Time) error {
		a, e := rt.Get(ctx, id)
		if e != nil {
			t.Fatal(e)
		}
		return collectionservice.ScheduleRaccoon(ctx, rt, m, a, now)
	}
	if e := tick(time.Now()); e == nil {
		t.Fatal("expected full queue")
	}
	a, _ := rt.Get(ctx, id)
	if a.SessionAt == 0 {
		t.Fatal("session did not run")
	}
	close(hold)
	waitDrain()
	if e := tick(time.Now().Add(time.Minute)); e != nil {
		t.Fatal(e)
	}
	waitDrain()
	b, _ := rt.Get(ctx, id)
	if calls != 1 || b.SessionAt != a.SessionAt {
		t.Fatal("session checked twice")
	}
	for _, name := range []string{"balance", "models", "usage", "tasks"} {
		if m.Snapshot("raccoon/"+id, name).LastSuccess == 0 {
			t.Fatal("not retried", name)
		}
	}
}

func raccoonQueueFixture(t *testing.T) (*rr.Runtime, string, string) {
	t.Helper()
	rt, id, _ := raccoonRegressionFixture(t)
	ctx := t.Context()
	second, e := rt.Import(ctx, fakeRaccoon("second"), "", "")
	if e != nil {
		t.Fatal(e)
	}
	if rt.Control(ctx, second, "enable", "") != nil || rt.Refresh(ctx, second, "models", false) != nil {
		t.Fatal("setup")
	}
	return rt, id, second
}

func TestRaccoonQueueNewEligibility(t *testing.T) {
	rt, id, second := raccoonQueueFixture(t)
	ctx := t.Context()
	only := map[string]bool{id: true}
	held, e := rt.Acquire(ctx, "paid", "first", only)
	if e != nil {
		t.Fatal(e)
	}
	defer held.Finish(nil, true)
	router, _ := cacheroute.New(cacheroute.Config{Salt: []byte("test")})
	checks := 0
	lease, e := rt.AcquireRoute(ctx, "paid", "waiting", only, rr.Route{Router: router, Wait: 2 * time.Second, Recheck: func() (map[string]bool, error) { checks++; return map[string]bool{second: true}, nil }})
	if lease != nil {
		defer lease.Finish(nil, true)
	}
	if e != nil || checks == 0 || lease.Account.ID != second {
		t.Error("newly eligible idle account was ignored")
	}
}

type pausedRaccoonLoadStore struct {
	credentialstore.Store
	loaded, release chan struct{}
	paused          atomic.Bool
}

func (s *pausedRaccoonLoadStore) Load(ctx context.Context, ref string) (credentialstore.Record, error) {
	rec, e := s.Store.Load(ctx, ref)
	if s.paused.CompareAndSwap(false, true) {
		close(s.loaded)
		<-s.release
	}
	return rec, e
}

func TestRaccoonExportDuringReauthorization(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	gs, err := groups.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if e := gs.ChangeAccountGroups(provider.GroupKey(provider.Raccoon, id), provider.Raccoon, groups.RegionCN, []string{"default"}, "replace"); e != nil {
		t.Fatal(e)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Groups: gs, Raccoon: rt, RaccoonEnabled: true})
	proxy := &pausedRaccoonLoadStore{Store: rt.Secrets, loaded: make(chan struct{}), release: make(chan struct{})}
	rt.Secrets = proxy
	const pw = "synthetic-review-only"
	body, _ := json.Marshal(raccoonTransferRequest{IDs: []string{id}, Password: pw})
	out := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := codeArtsRequest(h, "POST", "/admin/providers/raccoon/accounts/transfer/export", testAPIKey, string(body))
		out <- w
	}()
	select {
	case <-proxy.loaded:
	case <-time.After(3 * time.Second):
		t.Fatal("no export")
	}
	updated := fakeRaccoon("review")
	updated.DeviceID = "new-device"
	doc, _ := json.Marshal(map[string]any{"accounts": []rc.Credential{updated}})
	w := codeArtsRequest(h, "POST", "/admin/providers/raccoon/accounts/"+id+"/reauthorize", testAPIKey, string(doc))
	close(proxy.release)
	if w.Code != 200 {
		t.Fatal("reauthorization", w.Code)
	}
	reply := <-out
	var result struct {
		Error      string
		Ciphertext string
	}
	if reply.Code != 409 || json.Unmarshal(reply.Body.Bytes(), &result) != nil || result.Error != "raccoon_export_changed" || result.Ciphertext != "" {
		t.Fatal("stale authorization released", reply.Code)
	}
}

func TestRaccoonWarmWaitBudget(t *testing.T) {
	for _, mode := range []string{"release", "timeout", "too-slow", "revoked", "queue-full", "no-grants", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rt, warm, cold := raccoonQueueFixture(t)
				ctx := t.Context()
				router, e := cacheroute.New(cacheroute.Config{Salt: []byte("test"), MaxPending: 1, MaxPendingTotal: 1})
				if e != nil {
					t.Fatal(e)
				}
				trace := router.Build("tenant", "raccoon/paid", map[string]any{"messages": []any{map[string]any{"role": "user", "content": strings.Repeat("abc ", 4000)}}})
				occupancy := 100 * time.Millisecond
				if mode == "too-slow" {
					occupancy = 3 * time.Second
				}
				router.Observe(warm, trace, 4000, 0, 0, false, time.Second, occupancy)
				held, e := rt.Acquire(ctx, "paid", "holding", map[string]bool{warm: true})
				if e != nil {
					t.Fatal(e)
				}
				defer held.Finish(nil, true)
				route := rr.Route{Router: router, Trace: trace, Tenant: "tenant", Wait: time.Second}
				if mode == "revoked" || mode == "no-grants" {
					route.Recheck = func() (map[string]bool, error) { return map[string]bool{cold: mode == "revoked"}, nil }
				}
				waitCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				var lease *rr.Lease
				var err error
				start := time.Now()
				done := make(chan struct{})
				go func() {
					defer close(done)
					lease, err = rt.AcquireRoute(waitCtx, "paid", "warm-session", nil, route)
				}()
				checkDone := func(want bool) {
					t.Helper()
					select {
					case <-done:
						if !want {
							t.Fatal("warm wait ended early", err)
						}
					default:
						if want {
							t.Fatal("acquire still waiting")
						}
					}
				}
				synctest.Wait()
				if mode == "too-slow" {
					checkDone(true)
					if err != nil || lease == nil || lease.Account.ID != cold {
						t.Fatal("did not bypass over-budget wait")
					}
				} else {
					checkDone(false)
					switch mode {
					case "release":
						if e := held.Finish(nil, true); e != nil {
							t.Fatal(e)
						}
					case "cancel":
						cancel()
					case "queue-full":
						other, e := rt.AcquireRoute(ctx, "paid", "other", nil, route)
						if e != nil || other.Account.ID != cold || time.Since(start) != 0 {
							t.Fatal("full queue did not fall back", e)
						}
						other.Finish(nil, true)
					}
					time.Sleep(200 * time.Millisecond)
					synctest.Wait()
					if mode == "timeout" || mode == "queue-full" {
						checkDone(false)
						time.Sleep(900 * time.Millisecond)
						synctest.Wait()
					}
					checkDone(true)
					switch mode {
					case "cancel":
						if err != context.Canceled || lease != nil {
							t.Fatal("cancel lost", err)
						}
					case "no-grants":
						if err == nil || lease != nil {
							t.Fatal("revoked access used")
						}
					case "release":
						if err != nil || lease == nil || lease.Account.ID != warm || lease.Predicted < 512 {
							t.Fatal("warm slot missed", err)
						}
					default:
						if err != nil || lease == nil || lease.Account.ID != cold {
							t.Fatal("missing cold fallback", err)
						}
					}
				}
				if lease != nil {
					lease.Finish(nil, true)
				}
				raw, e := rt.Authority.View(ctx, rr.StateKey)
				if e != nil || strings.Contains(string(raw), `"Queue":[{`) {
					t.Fatal("leaked waiter")
				}
			})
		})
	}
}
