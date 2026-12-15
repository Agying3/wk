package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/groups"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

const parityChat = `{"model":"raccoon/paid","messages":[{"role":"user","content":"hi"}]}`

func parityStream(extra string) string {
	return "data: " + `{"model":"paid","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":100,"prompt_tokens_details":{"cached_tokens":200}` + extra + "}}\n\ndata: [DONE]\n\n"
}
func TestRaccoonParitySettlement(t *testing.T) {
	for _, tt := range []struct {
		name, extra, source string
		value               float64
		estimate, stream    bool
	}{
		{"zero", `,"credit":0`, "upstream", 0, true, false},
		{"real", `,"credit":2.5`, "upstream", 2.5, true, true},
		{"estimated", "", "estimated", 1.3, true, false},
		{"unknown", "", "unknown", 0, false, false},
		{"invalid", `,"credit":-1`, "unknown", 0, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rt, id, _ := raccoonRegressionFixture(t)
			if tt.estimate {
				rt.Rates = map[string][]float64{"paid": {1, 0.5, 4}}
			}
			rt.Transport = func(context.Context, string, string) (*http.Client, error) {
				return &http.Client{Transport: raccoonStub(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == rc.BalancePath {
						return mockRaccoonResponse(200, `{"data":{"available_points":10}}`)
					}
					return mockRaccoonResponse(200, parityStream(tt.extra))
				})}, nil
			}
			ctx := t.Context()
			if err := rt.Refresh(ctx, id, "balance", false); err != nil {
				t.Fatal(err)
			}
			a, _ := rt.Get(ctx, id)
			reserve := 9.0
			if err := rt.SetScheduling(ctx, id, rr.Scheduling{ReserveCredits: &reserve}, a.PolicyRevision()); err != nil {
				t.Fatal(err)
			}
			logs := &codeArtsTestLogs{}
			h := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: rt, RaccoonEnabled: true, RequestLogStore: logs, CreditPolicy: CreditPolicy{InputPer1K: 999}})
			w := codeArtsRequest(h, "POST", "/v1/chat/completions", testAPIKey, fmt.Sprintf(`{"stream":%t,`, tt.stream)+parityChat[1:])
			if w.Code != 200 || len(logs.rows) != 1 {
				t.Fatal(w.Code, w.Body.String())
			}
			row := logs.rows[0]
			a, _ = rt.Get(ctx, id)
			if row.CreditSource != tt.source || row.CreditsConsumed != tt.value || a.Spent != tt.value || a.Success != 1 || a.InFlight() != 0 || a.LastSuccess == 0 {
				t.Fatalf("source %s points %g spent %g", row.CreditSource, row.CreditsConsumed, a.Spent)
			}
			if tt.source != "unknown" && row.CostUnit != "raccoon_point" {
				t.Fatal("wrong unit")
			}
			if (a.Reason("paid") == "reserve_credits") != (tt.source == "unknown" || tt.value >= 1) || a.Reason("free") != "" {
				t.Fatal("reserve not enforced")
			}
			if err := rt.Refresh(ctx, id, "balance", false); err != nil {
				t.Fatal(err)
			}
			a, _ = rt.Get(ctx, id)
			if a.Spent != 0 || a.UnknownCharges != 0 || a.Reason("paid") != "" {
				t.Fatal("debits not reconciled")
			}
		})
	}
}

func TestRaccoonParityRetryBoundary(t *testing.T) {
	for _, status := range []int{401, 402, 403, 429, 500, 200, 0} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			rt, _, _ := raccoonRegressionFixture(t)
			id, e := rt.Import(t.Context(), fakeRaccoon("another"), "", "")
			if e != nil {
				t.Fatal(e)
			}
			if e = rt.Control(t.Context(), id, "enable", ""); e != nil {
				t.Fatal(e)
			}
			if e = rt.Refresh(t.Context(), id, "models", false); e != nil {
				t.Fatal(e)
			}
			var ids []string
			rt.Transport = func(_ context.Context, id, _ string) (*http.Client, error) {
				return &http.Client{Transport: raccoonStub(func(r *http.Request) (*http.Response, error) {
					ids = append(ids, id)
					if len(ids) > 1 {
						return mockRaccoonResponse(200, parityStream(`,"credit":1`))
					}
					if status == 0 {
						return nil, errors.New("ambiguous transport failure")
					}
					if status == 200 {
						return mockRaccoonResponse(200, "data: {\"error\":{\"code\":\"invalid_token\"}}\n\n")
					}
					return mockRaccoonResponse(status, "{}")
				})}, nil
			}
			logs := &codeArtsTestLogs{}
			h := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: rt, RaccoonEnabled: true, RequestLogStore: logs})
			w := codeArtsRequest(h, "POST", "/v1/chat/completions", testAPIKey, parityChat)
			if status == 401 || status == 402 {
				if w.Code != 200 || len(ids) != 2 || ids[0] == ids[1] {
					t.Fatal("rejection did not recover", w.Code, len(ids))
				}
			} else if w.Code == 200 || len(ids) != 1 {
				t.Fatal("unexpected replay", w.Code, len(ids))
			}
			if len(logs.rows) != 1 || logs.rows[0].UpstreamAttempts != len(ids) {
				t.Fatal("incorrect attempts")
			}
			all, _ := rt.List(t.Context())
			for _, a := range all {
				if a.InFlight() != 0 {
					t.Fatal("leaked lease")
				}
			}
		})
	}
}

