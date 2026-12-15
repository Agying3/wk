package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"workbuddy2api/internal/cacheroute"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

func TestRaccoonSnapshotIsolation(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	ctx := t.Context()
	bad := false
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
			if req.Method != "GET" {
				t.Fatal("unexpected write")
			}
			if bad {
				return mockRaccoonResponse(200, `{"data":{}}`)
			}
			switch req.URL.Path {
			case rc.CatalogPath:
				return mockRaccoonResponse(200, testRaccoonCatalog)
			case rc.BillsPath:
				if req.URL.Query().Get("paging.limit") != "60" || req.URL.Query().Get("type") != "all" {
					t.Fatal("paging")
				}
				return mockRaccoonResponse(200, `{"data":{"items":[{"biz_type":"daily_grant","points":0,"grant_at":"2026-12-12T03:00:00+08:00","details":"private-marker"}]}}`)
			case rc.SettingsPath:
				return mockRaccoonResponse(200, `{"data":{"daily_point_claim":{"status":"claimable","points":0,"secret":"private-marker"}}}`)
			case rc.UserInfoPath:
				return mockRaccoonResponse(200, `{"data":{"trusted_device":false,"name":"private-marker"}}`)
			}
			t.Fatal("unexpected upstream")
			return nil, nil
		})}, nil
	}
	for _, name := range []string{"usage", "tasks", "session"} {
		if e := rt.Refresh(ctx, id, name, false); e != nil {
			t.Fatal(name, e)
		}
	}
	bad = true
	for _, name := range []string{"usage", "tasks", "session"} {
		if e := rt.Refresh(ctx, id, name, false); e == nil {
			t.Fatal("accepted missing snapshot", name)
		}
	}
	a, _ := rt.Get(ctx, id)
	if len(a.Bills) != 1 || a.Bills[0].Points != 0 || a.Claim == nil || a.Claim.Points == nil || *a.Claim.Points != 0 || a.Trusted == nil || *a.Trusted || len(a.RefreshErrors) != 3 {
		t.Fatal("lost prior snapshot")
	}
	raw, _ := rt.Authority.View(ctx, rr.StateKey)
	if strings.Contains(string(raw), "private-marker") || raccoonRow(a)["bills"] != nil {
		t.Fatal("exposed private data")
	}
	bad = false
	if _, e := rt.Import(ctx, fakeRaccoon("review"), "", id); e != nil {
		t.Fatal(e)
	}
	a, _ = rt.Get(ctx, id)
	if len(a.Bills) > 0 || a.Claim != nil || a.Trusted != nil || a.ClaimAt+a.SessionAt+a.BillsAt != 0 || len(a.RefreshErrors) > 0 {
		t.Fatal("stale authorization data")
	}
}
func TestRaccoonHotLeaseAcrossRuntimes(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	rt.MaxInFlight = 2
	ctx := t.Context()
	router, _ := cacheroute.New(cacheroute.Config{Salt: []byte("test")})
	route := rr.Route{Router: router, Trace: cacheroute.Trace{Root: "prefix"}, Tenant: "t"}
	take := func(runtime *rr.Runtime, key string, allow map[string]bool) *rr.Lease {
		t.Helper()
		l, e := runtime.AcquireRoute(ctx, "paid", key, allow, route)
		if e != nil {
			t.Fatal(e)
		}
		return l
	}
	first := take(rt, "hot", nil)
	if e := first.Finish(nil, true); e != nil {
		t.Fatal(e)
	}
	raw, _ := rt.Authority.View(ctx, rr.StateKey)
	if strings.Contains(string(raw), `"Hot":{`) {
		t.Fatal("aborted activated hot lease")
	}
	first = take(rt, "hot", nil)
	if e := first.Finish(nil, false); e != nil {
		t.Fatal(e)
	}
	held := take(rt, "hold", nil)
	defer held.Finish(nil, true)
	cold := take(rt, "cold", nil)
	if cold.Account.ID != id {
		t.Fatal("no fallback")
	}
	cold.Finish(nil, true)
	second, e := rt.Import(ctx, fakeRaccoon("second"), "", "")
	if e != nil {
		t.Fatal(e)
	}
	if rt.Control(ctx, second, "enable", "") != nil || rt.Refresh(ctx, second, "models", false) != nil {
		t.Fatal("setup")
	}
	other := *rt
	cold = take(&other, "cold", nil)
	defer cold.Finish(nil, true)
	if cold.Account.ID != second {
		t.Fatal("cold used protected slot")
	}
	hot := take(&other, "hot", nil)
	defer hot.Finish(nil, true)
	if hot.Account.ID != id {
		t.Fatal("hot lost affinity")
	}
}

