package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/provider"
	rr "workbuddy2api/internal/raccoonruntime"
)

type accountServicePersister struct {
	batchPersister
	failAt int
	after  func(int)
}

func (p *accountServicePersister) UpsertPoolAccounts(rows map[string][]byte) error {
	if p.calls+1 == p.failAt {
		p.err = errors.New("synthetic account persistence failure")
	}
	err := p.batchPersister.UpsertPoolAccounts(rows)
	if p.after != nil {
		p.after(p.calls)
	}
	return err
}

func TestAccountServiceCompositeIdentityAndContinuableFailure(t *testing.T) {
	h, rt, _, id, gs := codeArtsHarness(t)
	h.cfg.Pool = pool.New("")
	h.cfg.Pool.Add(&auth.Auth{UID: id})
	h.cfg.Pool.Add(&auth.Auth{UID: "after-business-error"})
	refs := []accountReference{{provider.WorkBuddy, id}, {provider.CodeArts, id}, {provider.WorkBuddy, "missing"}, {provider.WorkBuddy, "after-business-error"}}
	rows, stop, err := h.runAccountReferenceBatch(t.Context(), accountBatchRequest{Accounts: &refs, Action: "disable"})
	if err != nil || stop || len(rows) != len(refs) {
		t.Fatalf("batch=%#v stop=%v err=%v", rows, stop, err)
	}
	for i, status := range []string{"success", "success", "failed", "success"} {
		if rows[i].Status != status || rows[i].Provider != refs[i].Provider || rows[i].AccountID != refs[i].AccountID {
			t.Fatalf("receipt %d=%#v", i, rows[i])
		}
	}
	ca, err := rt.Get(t.Context(), id)
	if err != nil || ca.Enabled || !h.cfg.Pool.IsDisabled(id) || !h.cfg.Pool.IsDisabled("after-business-error") || !slices.Equal(gs.RegisteredGroups(id), []string{"huawei"}) {
		t.Fatal("same local ID crossed providers or stopped after a business error")
	}
}

func TestAccountServiceStorageFailureStopsWithDurablePrefix(t *testing.T) {
	h, _, _ := newGroupTestHandler(t)
	persister := &accountServicePersister{failAt: 2}
	h.cfg.Pool.SetStatePersister(persister)
	h.cfg.Pool.Add(&auth.Auth{UID: "never-attempted"})
	refs := []accountReference{{provider.WorkBuddy, "u1"}, {provider.WorkBuddy, "u2"}, {provider.WorkBuddy, "never-attempted"}}
	rows, stop, err := h.runAccountReferenceBatch(t.Context(), accountBatchRequest{Accounts: &refs, Action: "disable"})
	if err != nil || !stop || len(rows) != 3 || persister.calls != 2 {
		t.Fatalf("rows=%#v stop=%v calls=%d err=%v", rows, stop, persister.calls, err)
	}
	if rows[0].Status != "success" || rows[1].Status != "failed" || rows[1].Code != "account_persistence_failed" || rows[2].Status != "skipped" || !rows[2].Retryable {
		t.Fatalf("lost partial receipt: %#v", rows)
	}
	if !h.cfg.Pool.IsDisabled("u1") || !h.cfg.Pool.IsDisabled("u2") || h.cfg.Pool.IsDisabled("never-attempted") {
		t.Fatal("receipts do not match applied memory state")
	}
	var durable struct {
		Disabled bool `json:"disabled"`
	}
	if json.Unmarshal(persister.rows["u1"], &durable) != nil || !durable.Disabled {
		t.Fatal("first successful item was not retained in persistence")
	}
}

func TestAccountServiceCancellationPreservesCompleteIdentityReceipts(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(map[bool]string{true: "before-first", false: "after-first-commit"}[before], func(t *testing.T) {
			h, _, _ := newGroupTestHandler(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			persister := &accountServicePersister{after: func(int) { cancel() }}
			h.cfg.Pool.SetStatePersister(persister)
			if before {
				cancel()
			}
			refs := []accountReference{{provider.WorkBuddy, "u1"}, {provider.WorkBuddy, "u2"}}
			rows, stop, err := h.runAccountReferenceBatch(ctx, accountBatchRequest{Accounts: &refs, Action: "disable"})
			if err != nil || !stop || len(rows) != 2 {
				t.Fatalf("rows=%#v stop=%v err=%v", rows, stop, err)
			}
			for i, ref := range refs {
				status := "skipped"
				if !before && i == 0 {
					status = "success"
				}
				if rows[i].Status != status || rows[i].AccountID != ref.AccountID || rows[i].Provider != ref.Provider {
					t.Fatalf("cancelled receipt=%#v", rows[i])
				}
			}
			if h.cfg.Pool.IsDisabled("u1") == before || h.cfg.Pool.IsDisabled("u2") {
				t.Fatal("cancelled suffix was executed")
			}
		})
	}
}

