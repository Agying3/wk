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
	"testing"
	"time"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
)

// Selection tests inject metadata and an unavailable secret backend. Any
// attempt to fetch credentials or call an upstream is a test failure.
type codeArtsSelectionAuthority struct {
	mu     sync.Mutex
	raw    json.RawMessage
	writes int
	fail   bool
}

func (a *codeArtsSelectionAuthority) View(ctx context.Context, _ string) (json.RawMessage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fail {
		return nil, errors.New("test authority unavailable")
	}
	return append(json.RawMessage(nil), a.raw...), ctx.Err()
}
func (a *codeArtsSelectionAuthority) Update(ctx context.Context, _ string, change func(json.RawMessage) (json.RawMessage, error)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fail {
		return errors.New("test authority unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	next, err := change(append(json.RawMessage(nil), a.raw...))
	if err != nil {
		return err
	}
	a.raw = next
	a.writes++
	return nil
}

type codeArtsSelectionSecrets struct{ t *testing.T }

func (s codeArtsSelectionSecrets) Kind() string     { return "selection-test" }
func (s codeArtsSelectionSecrets) Identity() string { return "selection-test-backend" }
func (s codeArtsSelectionSecrets) Load(context.Context, string) (credentialstore.Record, error) {
	s.t.Error("metadata selection read secret")
	return credentialstore.Record{}, credentialstore.ErrNotFound
}
func (s codeArtsSelectionSecrets) Save(context.Context, string, credentialstore.Record) error {
	s.t.Error("metadata selection wrote secret")
	return credentialstore.ErrUnavailable
}
func (s codeArtsSelectionSecrets) Delete(context.Context, string) error {
	s.t.Error("metadata selection deleted secret")
	return credentialstore.ErrUnavailable
}

func newCodeArtsSelectionHandler(t *testing.T) (*Handler, *codeArtsSelectionAuthority) {
	t.Helper()
	h, _, _ := newGroupTestHandler(t)
	authority := &codeArtsSelectionAuthority{}
	runtime, err := codeartsruntime.New(codeartsruntime.Options{Authority: authority, Secrets: codeArtsSelectionSecrets{t}, ProtocolFactory: func(context.Context, string, string) (codeartsruntime.Protocol, error) {
		t.Error("metadata selection created upstream client")
		return nil, errors.New("unexpected upstream")
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := runtime.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	account := codeartsruntime.Account{ID: "ca_selection", Provider: provider.CodeArts, Subject: "subject", Region: "cn-north-4", Label: "CodeArts", CredentialRef: "codearts/accounts/ca_selection", Enabled: true, Models: []string{"native-model"}, State: "ready", ExpiresAt: time.Now().Add(time.Hour), Generation: 1}
	authority.mu.Lock()
	var state map[string]json.RawMessage
	if err := json.Unmarshal(authority.raw, &state); err != nil {
		t.Fatal(err)
	}
	state["accounts"], _ = json.Marshal(map[string]codeartsruntime.Account{account.ID: account})
	authority.raw, _ = json.Marshal(state)
	authority.mu.Unlock()
	h.cfg.CodeArts = runtime
	h.cfg.CodeArtsEnabled = true
	return h, authority
}

func TestCodeArtsPlaygroundMetadataDoesNotGainDefaultMembership(t *testing.T) {
	h, authority := newCodeArtsSelectionHandler(t)
	before := authority.writes
	gs, accounts, err := h.playgroundSnapshot(true)
	if err != nil {
		t.Fatal(err)
	}
	var codeArts *playgroundAccount
	for i := range accounts {
		if accounts[i].UID == "ca_selection" {
			codeArts = &accounts[i]
		}
	}
	if codeArts == nil || codeArts.Provider != provider.CodeArts || len(codeArts.Groups) != 0 || !codeArts.Available {
		t.Fatalf("CodeArts metadata=%+v", codeArts)
	}
	for _, g := range gs {
		if g.Name == groups.DefaultGroup && g.Accounts != 1 {
			t.Fatalf("CodeArts leaked into default group: %+v", g)
		}
	}
	if authority.writes != before {
		t.Fatal("selection mutated CodeArts authority")
	}
	scope := requestScope{kind: "playground", group: groups.DefaultGroup, selection: map[string]bool{"u2": true, "ca_selection": true}}
	if got := h.playgroundAllow(scope); len(got) != 1 || !got["u2"] {
		t.Fatalf("default selection=%v", got)
	}
}

func TestCodeArtsGroupAssignmentsDisableBeforeReassignment(t *testing.T) {
	h, _ := newCodeArtsSelectionHandler(t)
	if err := h.cfg.Groups.CreateWithRegion("ca-users", groups.RegionCN); err != nil {
		t.Fatal(err)
	}
	if err := h.setAccountGroupsChecked("ca_selection", []string{groups.DefaultGroup}); err == nil {
		t.Fatal("allowed CodeArts default group")
	}
	if err := h.cfg.Groups.CreateWithRegion("overseas", groups.RegionGlobal); err != nil {
		t.Fatal(err)
	}
	if err := h.setAccountGroupsChecked("ca_selection", []string{"overseas"}); err == nil {
		t.Fatal("allowed incompatible CodeArts region")
	}
	if err := h.setAccountGroupsChecked("ca_selection", []string{"ca-users"}); err != nil {
		t.Fatal(err)
	}
	account, err := h.cfg.CodeArts.Get(context.Background(), "ca_selection")
	if err != nil || account.Enabled {
		t.Fatalf("reassigned account remained active: %+v %v", account, err)
	}
	if got := h.managedAccountGroups(account.ID, provider.CodeArts); !reflect.DeepEqual(got, []string{"ca-users"}) {
		t.Fatalf("membership=%v", got)
	}
	if err := h.setGroupRegionChecked("ca-users", groups.RegionGlobal); err == nil {
		t.Fatal("allowed group region to exclude CodeArts member")
	}
	if err := h.setAccountGroupsChecked("ca_selection", nil); err != nil {
		t.Fatal(err)
	}
	if got := h.managedAccountGroups(account.ID, provider.CodeArts); len(got) != 0 {
		t.Fatalf("empty CodeArts membership=%v", got)
	}
}

func TestCodeArtsGroupRegionDetectionAndAuthorityFailure(t *testing.T) {
	h, authority := newCodeArtsSelectionHandler(t)
	if err := h.cfg.Groups.Create("ca-only"); err != nil {
		t.Fatal(err)
	}
	if err := h.cfg.Groups.SetAccountGroups("ca_selection", []string{"ca-only"}); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/admin/groups/auto-detect-regions", nil)
	w := httptest.NewRecorder()
	h.adminAutoDetectRegions(w, r)
	if w.Code != 200 || h.cfg.Groups.RegionOf("ca-only") != groups.RegionCN {
		t.Fatalf("detection=%d %s", w.Code, w.Body.String())
	}
	if err := h.cfg.Groups.SetGroupRegion("ca-only", groups.RegionAll); err != nil {
		t.Fatal(err)
	}
	authority.mu.Lock()
	authority.fail = true
	authority.mu.Unlock()
	if err := h.setGroupRegionChecked("ca-only", groups.RegionGlobal); err == nil {
		t.Fatal("changed region while CodeArts authority unavailable")
	}
	// Optional provider authority failure preserves WorkBuddy metadata.
	_, accounts, err := h.playgroundSnapshot(true)
	if err != nil || len(accounts) != 2 {
		t.Fatalf("WorkBuddy selection lost: %+v %v", accounts, err)
	}
}

func TestCodeArtsPlaygroundProviderChecksAndPinnedModel(t *testing.T) {
	h, _ := newCodeArtsSelectionHandler(t)
	if err := h.cfg.Groups.SetAccountGroups("ca_selection", []string{"vip"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		model, account, group string
		status                int
		code                  string
	}{
		{"native-model", "ca_selection", "vip", 409, "account_provider_mismatch"},
		{"codearts/native-model", "u1", "vip", 409, "account_provider_mismatch"},
		{"codearts/other-model", "ca_selection", "vip", 409, "account_unavailable"},
		{"codearts/native-model", "ca_selection", "default", 409, "account_not_in_group"},
		{"codearts/native-model", "ca_selection", "vip", 204, ""},
	} {
		raw, _ := json.Marshal(map[string]any{"request": map[string]any{"model": tc.model, "messages": []any{}}, "account_uid": tc.account, "group": tc.group})
		r := httptest.NewRequest(http.MethodPost, "/admin/playground/chat/completions", strings.NewReader(string(raw)))
		r.Header.Set("Authorization", "Bearer admin-key")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.servePlayground(w, r, func(w http.ResponseWriter, r *http.Request) {
			allow := h.allowSet(scopeFromRequest(r))
			if len(allow) != 1 || !allow["ca_selection"] {
				t.Errorf("CodeArts selection=%v", allow)
			}
			w.WriteHeader(http.StatusNoContent)
		})
		if w.Code != tc.status || tc.code != "" && !strings.Contains(w.Body.String(), tc.code) {
			t.Fatalf("model=%s account=%s result=%d %s", tc.model, tc.account, w.Code, w.Body.String())
		}
	}
}

func TestCodeArtsKeyRebindCannotEraseItsProviderBoundary(t *testing.T) {
	h, _ := newCodeArtsSelectionHandler(t)
	key, err := h.cfg.Groups.CreateKeyWithProviders("CodeArts", "vip", []string{provider.CodeArts})
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"", "default", " default "} {
		body, _ := json.Marshal(map[string]any{"name": "renamed", "group": target})
		r := httptest.NewRequest(http.MethodPut, "/admin/keys/"+key.ID, strings.NewReader(string(body)))
		r.SetPathValue("id", key.ID)
		w := httptest.NewRecorder()
		h.adminKey(w, r)
		if w.Code != 400 {
			t.Fatalf("target=%q status=%d", target, w.Code)
		}
	}
	actual, err := h.cfg.Groups.LookupKey(key.Key)
	if err != nil || actual.Group != "vip" || !reflect.DeepEqual(actual.Providers, []string{provider.CodeArts}) {
		t.Fatalf("key was changed: %+v %v", actual, err)
	}
}
