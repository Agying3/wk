package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

type raccoonFaultStore struct {
	credentialstore.Store
	failLoad, failDelete bool
}

func (s *raccoonFaultStore) Load(ctx context.Context, ref string) (credentialstore.Record, error) {
	if s.failLoad {
		return credentialstore.Record{}, credentialstore.ErrUnavailable
	}
	return s.Store.Load(ctx, ref)
}

func (s *raccoonFaultStore) Delete(ctx context.Context, ref string) error {
	if s.failDelete {
		return credentialstore.ErrUnavailable
	}
	return s.Store.Delete(ctx, ref)
}

func mockRaccoonResponse(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
}

const testRaccoonCatalog = `{"data":{"categories":[{"models":[{"name":"paid","billing_effective_multiplier":1},{"name":"free","billing_effective_multiplier":0}]}]}}`

func raccoonRegressionFixture(t *testing.T) (*rr.Runtime, string, *raccoonFaultStore) {
	t.Helper()
	rt := testRaccoon()
	store := &raccoonFaultStore{Store: rt.Secrets}
	rt.Secrets = store
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case rc.CatalogPath:
				return mockRaccoonResponse(200, testRaccoonCatalog)
			case rc.BalancePath:
				return mockRaccoonResponse(200, `{"data":{"available_points":0}}`)
			default:
				return nil, errors.New("unexpected endpoint")
			}
		})}, nil
	}
	id, err := rt.Import(t.Context(), fakeRaccoon("review"), "review", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = rt.Control(t.Context(), id, "enable", ""); err != nil {
		t.Fatal(err)
	}
	if err = rt.Refresh(t.Context(), id, "models", false); err != nil {
		t.Fatal(err)
	}
	return rt, id, store
}

func TestRaccoonRegionChangesAndDetection(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	dir := t.TempDir()
	gs, err := groups.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = gs.Create("review"); err != nil {
		t.Fatal(err)
	}
	if err = gs.ChangeAccountGroups(provider.GroupKey(provider.Raccoon, id), provider.Raccoon, groups.RegionCN, []string{"review"}, "replace"); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{Groups: gs, Raccoon: rt, RaccoonEnabled: true})
	if err = h.setGroupRegionChecked("review", groups.RegionGlobal); err == nil {
		t.Fatal("accepted conflicting member region")
	}
	if err = gs.SetGroupRegion("review", groups.RegionGlobal); err == nil || gs.RegionOf("review") != groups.RegionAll {
		t.Fatal("store committed conflicting group region")
	}
	w := codeArtsRequest(h, "POST", "/admin/groups/auto-detect-regions", testAPIKey, "")
	if w.Code != 200 || gs.RegionOf("review") != groups.RegionCN {
		t.Fatal("Raccoon membership not counted", w.Code)
	}
	if err = gs.CreateWithRegion("overseas", groups.RegionGlobal); err != nil {
		t.Fatal(err)
	}
	if err = gs.SetAccountGroups("raccoon/"+id, []string{"overseas"}); !errors.Is(err, groups.ErrInvalidMembership) {
		t.Fatal("legacy writer accepted incompatible membership")
	}
	// Load an incompatible membership written before the region fix.
	raw, _ := json.Marshal(map[string][]string{"raccoon/" + id: {"overseas"}})
	if err = os.WriteFile(filepath.Join(dir, "account-groups.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	legacy, e := groups.New(dir)
	if e != nil || !legacy.AccountsInGroup("overseas")["raccoon/"+id] {
		t.Fatal("invalid legacy fixture", e)
	}
	legacyHandler := newTestHandler(t, Config{Groups: legacy, Raccoon: rt, RaccoonEnabled: true})
	allow := legacyHandler.raccoonAllow(requestScope{kind: "group", providers: []string{provider.Raccoon}, group: "overseas"})
	if allow == nil || len(allow) != 0 {
		t.Fatal("legacy incompatible membership was routable")
	}
}

func TestRaccoonCredentialBackendRecovery(t *testing.T) {
	rt, id, store := raccoonRegressionFixture(t)
	ctx := t.Context()
	store.failLoad = true
	h := newTestHandler(t, Config{Raccoon: rt, RaccoonEnabled: true, APIKey: testAPIKey})
	body := `{"model":"raccoon/paid","messages":[{"role":"user","content":"hi"}]}`
	for i := 0; i < 3; i++ {
		w := codeArtsRequest(h, "POST", "/v1/chat/completions", testAPIKey, body)
		if w.Code != 503 || !strings.Contains(w.Body.String(), "credential_unavailable") {
			t.Fatal("unexpected storage error", w.Code)
		}
	}
	a, err := rt.Get(ctx, id)
	if err != nil || a.AuthFailed || a.Failures != 0 || a.Reason("paid") != "" || a.InFlight() != 0 {
		t.Fatal("storage failure poisoned account")
	}
	store.failLoad = false
	if _, err = rt.Client(ctx, a, "chat"); err != nil {
		t.Fatal(err)
	}
}

func TestRaccoonLateCollectionCannotUndoAuthFailure(t *testing.T) {
	for _, resource := range []string{"models", "credential"} {
		t.Run(resource, func(t *testing.T) {
			ctx := t.Context()
			rt, id, _ := raccoonRegressionFixture(t)
			started, release := make(chan struct{}), make(chan struct{})
			normal := rt.Transport
			rt.Transport = func(context.Context, string, string) (*http.Client, error) {
				return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == rc.BalancePath {
						return mockRaccoonResponse(401, "{}")
					}
					close(started)
					select {
					case <-release:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
					return mockRaccoonResponse(200, testRaccoonCatalog)
				})}, nil
			}
			finished := make(chan error, 1)
			go func() { finished <- rt.Refresh(ctx, id, resource, false) }()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("catalog was not started")
			}
			err := rt.Refresh(ctx, id, "balance", false)
			close(release)
			if e := <-finished; e != nil {
				t.Fatal(e)
			}
			if err == nil || rr.Failure(err).Code != "authorization_required" {
				t.Fatal("missing authentication rejection")
			}
			a, err := rt.Get(ctx, id)
			if err != nil || !a.AuthFailed || a.RefreshErrors["balance"] != "authorization_required" {
				t.Fatal("stale success masked rejection")
			}
			rt.Transport = normal
			if err = rt.Refresh(ctx, id, "models", false); err != nil {
				t.Fatal(err)
			}
			a, _ = rt.Get(ctx, id)
			if !a.AuthFailed {
				t.Fatal("model collection reset authentication")
			}
			if err = rt.Refresh(ctx, id, "credential", false); err != nil {
				t.Fatal(err)
			}
			a, _ = rt.Get(ctx, id)
			if a.AuthFailed || a.RefreshErrors["balance"] == "" {
				t.Fatal("explicit verification failed or cleared other resource error")
			}
		})
	}
}

