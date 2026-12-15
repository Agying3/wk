package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
	"workbuddy2api/internal/providers/codearts"
)

// Add discovery only to this fixture: existing CodeArts protocol tests retain
// their original fake. Every upstream action remains process-local and counted.
type codeArtsModelsProtocol struct {
	*codeArtsTestProtocol
	catalogMu sync.Mutex
	catalog   codearts.ModelCatalog
	err       error
	discovery atomic.Int64
}

func (p *codeArtsModelsProtocol) DiscoverModels(ctx context.Context, _ codearts.Credential) (codearts.ModelCatalog, error) {
	p.discovery.Add(1)
	p.catalogMu.Lock()
	defer p.catalogMu.Unlock()
	if err := ctx.Err(); err != nil {
		return codearts.ModelCatalog{}, err
	}
	return p.catalog, p.err
}

func (p *codeArtsModelsProtocol) setCatalog(catalog codearts.ModelCatalog, err error) {
	p.catalogMu.Lock()
	defer p.catalogMu.Unlock()
	p.catalog, p.err = catalog, err
}

type codeArtsModelsSecrets struct {
	*codeArtsTestSecrets
	loads atomic.Int64
}

func (s *codeArtsModelsSecrets) Load(ctx context.Context, ref string) (credentialstore.Record, error) {
	s.loads.Add(1)
	return s.codeArtsTestSecrets.Load(ctx, ref)
}

func codeArtsModelsCatalog(ids ...string) codearts.ModelCatalog {
	models := make([]codearts.ModelInfo, 0, len(ids))
	for _, id := range ids {
		models = append(models, codearts.ModelInfo{ID: id, Name: id, ContextWindow: 32000, MaxTokens: 8192})
	}
	return codearts.ModelCatalog{Sources: []codearts.ModelSourceResult{
		{Source: "agent-center", Success: true, Models: models},
		{Source: "builtin", Success: true, Models: []codearts.ModelInfo{}},
		{Source: "benefit", Success: true, Models: []codearts.ModelInfo{}},
	}}
}

func codeArtsModelsHarness(t *testing.T) (authedHandler, *codeartsruntime.Runtime, *codeArtsModelsProtocol, *codeArtsModelsSecrets, *groups.Store) {
	t.Helper()
	p := &codeArtsModelsProtocol{codeArtsTestProtocol: &codeArtsTestProtocol{}, catalog: codeArtsModelsCatalog("Auto-Old")}
	secrets := &codeArtsModelsSecrets{codeArtsTestSecrets: &codeArtsTestSecrets{records: map[string]credentialstore.Record{}}}
	rt, err := codeartsruntime.New(codeartsruntime.Options{
		Authority: &codeArtsTestAuthority{}, Secrets: secrets,
		ProtocolFactory: func(context.Context, string, string) (codeartsruntime.Protocol, error) { return p, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := rt.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	gs, err := groups.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := gs.CreateWithRegion("huawei-models", groups.RegionCN); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, CodeArts: rt, CodeArtsEnabled: true, Groups: gs, CollectionRequired: true})
	return h, rt, p, secrets, gs
}

func codeArtsModelsLogin(t *testing.T, h http.Handler) codeartsruntime.Account {
	t.Helper()
	w := codeArtsRequest(h, http.MethodPost, "/admin/account/url", testAPIKey, `{"provider":"codearts","redirect_uri":"http://127.0.0.1:18686/oauth/callback"}`)
	var login codeartsruntime.Login
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &login) != nil || login.SessionID == "" {
		t.Fatalf("begin login status=%d body=%s", w.Code, w.Body.String())
	}
	body, err := json.Marshal(map[string]any{"provider": provider.CodeArts, "session_id": login.SessionID, "callback_url": "synthetic callback", "models": []string{"Manual-Model"}})
	if err != nil {
		t.Fatal(err)
	}
	w = codeArtsRequest(h, http.MethodPost, "/admin/account/poll", testAPIKey, string(body))
	var result codeartsruntime.LoginResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Status != "done" || result.Account == nil {
		t.Fatalf("complete login status=%d body=%s", w.Code, w.Body.String())
	}
	return *result.Account
}

