package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/provider"
)

func TestWorkBuddyEmptyMembershipAppendDoesNotGrantDefault(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "composite"
		if legacy {
			name = "legacy"
		}
		t.Run(name, func(t *testing.T) {
			h, _, defaultKey := newGroupTestHandler(t)
			cleared := codeArtsRequest(h, http.MethodPatch, "/admin/accounts/workbuddy/u1", "admin-key", `{"groups":[]}`)
			if cleared.Code != http.StatusOK {
				t.Fatalf("clear membership=%d %s", cleared.Code, cleared.Body.String())
			}
			for _, path := range []string{"/admin/accounts", "/admin/accounts/workbuddy/u1"} {
				w := codeArtsRequest(h, http.MethodGet, path, "admin-key", "")
				var body struct {
					Account struct {
						Groups []string `json:"groups"`
					} `json:"account"`
					Accounts []struct {
						AccountID string   `json:"account_id"`
						Groups    []string `json:"groups"`
					} `json:"accounts"`
				}
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
					t.Fatalf("groups projection=%d %s", w.Code, w.Body.String())
				}
				if len(body.Accounts) > 0 {
					for _, account := range body.Accounts {
						if account.AccountID == "u1" && (account.Groups == nil || len(account.Groups) != 0) {
							t.Fatalf("empty membership list projection=%s", w.Body.String())
						}
					}
				} else if body.Account.Groups == nil || len(body.Account.Groups) != 0 {
					t.Fatalf("empty membership detail projection=%s", w.Body.String())
				}
			}
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			r.Header.Set("Authorization", "Bearer "+defaultKey)
			scope, ok := h.resolveScope(r)
			if !ok || h.allowSet(scope)["u1"] {
				t.Fatal("explicit empty membership must start without default-key access")
			}
			refs := []accountReference{{Provider: provider.WorkBuddy, AccountID: "u1"}}
			request := accountBatchRequest{Accounts: &refs, Action: "groups", Mode: "append", Groups: []string{"vip"}}
			if legacy {
				request.Accounts, request.UIDs = nil, []string{"u1"}
			}
			appended := transferRequest(t, h, "/admin/accounts/batch", request)
			var result struct {
				Results []accountBatchRow `json:"results"`
			}
			if appended.Code != http.StatusOK || json.Unmarshal(appended.Body.Bytes(), &result) != nil || len(result.Results) != 1 || result.Results[0].Status != "success" {
				t.Fatalf("append=%d %s", appended.Code, appended.Body.String())
			}
			names := h.cfg.Groups.SnapshotAccountGroups()["u1"]
			if h.allowSet(scope)["u1"] || h.cfg.Groups.AccountsInGroup(groups.DefaultGroup)["u1"] || !slices.Equal(names, []string{"vip"}) {
				t.Fatalf("appending only vip reauthorized the default key: memberships=%v", names)
			}
		})
	}
}

type codeArtsRetryDeleteSecrets struct {
	*codeArtsTestSecrets
	failNext atomic.Bool
}

func (s *codeArtsRetryDeleteSecrets) Delete(ctx context.Context, ref string) error {
	if s.failNext.Swap(false) {
		return errors.New("synthetic cleanup failure")
	}
	return s.codeArtsTestSecrets.Delete(ctx, ref)
}