func TestRaccoonParitySharedQueue(t *testing.T) {
	rt, _, _ := raccoonRegressionFixture(t)
	other := *rt
	ctx := t.Context()
	h := newTestHandler(t, Config{Raccoon: rt, RaccoonEnabled: true})
	first, err := rt.Acquire(ctx, "paid", "a", nil)
	if err != nil {
		t.Fatal(err)
	}
	if h.raccoonAvailability(ctx)["servable"] != false {
		t.Fatal("busy is not ready")
	}
	router, err := cacheroute.New(cacheroute.Config{Salt: []byte("test"), MaxPending: 1, MaxPendingTotal: 1})
	if err != nil {
		t.Fatal(err)
	}
	route := rr.Route{Router: router, Wait: 2 * time.Second}
	waitForQueue := func() {
		t.Helper()
		for end := time.Now().Add(time.Second); time.Now().Before(end); {
			b, _ := rt.Authority.View(ctx, rr.StateKey)
			if strings.Contains(string(b), `"Queue":[{`) {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("missing waiter")
	}
	ch := make(chan error, 1)
	take := func(c context.Context) {
		l, e := other.AcquireRoute(c, "paid", "b", nil, route)
		if e == nil {
			e = l.Settle(nil, false, 1, true)
		}
		ch <- e
	}
	c, cancel := context.WithCancel(ctx)
	go take(c)
	waitForQueue()
	if _, err = rt.AcquireRoute(ctx, "paid", "c", nil, route); err == nil || rr.Failure(err).Code != "queue_full" {
		t.Fatal("capacity exceeded")
	}
	cancel()
	if err = <-ch; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	go take(ctx)
	waitForQueue()
	if err = first.Settle(nil, false, 2, true); err != nil {
		t.Fatal(err)
	}
	if err = <-ch; err != nil {
		t.Fatal(err)
	}
	_ = first.Settle(nil, false, 2, true)
	a, _ := rt.Get(ctx, first.Account.ID)
	if a.Spent != 3 || a.Success != 2 || a.InFlight() != 0 {
		t.Fatal("settlement not atomic")
	}
}

func TestRaccoonParityResumeAndMetadata(t *testing.T) {
	rt := testRaccoon()
	gs, _ := groups.New(t.TempDir())
	c := fakeRaccoon("321")
	id, err := rt.ImportPending(t.Context(), c, "saved", "", rr.Scheduling{Weight: 3, DisabledModels: []string{"x"}}, json.RawMessage(`"321"`), []string{"default"})
	if err != nil {
		t.Fatal(err)
	}
	if rt.Control(t.Context(), id, "enable", "") == nil {
		t.Fatal("pending account enabled")
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: rt, Groups: gs, RaccoonEnabled: true})
	raw, _ := json.Marshal(map[string]any{"accounts": []rc.Credential{c}})
	w := codeArtsRequest(h, "POST", "/admin/providers/raccoon/accounts/import", testAPIKey, string(raw))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "resume_groups") {
		t.Fatal(w.Code, w.Body.String())
	}
	a, _ := rt.Get(t.Context(), id)
	if len(a.PendingGroups) != 0 || a.Version != 1 || a.Scheduling.Weight != 3 || a.Enabled {
		t.Fatal("unsafe resumption")
	}
	w = codeArtsRequest(h, "POST", "/admin/accounts/export/v2", testAPIKey, fmt.Sprintf(`{"accounts":[{"provider":"raccoon","account_id":%q}]}`, id))
	if w.Code != 200 || strings.Contains(w.Body.String(), c.AccessToken) {
		t.Fatal("unsafe export")
	}
	target := testRaccoon()
	gs2, _ := groups.New(t.TempDir())
	h2 := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: target, Groups: gs2, RaccoonEnabled: true})
	w = codeArtsRequest(h2, "POST", "/admin/accounts/import/v2", testAPIKey, `{"document":`+w.Body.String()+"}")
	b, err := target.Get(t.Context(), id)
	if w.Code != 200 || err != nil || b.Enabled || b.Version != 0 || b.Ref != "" || b.ExportUID != "321" || b.Scheduling.Weight != 3 || len(b.Scheduling.DisabledModels) != 1 || len(b.PendingGroups) != 0 {
		t.Fatal("metadata round trip", w.Code, w.Body.String())
	}
}