func TestRaccoonHealthOnlyCountsUsableModels(t *testing.T) {
	ctx := t.Context()
	rt, id, _ := raccoonRegressionFixture(t)
	h := newTestHandler(t, Config{Raccoon: rt, RaccoonEnabled: true})
	block := func(model string) {
		t.Helper()
		l, e := rt.Acquire(ctx, model, "", nil)
		if e != nil {
			t.Fatal(e)
		}
		if e = l.Finish(rc.Fail(429, "model_rate_limited"), false); e != nil {
			t.Fatal(e)
		}
	}
	block("free")
	if h.raccoonAvailability(ctx)["servable"] != true {
		t.Fatal("partial limit hid usable model")
	}
	if err := rt.Refresh(ctx, id, "balance", false); err != nil {
		t.Fatal(err)
	}
	if h.raccoonAvailability(ctx)["servable"] != false {
		t.Fatal("only affordable model is blocked")
	}
	replacement := fakeRaccoon("review")
	replacement.AccessToken += "new"
	if _, err := rt.Import(ctx, replacement, "", id); err != nil {
		t.Fatal(err)
	}
	a, err := rt.Get(ctx, id)
	if err != nil || a.Balance == nil || !a.Exhausted || a.BalanceAt == 0 || a.Reason("paid") != "insufficient_balance" || a.Reason("free") != "model_rate_limited" {
		t.Fatal("replacement erased exhaustion or explicit limit")
	}
	renewalTransport(rt, func(*http.Request) (*http.Response, error) {
		return mockRaccoonResponse(200, `{"data":{"available_points":12}}`)
	})
	if e := rt.Refresh(ctx, id, "balance", false); e != nil {
		t.Fatal(e)
	}
	block("paid")
	a, _ = rt.Get(ctx, id)
	if h.raccoonAvailability(ctx)["servable"] != false || raccoonRow(a)["available"] != false || a.Reason("") != "model_rate_limited" {
		t.Fatal("all blocked models counted as healthy")
	}
}