func codeArtsModelsStatus(t *testing.T, h http.Handler) codeartsruntime.Account {
	t.Helper()
	w := codeArtsRequest(h, http.MethodGet, "/admin/providers/codearts", testAPIKey, "")
	var result struct {
		Accounts []codeartsruntime.Account `json:"accounts"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Accounts) != 1 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	return result.Accounts[0]
}

func TestCodeArtsModelsLoginDiscoversDisabledAccountAndReadsStayCached(t *testing.T) {
	h, rt, p, secrets, _ := codeArtsModelsHarness(t)
	a := codeArtsModelsLogin(t, h)
	if a.Enabled || p.discovery.Load() != 1 || a.ModelDiscovery.Status != "ready" || a.ModelDiscovery.LastSuccess.IsZero() {
		t.Fatalf("automatic discovery status=%s enabled=%v calls=%d", a.ModelDiscovery.Status, a.Enabled, p.discovery.Load())
	}
	if !reflect.DeepEqual(a.ManualModels, []string{"Manual-Model"}) || !reflect.DeepEqual(a.Models, []string{"Auto-Old", "Manual-Model"}) {
		t.Fatalf("automatic model union=%v manual=%v", a.Models, a.ManualModels)
	}
	if len(a.DiscoveredModels) != 1 || a.DiscoveredModels[0].ID != "Auto-Old" || a.DiscoveredModels[0].ContextWindow != 32000 {
		t.Fatalf("automatic metadata=%+v", a.DiscoveredModels)
	}
	for _, enabled := range []bool{false, true} {
		// Only this explicit test action enables the account, so the public
		// cache is exercised both with no admissible account and with models.
		if err := rt.SetEnabled(context.Background(), a.ID, enabled); err != nil {
			t.Fatal(err)
		}
		beforeLoads := secrets.loads.Load()
		for i := 0; i < 2; i++ {
			cached := codeArtsModelsStatus(t, h)
			if cached.Enabled != enabled || !reflect.DeepEqual(cached.Models, a.Models) {
				t.Fatal("status read changed the cached catalog")
			}
			w := codeArtsRequest(h, http.MethodGet, "/v1/models", testAPIKey, "")
			if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "codearts/Auto-Old") != enabled {
				t.Fatalf("public cached models status=%d body=%s", w.Code, w.Body.String())
			}
		}
		if p.discovery.Load() != 1 || secrets.loads.Load() != beforeLoads {
			t.Fatalf("GET performed upstream work: discoveries=%d secret loads before=%d after=%d", p.discovery.Load(), beforeLoads, secrets.loads.Load())
		}
	}
}

func TestCodeArtsModelsManualRefreshAndClearKeepDiscoverySeparate(t *testing.T) {
	h, _, p, _, _ := codeArtsModelsHarness(t)
	a := codeArtsModelsLogin(t, h)
	path := "/admin/providers/codearts/accounts/" + a.ID
	for i, body := range []string{"", "{}"} {
		p.setCatalog(codeArtsModelsCatalog("Auto-New"), nil)
		w := codeArtsRequest(h, http.MethodPost, path+"/models/refresh", testAPIKey, body)
		var result struct {
			OK      bool                    `json:"ok"`
			Account codeartsruntime.Account `json:"account"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || !result.OK {
			t.Fatalf("manual refresh status=%d body=%s", w.Code, w.Body.String())
		}
		if result.Account.Enabled || !reflect.DeepEqual(result.Account.Models, []string{"Auto-New", "Manual-Model"}) || !reflect.DeepEqual(result.Account.ManualModels, []string{"Manual-Model"}) {
			t.Fatalf("manual refresh altered authorization/manual models: %+v", result.Account)
		}
		if p.discovery.Load() != int64(i+2) {
			t.Fatalf("manual refresh discovery count=%d", p.discovery.Load())
		}
	}
	w := codeArtsRequest(h, http.MethodPut, path, testAPIKey, `{"models":[]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("clear manual models status=%d body=%s", w.Code, w.Body.String())
	}
	a = codeArtsModelsStatus(t, h)
	if a.Enabled || len(a.ManualModels) != 0 || !reflect.DeepEqual(a.Models, []string{"Auto-New"}) || len(a.DiscoveredModels) != 1 || a.DiscoveredModels[0].ID != "Auto-New" {
		t.Fatalf("clear manual removed discovery or enabled account: %+v", a)
	}
	if p.discovery.Load() != 3 {
		t.Fatal("manual settings/readback triggered model discovery")
	}
}

func TestCodeArtsModelsRefreshRequiresAdminAndSameOriginCookie(t *testing.T) {
	h, _, p, _, gs := codeArtsModelsHarness(t)
	a := codeArtsModelsLogin(t, h)
	key, err := gs.CreateKeyWithProviders("models-test", "huawei-models", []string{provider.CodeArts})
	if err != nil {
		t.Fatal(err)
	}
	unlock := codeArtsRequest(h, http.MethodPost, "/admin/unlock", "", `{"key":"test-key"}`)
	cookies := unlock.Result().Cookies()
	if unlock.Code != http.StatusOK || len(cookies) != 1 {
		t.Fatalf("unlock status=%d cookies=%d", unlock.Code, len(cookies))
	}
	path := "/admin/providers/codearts/accounts/" + a.ID + "/models/refresh"
	for _, tc := range []struct {
		name, key, origin, site string
		cookie                  *http.Cookie
		want                    int
	}{
		{name: "missing admin", want: http.StatusUnauthorized},
		{name: "invalid key", key: "wrong", want: http.StatusUnauthorized},
		{name: "provider group key", key: key.Key, want: http.StatusUnauthorized},
		{name: "forged cookie", cookie: &http.Cookie{Name: "wb2api_frontend", Value: "not-issued"}, site: "same-origin", want: http.StatusUnauthorized},
		{name: "cross origin cookie", cookie: cookies[0], origin: "https://other.invalid", site: "cross-site", want: http.StatusForbidden},
		{name: "cookie without origin proof", cookie: cookies[0], want: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
			if tc.key != "" {
				r.Header.Set("Authorization", "Bearer "+tc.key)
			}
			if tc.cookie != nil {
				r.AddCookie(tc.cookie)
			}
			r.Header.Set("Origin", tc.origin)
			r.Header.Set("Sec-Fetch-Site", tc.site)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want || p.discovery.Load() != 1 {
				t.Fatalf("denied refresh status=%d want=%d upstream calls=%d", w.Code, tc.want, p.discovery.Load())
			}
		})
	}
	// A correctly issued same-origin cookie reaches the same route, proving the
	// cross-origin denial was not merely an invalid-session false positive.
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
	r.AddCookie(cookies[0])
	r.Header.Set("Origin", "http://example.com")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || p.discovery.Load() != 2 {
		t.Fatalf("same-origin cookie refresh status=%d calls=%d", w.Code, p.discovery.Load())
	}
	if codeArtsModelsStatus(t, h).Enabled {
		t.Fatal("cookie refresh enabled a disabled account")
	}
}

func TestCodeArtsModelsRefreshRejectsUnknownAccountAndInvalidBodiesBeforeUpstream(t *testing.T) {
	h, _, p, _, _ := codeArtsModelsHarness(t)
	a := codeArtsModelsLogin(t, h)
	path := "/admin/providers/codearts/accounts/" + a.ID + "/models/refresh"
	for _, tc := range []struct {
		name, path, body string
		want             int
	}{
		{name: "unknown account", path: "/admin/providers/codearts/accounts/ca_missing/models/refresh", body: "{}", want: http.StatusNotFound},
		{name: "unknown field", path: path, body: `{"models":["Injected-Model"]}`, want: http.StatusBadRequest},
		{name: "null", path: path, body: "null", want: http.StatusBadRequest},
		{name: "trailing JSON", path: path, body: "{} {}", want: http.StatusBadRequest},
		{name: "oversize", path: path, body: strings.Repeat(" ", 1025) + "{}", want: http.StatusBadRequest},
		{name: "array", path: path, body: "[]", want: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := codeArtsRequest(h, http.MethodPost, tc.path, testAPIKey, tc.body)
			if w.Code != tc.want || p.discovery.Load() != 1 {
				t.Fatalf("invalid refresh status=%d want=%d upstream calls=%d", w.Code, tc.want, p.discovery.Load())
			}
		})
	}
	if codeArtsModelsStatus(t, h).Enabled {
		t.Fatal("invalid refresh enabled a disabled account")
	}
}

func TestCodeArtsModelsRefreshFailureKeepsLastCatalogAndSanitizesErrors(t *testing.T) {
	h, _, p, _, _ := codeArtsModelsHarness(t)
	before := codeArtsModelsLogin(t, h)
	const secret = "SYNTHETIC_DISCOVERY_PRIVATE_MATERIAL"
	p.setCatalog(codearts.ModelCatalog{Sources: []codearts.ModelSourceResult{
		{Source: "agent-center", ErrorCode: secret},
		{Source: "builtin", ErrorCode: secret},
		{Source: "benefit", ErrorCode: secret},
	}}, errors.New(secret))
	w := codeArtsRequest(h, http.MethodPost, "/admin/providers/codearts/accounts/"+before.ID+"/models/refresh", testAPIKey, "{}")
	if w.Code != http.StatusBadGateway && w.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed refresh status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), secret) {
		t.Fatal("upstream error material exposed in refresh response")
	}
	after := codeArtsModelsStatus(t, h)
	if after.Enabled || !reflect.DeepEqual(after.Models, before.Models) || !reflect.DeepEqual(after.DiscoveredModels, before.DiscoveredModels) || !reflect.DeepEqual(after.ManualModels, before.ManualModels) {
		t.Fatal("failed refresh lost cached models or changed account authorization")
	}
	if after.ModelDiscovery.Status != "failed" || after.ModelDiscovery.ErrorCode != "discovery_failed" || !after.ModelDiscovery.LastSuccess.Equal(before.ModelDiscovery.LastSuccess) || after.ModelDiscovery.LastAttempt.IsZero() || after.ModelDiscovery.NextRefresh.IsZero() {
		t.Fatalf("failed refresh metadata=%+v", after.ModelDiscovery)
	}
	for _, source := range after.ModelDiscovery.Sources {
		if source.ErrorCode != "source_failed" {
			t.Fatalf("unexpected source error code %q", source.ErrorCode)
		}
	}
	public, err := json.Marshal(after)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{secret, "SYNTHETIC_ACCESS", "SYNTHETIC_SECRET", "SYNTHETIC_TOKEN", "SYNTHETIC_REFRESH"} {
		if strings.Contains(string(public), forbidden) {
			t.Fatal("cached metadata exposed private material")
		}
	}
	if p.discovery.Load() != 2 {
		t.Fatalf("failed refresh or status read retried upstream: %d", p.discovery.Load())
	}
}