func TestRaccoonParityRefreshRaceAndBreaker(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	ctx := t.Context()
	started, release := make(chan struct{}), make(chan struct{})
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		return &http.Client{Transport: raccoonStub(func(*http.Request) (*http.Response, error) {
			close(started)
			<-release
			return mockRaccoonResponse(200, `{"data":{"available_points":50}}`)
		})}, nil
	}
	done := make(chan error, 1)
	go func() { done <- rt.Refresh(ctx, id, "balance", false) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("missing refresh")
	}
	lease, e := rt.Acquire(ctx, "paid", "", nil)
	if e != nil {
		close(release)
		t.Fatal(e)
	}
	e = lease.Settle(nil, false, 3, true)
	close(release)
	if e != nil {
		t.Fatal(e)
	}
	if e = <-done; e == nil || rr.Failure(e).Code != "account_busy" {
		t.Fatal("raced read accepted", e)
	}
	a, _ := rt.Get(ctx, id)
	if a.Spent != 3 || a.Balance != nil || a.InFlight() != 0 {
		t.Fatal("stale refresh cleared charge")
	}
	rt.BreakerThreshold = 2
	rt.BreakerCooldown = 10 * time.Second
	rt.BreakerMax = 20 * time.Second
	for i := 0; i < 2; i++ {
		l, e := rt.Acquire(ctx, "paid", "", nil)
		if e != nil {
			t.Fatal(e)
		}
		if e = l.Finish(rc.Fail(502, "raccoon_upstream_error"), false); e != nil {
			t.Fatal(e)
		}
	}
	a, _ = rt.Get(ctx, id)
	if a.Backoff != 1 || a.Consecutive != 0 || a.LastFailure == 0 || a.Cooling-time.Now().Unix() < 8 || a.Reason("paid") != "cooldown" {
		t.Fatal("breaker ignored config")
	}
	if e = rt.Control(ctx, id, "clear-cooldown", ""); e != nil {
		t.Fatal(e)
	}
	a, _ = rt.Get(ctx, id)
	if a.Backoff != 0 || a.Cooling != 0 || a.Spent != 3 {
		t.Fatal("reset changed accounting")
	}
}

func TestRaccoonParityPrefixAndGrantIsolation(t *testing.T) {
	rt, warm, _ := raccoonRegressionFixture(t)
	ctx := t.Context()
	other, e := rt.Import(ctx, fakeRaccoon("cold"), "", "")
	if e != nil {
		t.Fatal(e)
	}
	if e = rt.Control(ctx, other, "enable", ""); e != nil {
		t.Fatal(e)
	}
	if e = rt.Refresh(ctx, other, "models", false); e != nil {
		t.Fatal(e)
	}
	router, e := cacheroute.New(cacheroute.Config{Salt: []byte("test")})
	if e != nil {
		t.Fatal(e)
	}
	prompt := map[string]any{"messages": []any{map[string]any{"role": "user", "content": strings.Repeat("abc ", 4000)}}}
	trace := router.Build("tenant", "raccoon/paid", prompt)
	router.Observe(warm, trace, 4000, 0, 0, false, time.Second, time.Second)
	route := rr.Route{Router: router, Trace: router.Build("tenant", "raccoon/paid", prompt), Wait: 30 * time.Millisecond}
	l, e := rt.AcquireRoute(ctx, "paid", "", nil, route)
	if e != nil || l.Account.ID != warm || l.Predicted <= 0 {
		t.Fatal("prefix ignored", e)
	}
	_, e = rt.AcquireRoute(ctx, "paid", "", map[string]bool{warm: true}, route)
	if e == nil || rr.Failure(e).Code != "queue_timeout" {
		t.Fatal("queue budget not enforced", e)
	}
	_ = l.Finish(nil, true)
	l, e = rt.AcquireRoute(ctx, "paid", "", map[string]bool{other: true}, route)
	if e != nil || l.Account.ID != other || l.Predicted != 0 {
		t.Fatal("cache escaped group", e)
	}
	_ = l.Finish(nil, true)
}