func codeArtsDeleteRetryHarness(t *testing.T) (authedHandler, *codeartsruntime.Runtime, string, *codeArtsRetryDeleteSecrets, string) {
	t.Helper()
	secrets := &codeArtsRetryDeleteSecrets{codeArtsTestSecrets: &codeArtsTestSecrets{records: map[string]credentialstore.Record{}}}
	p := &codeArtsTestProtocol{}
	rt, err := codeartsruntime.New(codeartsruntime.Options{Authority: &codeArtsTestAuthority{}, Secrets: secrets, ProtocolFactory: func(context.Context, string, string) (codeartsruntime.Protocol, error) { return p, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := rt.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	login, err := rt.BeginLogin(context.Background(), "http://127.0.0.1:18686/oauth/callback")
	if err != nil {
		t.Fatal(err)
	}
	account, err := rt.CompleteLogin(context.Background(), login.SessionID, "synthetic callback", "delete retry", []string{"Native-Model"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	gs, err := groups.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := gs.Create("huawei"); err != nil {
		t.Fatal(err)
	}
	if err := gs.SetAccountGroups(account.AccountID, []string{"huawei"}); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, CodeArts: rt, CodeArtsEnabled: true, Groups: gs})
	return h, rt, account.AccountID, secrets, dir
}

func TestCodeArtsHTTPDeleteRetriesCredentialCleanup(t *testing.T) {
	for _, prefix := range []string{"/admin/providers/codearts/accounts/", "/admin/accounts/codearts/"} {
		t.Run(prefix, func(t *testing.T) {
			h, rt, id, secrets, _ := codeArtsDeleteRetryHarness(t)
			secrets.failNext.Store(true)
			first := codeArtsRequest(h, http.MethodDelete, prefix+id, testAPIKey, "")
			if first.Code != http.StatusServiceUnavailable {
				t.Fatalf("first delete=%d %s", first.Code, first.Body.String())
			}
			if _, err := rt.Get(context.Background(), id); !errors.Is(err, codeartsruntime.ErrNotFound) {
				t.Fatalf("failed cleanup did not retain tombstone: %v", err)
			}
			if !slices.Equal(h.cfg.Groups.SnapshotAccountGroups()[id], []string{"huawei"}) {
				t.Fatal("cleanup failure prematurely changed membership")
			}
			for attempt := 0; attempt < 2; attempt++ {
				retry := codeArtsRequest(h, http.MethodDelete, prefix+id, testAPIKey, "")
				if retry.Code != http.StatusOK {
					t.Fatalf("tombstone retry %d=%d %s", attempt, retry.Code, retry.Body.String())
				}
			}
			secrets.mu.Lock()
			remaining := len(secrets.records)
			secrets.mu.Unlock()
			if remaining != 0 || len(h.cfg.Groups.SnapshotAccountGroups()[id]) != 0 {
				t.Fatal("retry did not complete secret and membership cleanup")
			}
		})
	}
}

func TestCodeArtsHTTPDeleteRetriesMembershipCleanup(t *testing.T) {
	for _, prefix := range []string{"/admin/providers/codearts/accounts/", "/admin/accounts/codearts/"} {
		t.Run(prefix, func(t *testing.T) {
			h, _, id, _, dir := codeArtsDeleteRetryHarness(t)
			blocked := filepath.Join(dir, "account-groups.json.tmp")
			if err := os.Mkdir(blocked, 0700); err != nil {
				t.Fatal(err)
			}
			first := codeArtsRequest(h, http.MethodDelete, prefix+id, testAPIKey, "")
			if first.Code != http.StatusServiceUnavailable || !slices.Equal(h.cfg.Groups.SnapshotAccountGroups()[id], []string{"huawei"}) {
				t.Fatalf("membership cleanup failure=%d %s", first.Code, first.Body.String())
			}
			if err := os.Remove(blocked); err != nil {
				t.Fatal(err)
			}
			retry := codeArtsRequest(h, http.MethodDelete, prefix+id, testAPIKey, "")
			if retry.Code != http.StatusOK || len(h.cfg.Groups.SnapshotAccountGroups()[id]) != 0 {
				t.Fatalf("membership cleanup retry=%d %s", retry.Code, retry.Body.String())
			}
		})
	}
}

func TestCodeArtsHTTPDeleteRetryProtectsWorkBuddyMembership(t *testing.T) {
	h, _, id, secrets, _ := codeArtsDeleteRetryHarness(t)
	secrets.failNext.Store(true)
	if first := codeArtsRequest(h, http.MethodDelete, "/admin/accounts/codearts/"+id, testAPIKey, ""); first.Code != http.StatusServiceUnavailable {
		t.Fatalf("first delete=%d %s", first.Code, first.Body.String())
	}
	h.cfg.Pool = pool.New("")
	h.cfg.Pool.Add(&auth.Auth{UID: id})
	for _, prefix := range []string{"/admin/providers/codearts/accounts/", "/admin/accounts/codearts/"} {
		retry := codeArtsRequest(h, http.MethodDelete, prefix+id, testAPIKey, "")
		if retry.Code != http.StatusConflict || !slices.Equal(h.cfg.Groups.SnapshotAccountGroups()[id], []string{"huawei"}) {
			t.Fatalf("tombstone retry overwrote WorkBuddy memberships=%d %s", retry.Code, retry.Body.String())
		}
	}
}

func TestMetadataV2PreviewReportsDeletedSourceConflict(t *testing.T) {
	h, rt, p, _, _ := codeArtsHarness(t)
	mux := registryTestMux(h.Handler)
	document := accountMetadataDocument{Format: accountTransferFormat, Version: 2, Mode: "metadata", Accounts: []accountMetadataEntry{{Provider: provider.CodeArts, SourceAccountID: "ca_deleted_metadata_source", Label: "deleted metadata", Region: "cn", Groups: []string{"huawei"}, ManualModels: []string{"Native-Model"}}}}
	raw, err := json.Marshal(accountMetadataRequest{Document: document})
	if err != nil {
		t.Fatal(err)
	}
	decode := func(status int, body []byte) accountMetadataReceipt {
		t.Helper()
		var response struct {
			Results []accountMetadataReceipt `json:"results"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &response) != nil || len(response.Results) != 1 {
			t.Fatalf("metadata receipt=%d %s", status, body)
		}
		return response.Results[0]
	}
	imported := codeArtsRequest(mux, http.MethodPost, "/admin/accounts/import/v2", testAPIKey, string(raw))
	first := decode(imported.Code, imported.Body.Bytes())
	if first.Status != "success" || first.AccountID == "" {
		t.Fatalf("initial import=%s", imported.Body.String())
	}
	deleted := codeArtsRequest(mux, http.MethodDelete, "/admin/accounts/codearts/"+first.AccountID, testAPIKey, "")
	if deleted.Code != http.StatusOK {
		t.Fatalf("delete stub=%d %s", deleted.Code, deleted.Body.String())
	}
	before, err := rt.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sequence := p.seq.Load()
	for _, path := range []string{"/admin/accounts/import/preview/v2", "/admin/accounts/import/v2"} {
		w := codeArtsRequest(mux, http.MethodPost, path, testAPIKey, string(raw))
		row := decode(w.Code, w.Body.Bytes())
		if row.Status != "failed" || row.Code != "metadata_source_conflict" {
			t.Fatalf("deleted source must be blocked consistently: %s", w.Body.String())
		}
	}
	after, err := rt.List(context.Background())
	if err != nil || len(after) != len(before) || p.seq.Load() != sequence {
		t.Fatal("conflict preview/apply changed state or called login")
	}
}

type codeArtsLoginMembershipAuthority struct {
	codeArtsTestAuthority
	calls  int
	inject func() error
}

func (a *codeArtsLoginMembershipAuthority) Update(ctx context.Context, key string, fn func(json.RawMessage) (json.RawMessage, error)) error {
	return a.codeArtsTestAuthority.Update(ctx, key, func(raw json.RawMessage) (json.RawMessage, error) {
		a.calls++
		if a.calls == 2 {
			if err := a.inject(); err != nil {
				return nil, err
			}
		}
		return fn(raw)
	})
}

func TestCodeArtsLoginInitializationPreservesConcurrentMembership(t *testing.T) {
	h, rt, _, id, _ := codeArtsHarness(t)
	dir := t.TempDir()
	gs, err := groups.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := gs.Create("huawei"); err != nil {
		t.Fatal(err)
	}
	// The group record is absent when login first reads it. A peer commits the
	// administrator's membership before login's final initialization transaction.
	authority := &codeArtsLoginMembershipAuthority{inject: func() error {
		raw, err := json.Marshal(map[string][]string{id: {"huawei"}})
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "account-groups.json"), raw, 0600)
	}}
	gs.SetSharedAuthority(authority, true)
	h.cfg.Groups = gs
	login, err := rt.BeginLogin(context.Background(), "http://127.0.0.1:18686/oauth/callback")
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{"provider": provider.CodeArts, "session_id": login.SessionID, "callback_url": "synthetic callback", "models": []string{"Native-Model"}})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/admin/account/poll", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+testAPIKey)
	w := httptest.NewRecorder()
	if !h.dispatchCodeArtsLogin(w, r, true) || w.Code != http.StatusOK {
		t.Fatalf("login completion=%d %s", w.Code, w.Body.String())
	}
	var result codeartsruntime.LoginResult
	if json.Unmarshal(w.Body.Bytes(), &result) != nil || result.AccountID != id {
		t.Fatalf("unexpected relogin identity=%s", w.Body.String())
	}
	if authority.calls != 2 {
		t.Fatalf("final initialization transaction not exercised: %d", authority.calls)
	}
	if got := gs.SnapshotAccountGroups()[id]; !slices.Equal(got, []string{"huawei"}) {
		t.Fatalf("login erased administrator membership: %v", got)
	}
}