func TestRaccoonTransferRoundTrip(t *testing.T) {
	ctx := t.Context()
	rt := testRaccoon()
	c := fakeRaccoon("321")
	c.RefreshToken = "mock-transfer-refresh"
	id, e := rt.ImportWithMetadata(ctx, c, "private-label", "", rr.Scheduling{Weight: 3}, json.RawMessage(`"321"`))
	if e != nil {
		t.Fatal(e)
	}
	src, _ := groups.New(t.TempDir())
	dst, _ := groups.New(t.TempDir())
	key := provider.GroupKey(provider.Raccoon, id)
	if src.Create("extra") != nil || dst.Create("extra") != nil || src.ChangeAccountGroups(key, provider.Raccoon, groups.RegionCN, []string{"default", "extra"}, "replace") != nil {
		t.Fatal("groups")
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Groups: src, Raccoon: rt, RaccoonEnabled: true})
	const root = "/admin/providers/raccoon/accounts/transfer/"
	const pw = "synthetic-test-password"
	req := raccoonTransferRequest{Password: pw, IDs: []string{id}}
	call := func(handler http.Handler, action, confirm string, want int) []byte {
		t.Helper()
		raw, _ := json.Marshal(req)
		r := httptest.NewRequest("POST", root+action, strings.NewReader(string(raw)))
		r.Header.Set("Authorization", "Bearer "+testAPIKey)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Raccoon-Preview", confirm)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), pw) || strings.Contains(w.Body.String(), c.AccessToken) || strings.Contains(w.Body.String(), "private-label") || strings.Contains(w.Body.String(), c.RefreshToken) {
			t.Fatal(action, w.Code, "unexpected response or disclosure")
		}
		return w.Body.Bytes()
	}
	if w := codeArtsRequest(h, "POST", root+"export", "invalid", "{}"); w.Code != 401 && w.Code != 403 {
		t.Fatal("missing admin enforcement", w.Code)
	}
	raw := call(h, "export", "", 200)
	req.IDs = nil
	if json.Unmarshal(raw, &req.Bundle) != nil || req.Bundle.Format != raccoonTransferFormat {
		t.Fatal("bundle")
	}
	other := testRaccoon()
	target := newTestHandler(t, Config{APIKey: testAPIKey, Groups: dst, Raccoon: other, RaccoonEnabled: true})
	req.Password += "wrong"
	call(target, "preview", "", 400)
	req.Password = pw
	req.Bundle.Ciphertext[0] ^= 1
	call(target, "preview", "", 400)
	req.Bundle.Ciphertext[0] ^= 1
	var out struct {
		PreviewID string `json:"preview_id"`
		Success   int
	}
	if json.Unmarshal(call(target, "preview", "", 200), &out) != nil || out.PreviewID == "" || out.Success != 1 {
		t.Fatal("preview")
	}
	req.Groups = []string{"default"}
	call(target, "import", out.PreviewID, 409)
	req.Groups = nil
	if a, _ := other.List(ctx); len(a) != 0 {
		t.Fatal("preflight wrote")
	}
	call(target, "import", out.PreviewID, 200)
	a, e := other.Get(ctx, id)
	if e != nil || !a.Renewable || a.Enabled || a.Label != "private-label" || a.Scheduling.Weight != 3 || a.ExportUID != "321" || len(dst.RegisteredGroups(key)) != 2 {
		t.Fatal("transfer lost metadata")
	}
	saved, err := other.Secrets.Load(ctx, a.Ref)
	var restored rc.Credential
	if err != nil || json.Unmarshal(saved.Payload, &restored) != nil || restored.RefreshToken != c.RefreshToken {
		t.Fatal("transfer lost refresh token")
	}
	call(target, "import", out.PreviewID, 409)
	if json.Unmarshal(call(target, "preview", "", 200), &out) != nil || out.Success != 0 {
		t.Fatal("duplicate not skipped")
	}
}