func TestAccountServiceValidationMatchesLegacyAndComposite(t *testing.T) {
	for _, action := range []string{"enable", "disable", "clear-cooldown"} {
		t.Run(action, func(t *testing.T) {
			h, _, _ := newGroupTestHandler(t)
			if _, busy, err := h.cfg.Pool.BeginDelete("u1"); err != nil || busy {
				t.Fatalf("arrange tombstone: %v busy=%v", err, busy)
			}
			legacy := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/unused", nil)
			r.SetPathValue("uid", "u1")
			switch action {
			case "enable":
				h.enableAccount(legacy, r)
			case "disable":
				h.disableAccount(legacy, r)
			case "clear-cooldown":
				h.clearCooldownAccount(legacy, r)
			}
			refs := []accountReference{{provider.WorkBuddy, "u1"}}
			rows, stop, err := h.runAccountReferenceBatch(t.Context(), accountBatchRequest{Accounts: &refs, Action: action})
			batch := transferRequest(t, h, "/admin/accounts/batch", accountBatchRequest{UIDs: []string{"u1"}, Action: action})
			if legacy.Code != 409 || !strings.Contains(legacy.Body.String(), "deletion_pending") || err != nil || stop || len(rows) != 1 || rows[0].Code != "deletion_pending" || !strings.Contains(batch.Body.String(), "deletion_pending") {
				t.Fatalf("validation mismatch: legacy=%d %s rows=%#v batch=%s err=%v", legacy.Code, legacy.Body.String(), rows, batch.Body.String(), err)
			}
		})
	}
}

func TestAccountServicePendingGroupsMustCompleteBeforeEnable(t *testing.T) {
	h, _, _ := newGroupTestHandler(t)
	if added, err := h.cfg.Pool.AddPending(&auth.Auth{UID: "pending"}, "pending groups", []string{"vip"}); err != nil || !added {
		t.Fatalf("arrange pending: added=%v err=%v", added, err)
	}
	refs := []accountReference{{provider.WorkBuddy, "pending"}}
	rows, _, err := h.runAccountReferenceBatch(t.Context(), accountBatchRequest{Accounts: &refs, Action: "enable"})
	if err != nil || len(rows) != 1 || rows[0].Code != "group_required" {
		t.Fatalf("pending account enabled: %#v err=%v", rows, err)
	}
	plan, err := planAccountAction(refs[0], "groups", []string{"vip"}, "replace")
	if err != nil || h.executeAccountAction(t.Context(), plan) != nil {
		t.Fatal("manual group completion failed")
	}
	status, _ := h.cfg.Pool.Status("pending")
	if len(status.PendingGroups) != 0 || !status.Disabled {
		t.Fatal("pending groups cleared before membership or enabled account")
	}
	rows, _, err = h.runAccountReferenceBatch(t.Context(), accountBatchRequest{Accounts: &refs, Action: "enable"})
	if err != nil || rows[0].Status != "success" || h.cfg.Pool.IsDisabled("pending") {
		t.Fatal("completed membership did not admit enable")
	}
}

