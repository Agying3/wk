package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"workbuddy2api/internal/collectionservice"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

func restrictRaccoon(t *testing.T, rt *rr.Runtime, id, retry string) {
	t.Helper()
	l, err := rt.Acquire(t.Context(), "paid", "", map[string]bool{id: true})
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Finish(rc.Classify(429, []byte(`{"error":{"code":200109}}`), retry), false); err != nil {
		t.Fatal(err)
	}
}

func recoveryStream(model string) string {
	return fmt.Sprintf("data: "+`{"model":%q,"choices":[{"delta":{"content":"OK"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n", model)
}

func TestRaccoonRecoverySchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, id, _ := raccoonRegressionFixture(t)
		ctx := t.Context()
		restrictRaccoon(t, rt, id, "")
		get := func() *rr.Account {
			a, e := rt.Get(ctx, id)
			if e != nil {
				t.Fatal(e)
			}
			return a
		}
		a := get()
		if a.Enabled || a.Reason("") != "disabled" || a.RestrictionCode != "200109" || a.NextRecoveryAt != time.Now().Add(30*time.Minute).Unix() || raccoonRow(a)["disabled_reason"] != "account_restricted" {
			t.Fatal("missing disable metadata")
		}
		calls := 0
		rt.Transport = func(context.Context, string, string) (*http.Client, error) {
			return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
				calls++
				var doc map[string]any
				if req.URL.Path != rc.ChatPath || json.NewDecoder(req.Body).Decode(&doc) != nil || doc["model"] != "free" || doc["max_tokens"] != float64(8) || get().Enabled {
					t.Fatal("wrong check or account prematurely enabled")
				}
				if calls == 1 {
					return mockRaccoonResponse(429, `{"code":"200108"}`)
				}
				return mockRaccoonResponse(200, recoveryStream("free"))
			})}, nil
		}
		tick := func() {
			if err := rt.CheckRecovery(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(29 * time.Minute)
		tick()
		if calls != 0 {
			t.Fatal("early probe")
		}
		time.Sleep(time.Minute)
		tick()
		tick()
		a = get()
		if a.Enabled || calls != 1 || a.RestrictionCode != "200108" || a.RecoveryError != "account_restricted" || a.NextRecoveryAt != 0 {
			t.Fatal("restriction did not persist")
		}
		// The next 30m check would coincide with expiry. A shorter interval still fits.
		rt.RecoveryInterval = 5 * time.Minute
		time.Sleep(5 * time.Minute)
		tick()
		a = get()
		if !a.Enabled || calls != 2 || a.NextRecoveryAt != 0 || a.DisabledReason != "" || a.RecoveryError != "" || a.InFlight() != 0 || a.UnknownCharges != 0 || a.Success != 0 {
			t.Fatal("wrong recovery state")
		}
	})
}

func TestRaccoonRecoveryControls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, id, _ := raccoonRegressionFixture(t)
		ctx := t.Context()
		rt.RecoveryInterval = time.Minute
		restrictRaccoon(t, rt, id, "600")
		a, _ := rt.Get(ctx, id)
		if a.NextRecoveryAt != time.Now().Add(10*time.Minute).Unix() {
			t.Fatal("Retry-After ignored")
		}
		time.Sleep(time.Minute)
		if e := rt.CheckRecovery(ctx, id); e != nil {
			t.Fatal(e)
		}
		a, _ = rt.Get(ctx, id)
		if a.RecoveryCheckedAt != 0 {
			t.Fatal("early check")
		}
		time.Sleep(10 * time.Minute)
		rt.RecoveryInterval = -1
		if e := rt.CheckRecovery(ctx, id); e != nil {
			t.Fatal(e)
		}
		a, _ = rt.Get(ctx, id)
		if a.NextRecoveryAt != 0 || a.RecoveryCheckedAt != 0 {
			t.Fatal("off ignored")
		}
		rt.RecoveryInterval = time.Minute
		if e := rt.Control(ctx, id, "enable", ""); e != nil {
			t.Fatal(e)
		}
		a, _ = rt.Get(ctx, id)
		if !a.Enabled || a.Reason("paid") != "" || a.DisabledReason != "" {
			t.Fatal("manual enable failed")
		}
		restrictRaccoon(t, rt, id, "")
		if e := rt.Control(ctx, id, "disable", ""); e != nil {
			t.Fatal(e)
		}
		time.Sleep(time.Minute)
		if e := rt.CheckRecovery(ctx, id); e != nil {
			t.Fatal(e)
		}
		a, _ = rt.Get(ctx, id)
		if a.Enabled || a.NextRecoveryAt != 0 || a.RecoveryCheckedAt != 0 || a.DisabledReason != "manual" {
			t.Fatal("manual stop lost")
		}
	})
}

func TestRaccoonRecoverySharedLeaseAndManualStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, id, _ := raccoonRegressionFixture(t)
		ctx := t.Context()
		restrictRaccoon(t, rt, id, "")
		time.Sleep(30 * time.Minute)
		start, release := make(chan struct{}), make(chan struct{})
		rt.Transport = func(context.Context, string, string) (*http.Client, error) {
			return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
				close(start)
				<-release
				return mockRaccoonResponse(200, recoveryStream("free"))
			})}, nil
		}
		other := *rt
		done := make(chan error, 1)
		go func() { done <- rt.CheckRecovery(ctx, id) }()
		<-start
		if err := other.CheckRecovery(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := other.Acquire(ctx, "free", "", nil); err == nil {
			t.Fatal("user request admitted during check")
		}
		if err := other.Control(ctx, id, "disable", ""); err != nil {
			t.Fatal(err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		a, _ := rt.Get(ctx, id)
		if a.Enabled || a.DisabledReason != "manual" || a.NextRecoveryAt != 0 || a.InFlight() != 0 {
			t.Fatal("late probe overrode admin")
		}
	})
}

func TestRaccoonRecoveryLegacyAndPaid(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	ctx := t.Context()
	if err := rt.Authority.Update(ctx, rr.StateKey, func(raw json.RawMessage) (json.RawMessage, error) {
		var state map[string]any
		if err := json.Unmarshal(raw, &state); err != nil {
			return nil, err
		}
		a := state["Accounts"].(map[string]any)[id].(map[string]any)
		a["Restricted"] = true
		a["LastFailure"] = time.Now().Add(-time.Hour).Unix()
		return json.Marshal(state)
	}); err != nil {
		t.Fatal(err)
	}
	a, _ := rt.Get(ctx, id)
	if a.Enabled || a.NextRecoveryAt <= 0 || a.NextRecoveryAt > time.Now().Unix() {
		t.Fatal("legacy migration")
	}
	if err := rt.SetScheduling(ctx, id, rr.Scheduling{DisabledModels: []string{"free"}}, a.PolicyRevision()); err != nil {
		t.Fatal(err)
	}
	calls := 0
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
			calls++
			switch req.URL.Path {
			case rc.ChatPath:
				return mockRaccoonResponse(200, recoveryStream("paid"))
			case rc.BalancePath:
				return mockRaccoonResponse(200, `{"data":{"available_points":62}}`)
			}
			t.Fatal("unexpected request")
			return nil, nil
		})}, nil
	}
	if err := collectionservice.ScheduleRaccoon(ctx, rt, nil, a, time.Now()); err != nil {
		t.Fatal(err)
	}
	a, _ = rt.Get(ctx, id)
	if calls != 2 || !a.Enabled || a.Balance == nil || *a.Balance != 62 || a.UnknownCharges != 0 || a.ChargeRevision == 0 {
		t.Fatal("paid recovery not reconciled")
	}
}

func TestRaccoonRecoveryMustValidateWholeReply(t *testing.T) {
	for _, tc := range []struct {
		name, body, code string
	}{
		{"wrong_model", recoveryStream("paid"), "model_echo_mismatch"},
		{"no_text", "data: " + `{"model":"free","choices":[]}` + "\n\ndata: [DONE]\n\n", "empty_upstream_response"},
		{"truncated", "data: " + `{"model":"free","choices":[{"delta":{"content":"OK"}}]}` + "\n\n", "incomplete_upstream_stream"},
		{"late_error", "data: " + `{"model":"free","choices":[{"delta":{"content":"OK"}}]}` + "\n\ndata: " + `{"error":{"code":200108}}` + "\n\n", "account_restricted"},
		{"auth", "data: " + `{"error":{"code":"invalid_token"}}` + "\n\n", "authorization_required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rt, id, _ := raccoonRegressionFixture(t)
				rt.RecoveryInterval = 2 * time.Minute
				restrictRaccoon(t, rt, id, "")
				time.Sleep(2 * time.Minute)
				rt.Transport = func(context.Context, string, string) (*http.Client, error) {
					return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
						return mockRaccoonResponse(200, tc.body)
					})}, nil
				}
				if err := rt.CheckRecovery(t.Context(), id); err != nil {
					t.Fatal(err)
				}
				a, _ := rt.Get(t.Context(), id)
				if a.Enabled || a.InFlight() != 0 || a.RecoveryError != tc.code || (a.NextRecoveryAt == 0) != (tc.name == "auth") {
					t.Fatalf("unexpected result: %s next=%d", a.RecoveryError, a.NextRecoveryAt)
				}
			})
		})
	}
}

func TestRaccoonRecoveryHonorsReserve(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, id, _ := raccoonRegressionFixture(t)
		ctx := t.Context()
		restrictRaccoon(t, rt, id, "")
		a, _ := rt.Get(ctx, id)
		reserve := float64(1)
		if err := rt.SetScheduling(ctx, id, rr.Scheduling{DisabledModels: []string{"free"}, ReserveCredits: &reserve}, a.PolicyRevision()); err != nil {
			t.Fatal(err)
		}
		rt.Transport = func(context.Context, string, string) (*http.Client, error) {
			t.Fatal("should not call provider")
			return nil, nil
		}
		rt.RecoveryInterval = time.Minute
		time.Sleep(time.Minute)
		if err := rt.CheckRecovery(ctx, id); err != nil {
			t.Fatal(err)
		}
		a, _ = rt.Get(ctx, id)
		if a.Enabled || a.RecoveryError != "no_eligible_model" || a.NextRecoveryAt != time.Now().Add(time.Minute).Unix() {
			t.Fatal("reserve ignored")
		}
	})
}

func TestRaccoonRecoveryDuringInitialDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := testRaccoon()
		ctx := t.Context()
		id, e := rt.Import(ctx, fakeRaccoon("initial"), "", "")
		if e != nil {
			t.Fatal(e)
		}
		if e = rt.Control(ctx, id, "enable", ""); e != nil {
			t.Fatal(e)
		}
		calls := 0
		rt.Transport = func(context.Context, string, string) (*http.Client, error) {
			return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
				calls++
				switch calls {
				case 1:
					return mockRaccoonResponse(429, `{"code":"200108"}`)
				case 2:
					if req.URL.Path != rc.CatalogPath {
						t.Fatal("no catalog")
					}
					return mockRaccoonResponse(200, testRaccoonCatalog)
				case 3:
					a, _ := rt.Get(ctx, id)
					if a.Enabled || req.URL.Path != rc.ChatPath {
						t.Fatal("catalog alone must not enable")
					}
					return mockRaccoonResponse(200, recoveryStream("free"))
				}
				t.Fatal("unexpected call")
				return nil, nil
			})}, nil
		}
		if e = rt.Refresh(ctx, id, "models", false); e == nil {
			t.Fatal("expected restriction")
		}
		time.Sleep(30 * time.Minute)
		if e = rt.CheckRecovery(ctx, id); e != nil {
			t.Fatal(e)
		}
		a, _ := rt.Get(ctx, id)
		if !a.Enabled || a.Reason("free") != "" || calls != 3 || a.RefreshErrors["models"] != "" {
			t.Fatal("failed to recover catalog")
		}
	})
}

func TestRaccoonRecoveryManualStopSurvivesLateRejection(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	ctx := t.Context()
	l, e := rt.Acquire(ctx, "free", "", nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = rt.Control(ctx, id, "disable", ""); e != nil {
		t.Fatal(e)
	}
	if e = l.Finish(rc.Classify(429, []byte(`{"code":200108}`), ""), false); e != nil {
		t.Fatal(e)
	}
	a, _ := rt.Get(ctx, id)
	if a.Enabled || a.NextRecoveryAt != 0 || a.DisabledReason != "manual" {
		t.Fatal("manual stop overwritten")
	}
}

func TestRaccoonRecoveryLegacyManualStop(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	ctx := t.Context()
	if e := rt.Authority.Update(ctx, rr.StateKey, func(raw json.RawMessage) (json.RawMessage, error) {
		var s map[string]any
		if e := json.Unmarshal(raw, &s); e != nil {
			return nil, e
		}
		a := s["Accounts"].(map[string]any)[id].(map[string]any)
		a["Restricted"], a["Enabled"] = true, false
		return json.Marshal(s)
	}); e != nil {
		t.Fatal(e)
	}
	a, _ := rt.Get(ctx, id)
	if a.Enabled || a.NextRecoveryAt != 0 || a.DisabledReason != "manual" {
		t.Fatal("manual stop migrated incorrectly")
	}
}