func TestRaccoonRetiredCredentialRecovery(t *testing.T) {
	ctx := t.Context()
	rt, id, store := raccoonRegressionFixture(t)
	before, _ := rt.Get(ctx, id)
	store.failDelete = true
	newCred := fakeRaccoon("review")
	newCred.AccessToken += "new"
	payload, _ := json.Marshal(map[string]any{"accounts": []rc.Credential{newCred}})
	h := newTestHandler(t, Config{Raccoon: rt, RaccoonEnabled: true, APIKey: testAPIKey})
	w := codeArtsRequest(h, "POST", "/admin/providers/raccoon/accounts/"+id+"/reauthorize", testAPIKey, string(payload))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"success":1`) || !strings.Contains(w.Body.String(), "previous_credential_cleanup_failed") {
		t.Fatal("committed replacement misreported")
	}
	after, _ := rt.Get(ctx, id)
	if after.Ref == before.Ref || len(after.PendingCleanup) != 1 || after.PendingCleanup[0] != before.Ref {
		t.Fatal("old reference not retained for cleanup")
	}
	row, _ := json.Marshal(raccoonRow(after))
	if strings.Contains(string(row), before.Ref) || strings.Contains(string(row), after.Ref) {
		t.Fatal("secret reference leaked")
	}
	restarted := &rr.Runtime{Authority: rt.Authority, Secrets: store}
	store.failDelete = false
	if err := restarted.RetryCleanup(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := restarted.RetryCleanup(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(ctx, before.Ref); !errors.Is(err, credentialstore.ErrNotFound) {
		t.Fatal("retired secret still present")
	}
	if _, err := store.Load(ctx, after.Ref); err != nil {
		t.Fatal("active credential removed")
	}
	a, _ := restarted.Get(ctx, id)
	if len(a.PendingCleanup) != 0 {
		t.Fatal("cleanup receipt missing")
	}
}

func TestRaccoonInvalidCleanupTargetsAreRejected(t *testing.T) {
	ctx := t.Context()
	rt, id, store := raccoonRegressionFixture(t)
	a, err := rt.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	authority := rt.Authority.(*codeArtsTestAuthority)
	for _, ref := range []string{a.Ref, strings.ToUpper(a.Ref), "workbuddy2api/raccoon/rc_other/" + strings.Repeat("1", 32), "workbuddy2api/raccoon/" + id + "/../other"} {
		a.PendingCleanup = []string{ref}
		raw, _ := json.Marshal(map[string]any{"Backend": store.Kind() + ":" + store.Identity(), "Accounts": map[string]*rr.Account{id: a}})
		authority.mu.Lock()
		authority.raw = raw
		authority.mu.Unlock()
		if err = rt.RetryCleanup(ctx, id); err == nil || rr.Failure(err).Code != "invalid_raccoon_state" {
			t.Fatal("accepted invalid cleanup target")
		}
		if _, err = store.Load(ctx, a.Ref); err != nil {
			t.Fatal("active record lost")
		}
	}
}

func TestRaccoonPendingCleanupSurvivesDeleteFailure(t *testing.T) {
	ctx := t.Context()
	rt, id, store := raccoonRegressionFixture(t)
	store.failDelete = true
	c := fakeRaccoon("review")
	c.AccessToken += "other"
	if _, err := rt.Import(ctx, c, "", id); err == nil || rr.Failure(err).Code != "previous_credential_cleanup_failed" {
		t.Fatal("missing cleanup warning")
	}
	cleanup := func() error { return nil }
	if rt.Delete(ctx, id, cleanup) == nil {
		t.Fatal("delete lost pending reference")
	}
	a, e := rt.Get(ctx, id)
	if e != nil || !a.Deleted || len(a.PendingCleanup) != 1 {
		t.Fatal("delete did not preserve tombstone")
	}
	store.failDelete = false
	if e = rt.Delete(ctx, id, cleanup); e != nil {
		t.Fatal(e)
	}
	if len(store.Store.(*codeArtsTestSecrets).records) != 0 {
		t.Fatal("credential records left after deletion")
	}
}