func TestAccountServiceMetadataRetryPreservesManualMembership(t *testing.T) {
	for _, manual := range [][]string{{"manual"}, {}} {
		t.Run(strings.Join(manual, ","), func(t *testing.T) {
			h, rt, protocol, _, gs := codeArtsHarness(t)
			if err := gs.Create("manual"); err != nil {
				t.Fatal(err)
			}
			entry := accountMetadataEntry{Provider: provider.CodeArts, SourceAccountID: "repeat-source", Label: "metadata", Groups: []string{"huawei"}, ManualModels: []string{"Native-Model"}}
			account, err := h.importCodeArtsMetadata(t.Context(), entry)
			if err != nil {
				t.Fatal(err)
			}
			generation := account.Generation
			calls := protocol.seq.Load()
			if err := gs.SetAccountGroups(account.ID, manual); err != nil {
				t.Fatal(err)
			}
			preview := h.metadataPreviewRows(t.Context(), []accountMetadataEntry{entry})
			again, err := h.importCodeArtsMetadata(t.Context(), entry)
			if preview[0].Code != "metadata_groups_conflict" || registryError(err).code != "metadata_groups_conflict" || again.ID != account.ID {
				t.Fatalf("retry=%#v preview=%#v err=%v", again, preview, err)
			}
			current, _ := rt.Get(t.Context(), account.ID)
			actual, exists, err := gs.RegisteredMembership(account.ID)
			if err != nil || !exists || !groups.EqualMemberships(actual, manual) || current.Generation != generation || current.Enabled || protocol.seq.Load() != calls {
				t.Fatal("repeat import changed membership, generation, authorization, or called provider")
			}
		})
	}
}

func TestAccountServiceMetadataGroupInterruptionRequiresReview(t *testing.T) {
	for _, targets := range [][]string{{"huawei"}, {}} {
		t.Run(strings.Join(targets, ","), func(t *testing.T) {
			h, rt, _, _, _ := codeArtsHarness(t)
			dir := t.TempDir()
			gs, err := groups.New(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := gs.Create("huawei"); err != nil {
				t.Fatal(err)
			}
			h.cfg.Groups = gs
			blocked := filepath.Join(dir, "account-groups.json.tmp")
			if err := os.Mkdir(blocked, 0700); err != nil {
				t.Fatal(err)
			}
			entry := accountMetadataEntry{Provider: provider.CodeArts, SourceAccountID: "interrupted-source", Label: "metadata", Groups: targets, ManualModels: []string{"Native-Model"}}
			account, err := h.importCodeArtsMetadata(t.Context(), entry)
			if account.ID == "" || registryError(err).code != "group_update_failed" {
				t.Fatalf("interruption not injected: account=%#v err=%v", account, err)
			}
			if _, exists, err := gs.RegisteredMembership(account.ID); err != nil || exists {
				t.Fatal("failed write published a membership")
			}
			if err := os.Remove(blocked); err != nil {
				t.Fatal(err)
			}
			if _, err := h.importCodeArtsMetadata(t.Context(), entry); registryError(err).code != "metadata_groups_conflict" {
				t.Fatalf("absence was treated as recorded intent: %v", err)
			}
			if err := gs.SetAccountGroups(account.ID, []string{}); err != nil {
				t.Fatal(err)
			}
			_, err = h.importCodeArtsMetadata(t.Context(), entry)
			if len(targets) == 0 {
				if err != nil {
					t.Fatalf("explicit empty membership did not match empty target: %v", err)
				}
			} else if registryError(err).code != "metadata_groups_conflict" {
				t.Fatalf("manual clear overwritten: %v", err)
			}
			current, err := rt.Get(t.Context(), account.ID)
			if err != nil || current.Enabled || current.State != "pending_credential" {
				t.Fatal("interrupted account escaped authorization quarantine")
			}
		})
	}
}

// Returns one intentionally stale read while another caller stages the same
// source. The subsequent authority transaction must report created=false.
type accountServiceMetadataRaceAuthority struct {
	codeArtsTestAuthority
	onView func()
}

func (a *accountServiceMetadataRaceAuthority) View(ctx context.Context, key string) (json.RawMessage, error) {
	raw, err := a.codeArtsTestAuthority.View(ctx, key)
	if fn := a.onView; fn != nil && err == nil {
		a.onView = nil
		fn()
	}
	return raw, err
}

func TestAccountServiceMetadataCreatedReceiptProtectsConcurrentStaging(t *testing.T) {
	authority := &accountServiceMetadataRaceAuthority{}
	rt, err := codeartsruntime.New(codeartsruntime.Options{Authority: authority, Secrets: &codeArtsTestSecrets{records: map[string]credentialstore.Record{}}, ProtocolFactory: func(context.Context, string, string) (codeartsruntime.Protocol, error) {
		return &codeArtsTestProtocol{}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = rt.Shutdown(ctx)
	})
	gs, err := groups.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"requested", "manual"} {
		if err := gs.Create(name); err != nil {
			t.Fatal(err)
		}
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, CodeArts: rt, Groups: gs})
	entry := accountMetadataEntry{Provider: provider.CodeArts, SourceAccountID: "concurrent-source", Label: "staged", Groups: []string{"requested"}, ManualModels: []string{"Native-Model"}}
	var staged codeartsruntime.Account
	authority.onView = func() {
		var err error
		staged, err = rt.StageMetadata(t.Context(), entry.Label, entry.ManualModels, entry.SourceAccountID)
		if err != nil {
			t.Fatal(err)
		}
		if err := gs.SetAccountGroups(staged.ID, []string{"manual"}); err != nil {
			t.Fatal(err)
		}
	}
	account, err := h.importCodeArtsMetadata(t.Context(), entry)
	if registryError(err).code != "metadata_groups_conflict" || account.ID != staged.ID || !slices.Equal(gs.RegisteredGroups(staged.ID), []string{"manual"}) {
		t.Fatalf("concurrent metadata staging overwritten: account=%#v err=%v", account, err)
	}
}

func TestAccountServiceHTTPKeepsCodeArtsOriginAdmissionPerItem(t *testing.T) {
	h, rt, _, id, _ := codeArtsHarness(t)
	h.cfg.Pool = pool.New("")
	h.cfg.Pool.Add(&auth.Auth{UID: "before-origin-rejection"})
	h.cfg.Pool.Add(&auth.Auth{UID: "after-origin-rejection"})
	const session = "synthetic-account-service-session"
	h.sessionsMu.Lock()
	h.sessions[sessionDigest(session)] = time.Now().Add(time.Hour)
	h.sessionsMu.Unlock()
	refs := []accountReference{{provider.WorkBuddy, "before-origin-rejection"}, {provider.CodeArts, id}, {provider.WorkBuddy, "after-origin-rejection"}}
	raw, err := json.Marshal(accountBatchRequest{Accounts: &refs, Action: "disable"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/admin/accounts/batch", strings.NewReader(string(raw)))
	r.Header.Set("Origin", "https://unrelated.invalid")
	r.AddCookie(&http.Cookie{Name: "wb2api_frontend", Value: session})
	w := httptest.NewRecorder()
	registryTestMux(h.Handler).ServeHTTP(w, r)
	var response struct {
		Results []accountBatchRow `json:"results"`
		Stop    bool              `json:"stop"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Stop || len(response.Results) != 3 || response.Results[0].Status != "success" || response.Results[1].Code != "account_action_failed" || response.Results[2].Status != "success" {
		t.Fatalf("provider origin gate lost: %d %s", w.Code, w.Body.String())
	}
	account, err := rt.Get(t.Context(), id)
	if err != nil || !account.Enabled || !h.cfg.Pool.IsDisabled("before-origin-rejection") || !h.cfg.Pool.IsDisabled("after-origin-rejection") {
		t.Fatal("origin rejection changed the provider or stopped unrelated items")
	}
	r = httptest.NewRequest(http.MethodPatch, "/admin/accounts/codearts/"+id, strings.NewReader(`{"enabled":false}`))
	r.Header.Set("Origin", "https://unrelated.invalid")
	r.AddCookie(&http.Cookie{Name: "wb2api_frontend", Value: session})
	w = httptest.NewRecorder()
	registryTestMux(h.Handler).ServeHTTP(w, r)
	if w.Code != 403 || !strings.Contains(w.Body.String(), "origin_rejected") {
		t.Fatalf("patch origin gate lost: %d %s", w.Code, w.Body.String())
	}
}

func TestAccountServiceCodeArtsGroupFailureRemainsDisabled(t *testing.T) {
	h, rt, _, id, _ := codeArtsHarness(t)
	dir := t.TempDir()
	gs, err := groups.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"old", "target"} {
		if err := gs.Create(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := gs.SetAccountGroups(id, []string{"old"}); err != nil {
		t.Fatal(err)
	}
	h.cfg.Groups = gs
	if err := os.Mkdir(filepath.Join(dir, "account-groups.json.tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	targets := []string{"target"}
	label := "must-not-be-applied"
	_, err = h.updateCodeArtsAccount(t.Context(), id, registryPatch{Groups: &targets, Label: &label})
	current, getErr := rt.Get(t.Context(), id)
	if !errors.Is(err, codeartsruntime.ErrAuthority) || getErr != nil || current.Enabled || current.Label == label || !slices.Equal(gs.RegisteredGroups(id), []string{"old"}) {
		t.Fatalf("disable-first transition lost: account=%#v err=%v get=%v", current, err, getErr)
	}
}

func TestAccountServiceRaccoonCompoundFailureReturnsCompletedPrefix(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	gs, err := groups.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := gs.Create("target"); err != nil {
		t.Fatal(err)
	}
	key := provider.GroupKey(provider.Raccoon, id)
	if err := gs.ChangeAccountGroups(key, provider.Raccoon, groups.RegionCN, []string{"default"}, "replace"); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: rt, RaccoonEnabled: true, Groups: gs})
	rt.Authority = alignmentEditAuthority{Authority: rt.Authority, inspect: func(raw json.RawMessage) error {
		var state struct{ Accounts map[string]*rr.Account }
		if err := json.Unmarshal(raw, &state); err != nil {
			return err
		}
		if state.Accounts[id].Label == "fail-label" {
			return errors.New("synthetic label persistence failure")
		}
		return nil
	}}
	enabled, label, names := false, "fail-label", []string{"target"}
	completed, failed, err := h.patchRaccoonAccount(t.Context(), id, registryPatch{Enabled: &enabled, Label: &label, Groups: &names})
	account, getErr := rt.Get(t.Context(), id)
	if err == nil || getErr != nil || failed != "label" || !slices.Equal(completed, []string{"disable", "groups"}) || account.Enabled || account.Label == label || !slices.Equal(gs.RegisteredGroups(key), names) {
		t.Fatalf("partial receipt lost: completed=%v failed=%s err=%v", completed, failed, err)
	}
}

type accountServiceReadbackAuthority struct {
	rr.Authority
	id   string
	fail atomic.Bool
}

func (a *accountServiceReadbackAuthority) View(ctx context.Context, key string) (json.RawMessage, error) {
	if a.fail.Load() {
		return nil, errors.New("synthetic private readback failure")
	}
	return a.Authority.View(ctx, key)
}

func (a *accountServiceReadbackAuthority) Update(ctx context.Context, key string, fn func(json.RawMessage) (json.RawMessage, error)) error {
	arm := false
	err := a.Authority.Update(ctx, key, func(raw json.RawMessage) (json.RawMessage, error) {
		next, err := fn(raw)
		if err != nil {
			return nil, err
		}
		var state struct{ Accounts map[string]*rr.Account }
		if err := json.Unmarshal(next, &state); err != nil {
			return nil, err
		}
		if account := state.Accounts[a.id]; account != nil && account.Label == "readback-committed" {
			arm = true
		}
		return next, nil
	})
	if err == nil && arm {
		a.fail.Store(true)
	}
	return err
}

func TestAccountServiceRaccoonHTTPReadbackFailureRetainsCompletedActions(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	gs, err := groups.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := gs.Create("target"); err != nil {
		t.Fatal(err)
	}
	key := provider.GroupKey(provider.Raccoon, id)
	if err := gs.ChangeAccountGroups(key, provider.Raccoon, groups.RegionCN, []string{"default"}, "replace"); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: rt, RaccoonEnabled: true, Groups: gs})
	authority := &accountServiceReadbackAuthority{Authority: rt.Authority, id: id}
	rt.Authority = authority
	w := codeArtsRequest(registryTestMux(h.Handler), http.MethodPatch, "/admin/accounts/raccoon/"+id, testAPIKey, `{"enabled":false,"groups":["target"],"label":"readback-committed"}`)
	var receipt struct {
		Completed []string `json:"completed_actions"`
		Failed    string   `json:"failed_action"`
		Partial   bool     `json:"partial"`
	}
	if w.Code < 500 || json.Unmarshal(w.Body.Bytes(), &receipt) != nil || !receipt.Partial || receipt.Failed != "readback" || !slices.Equal(receipt.Completed, []string{"disable", "groups", "label"}) || strings.Contains(w.Body.String(), "synthetic private") {
		t.Fatalf("readback discarded successful changes: %d %s", w.Code, w.Body.String())
	}
	authority.fail.Store(false)
	account, err := rt.Get(t.Context(), id)
	if err != nil || account.Enabled || account.Label != "readback-committed" || !slices.Equal(gs.RegisteredGroups(key), []string{"target"}) {
		t.Fatal("readback receipt does not match committed account and membership")
	}
}
