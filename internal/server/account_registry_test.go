package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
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
)

func registryTestMux(h *Handler) http.Handler {
	mux := http.NewServeMux()
	h.registerAccountRegistry(mux)
	mux.HandleFunc("POST /admin/accounts/batch", h.withFrontend(h.accountBatch))
	return mux
}

func TestAccountRegistryProviderIdentityAndLegacyDetails(t *testing.T) {
	h, rt, _, id, _ := codeArtsHarness(t)
	h.cfg.Pool = pool.New("")
	h.cfg.Pool.Add(&auth.Auth{UID: id, Nickname: "WorkBuddy same local string", AccessToken: "NEVER_EXPORT_ACCESS", RefreshToken: "NEVER_EXPORT_REFRESH"})
	mux := registryTestMux(h.Handler)
	listed := codeArtsRequest(mux, "GET", "/admin/accounts", testAPIKey, "")
	if listed.Code != 200 || strings.Contains(listed.Body.String(), "NEVER_EXPORT") || strings.Contains(listed.Body.String(), "SYNTHETIC_") {
		t.Fatalf("list=%d %s", listed.Code, listed.Body.String())
	}
	var body struct {
		Accounts []map[string]any `json:"accounts"`
		Partial  bool             `json:"partial"`
	}
	if err := json.Unmarshal(listed.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.Partial || len(body.Accounts) != 2 {
		t.Fatalf("provider identities collapsed: %s", listed.Body.String())
	}
	for _, row := range body.Accounts {
		if row["account_id"] != id || row["in_flight"] != float64(0) {
			t.Fatalf("identity/state: %#v", row)
		}
		if row["groups_error"] != "ambiguous_account_id" || row["groups"] != nil {
			t.Fatalf("collision falsely isolated groups: %#v", row)
		}
		if row["provider"] == provider.WorkBuddy {
			for _, key := range []string{"credits", "credit_updated_at", "success_count", "cooling", "breaker_fails", "auth_until"} {
				if _, ok := row[key]; !ok {
					t.Fatalf("WorkBuddy metric missing: %s", key)
				}
			}
		}
	}
	disabled := codeArtsRequest(mux, "PATCH", "/admin/accounts/codearts/"+id, testAPIKey, `{"enabled":false}`)
	if disabled.Code != 200 {
		t.Fatalf("patch=%d %s", disabled.Code, disabled.Body.String())
	}
	ca, err := rt.Get(context.Background(), id)
	if err != nil || ca.Enabled || h.cfg.Pool.IsDisabled(id) {
		t.Fatal("provider-specific patch changed another provider")
	}
	h.cfg.Pool.Add(&auth.Auth{UID: "wb-details", Nickname: "WorkBuddy details", AccessToken: "NEVER_EXPORT_ACCESS", RefreshToken: "NEVER_EXPORT_REFRESH"})
	detail := codeArtsRequest(mux, "GET", "/admin/accounts/workbuddy/wb-details", testAPIKey, "")
	if detail.Code != 200 || !strings.Contains(detail.Body.String(), `"device"`) || strings.Contains(detail.Body.String(), "NEVER_EXPORT") {
		t.Fatalf("legacy detail projection=%d %s", detail.Code, detail.Body.String())
	}
	caDetail := codeArtsRequest(mux, "GET", "/admin/accounts/codearts/"+id, testAPIKey, "")
	for _, field := range []string{"manual_models", "discovered_models", "model_discovery", "credential_ref", "refresh_status", "in_flight"} {
		if caDetail.Code != 200 || !strings.Contains(caDetail.Body.String(), `"`+field+`"`) {
			t.Fatalf("missing %s: %d %s", field, caDetail.Code, caDetail.Body.String())
		}
	}
	if strings.Contains(caDetail.Body.String(), "SYNTHETIC_") || strings.Contains(caDetail.Body.String(), `"subject"`) {
		t.Fatalf("unsafe detail: %s", caDetail.Body.String())
	}
	groupKey, err := h.cfg.Groups.CreateKey("not-admin", "huawei")
	if err != nil {
		t.Fatal(err)
	}
	denied := codeArtsRequest(mux, "GET", "/admin/accounts", groupKey.Key, "")
	if denied.Code != 401 {
		t.Fatalf("group key reached management: %d", denied.Code)
	}
}

func TestAmbiguousAccountIDRejectsGroupWritesAndLegacyImport(t *testing.T) {
	h, rt, _, id, gs := codeArtsHarness(t)
	h.cfg.Pool = pool.New("")
	h.cfg.Pool.Add(&auth.Auth{UID: id, Nickname: "WB collision"})
	h.cfg.AuthDir = t.TempDir()
	mux := registryTestMux(h.Handler)
	// The shared bare-ID membership must remain unchanged through both new
	// composite references and compatibility paths.
	for _, raw := range []string{
		`{"action":"groups","groups":[],"mode":"replace","accounts":[{"provider":"codearts","account_id":"` + id + `"}]}`,
		`{"action":"groups","groups":[],"mode":"replace","uids":["` + id + `"]}`,
	} {
		w := codeArtsRequest(mux, "POST", "/admin/accounts/batch", testAPIKey, raw)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "ambiguous_account_id") {
			t.Fatalf("ambiguous batch=%d %s", w.Code, w.Body.String())
		}
	}
	legacy := codeArtsRequest(h, "PUT", "/admin/accounts/"+id+"/groups", testAPIKey, `{"groups":[]}`)
	if legacy.Code != 409 || !strings.Contains(legacy.Body.String(), "ambiguous_account_id") {
		t.Fatalf("legacy group=%d %s", legacy.Code, legacy.Body.String())
	}
	deleted := codeArtsRequest(h, "DELETE", "/admin/account/"+id, testAPIKey, "")
	if deleted.Code != 409 || !strings.Contains(deleted.Body.String(), "ambiguous_account_id") {
		t.Fatalf("legacy delete=%d %s", deleted.Code, deleted.Body.String())
	}
	account, err := rt.Get(context.Background(), id)
	if err != nil || !account.Enabled || len(gs.SnapshotAccountGroups()[id]) != 1 || h.cfg.Pool.AuthByUID(id) == nil {
		t.Fatal("collision guard mutated accounts or memberships")
	}
	// Also refuse a prospective collision before the WorkBuddy pool/file exists.
	h.cfg.Pool = pool.New("")
	credential, _ := json.Marshal(map[string]any{"uid": id, "accessToken": "isolated-fake-access", "refreshToken": "isolated-fake-refresh", "domain": "www.codebuddy.cn"})
	request, _ := json.Marshal(accountImportRequest{Credential: credential, UIDs: []string{id}})
	preview := codeArtsRequest(h, "POST", "/admin/accounts/import/preview", testAPIKey, string(request))
	if preview.Code != 200 || !strings.Contains(preview.Body.String(), "ambiguous_account_id") {
		t.Fatalf("prospective collision preview=%d %s", preview.Code, preview.Body.String())
	}
	applied := codeArtsRequest(h, "POST", "/admin/accounts/import", testAPIKey, string(request))
	if applied.Code != 200 || !strings.Contains(applied.Body.String(), "ambiguous_account_id") || h.cfg.Pool.AuthByUID(id) != nil || len(gs.SnapshotAccountGroups()[id]) != 1 {
		t.Fatalf("prospective collision applied=%d %s", applied.Code, applied.Body.String())
	}
}

type registryFailAuthority struct {
	codeArtsTestAuthority
	fail atomic.Bool
}

func (a *registryFailAuthority) View(ctx context.Context, key string) (json.RawMessage, error) {
	if a.fail.Load() {
		return nil, errors.New("injected private authority failure")
	}
	return a.codeArtsTestAuthority.View(ctx, key)
}

func TestAccountRegistryProviderFailureIsPartial(t *testing.T) {
	a := &registryFailAuthority{}
	rt, err := codeartsruntime.New(codeartsruntime.Options{Authority: a, Secrets: &codeArtsTestSecrets{records: map[string]credentialstore.Record{}}, ProtocolFactory: func(context.Context, string, string) (codeartsruntime.Protocol, error) {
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
	p := pool.New("")
	p.Add(&auth.Auth{UID: "still-visible", Nickname: "WorkBuddy"})
	h := newTestHandler(t, Config{APIKey: testAPIKey, Pool: p, CodeArts: rt})
	a.fail.Store(true)
	w := codeArtsRequest(registryTestMux(h.Handler), "GET", "/admin/accounts", testAPIKey, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"partial":true`) || !strings.Contains(w.Body.String(), "still-visible") || !strings.Contains(w.Body.String(), "account_store_unavailable") || strings.Contains(w.Body.String(), "private authority") {
		t.Fatalf("partial source=%d %s", w.Code, w.Body.String())
	}
}

func TestAccountReferenceBatchMixedDeleteAndInFlightReceipts(t *testing.T) {
	h, rt, _, id, _ := codeArtsHarness(t)
	h.cfg.Pool = pool.New("")
	h.cfg.Pool.Add(&auth.Auth{UID: "wb-free"})
	lease, err := rt.PickLease(context.Background(), "Native-Model", map[string]bool{id: true})
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release(context.Background())
	raw, _ := json.Marshal(map[string]any{"action": "delete", "accounts": []accountReference{{provider.CodeArts, id}, {provider.WorkBuddy, "wb-free"}, {provider.CodeArts, id}}})
	w := codeArtsRequest(registryTestMux(h.Handler), "POST", "/admin/accounts/batch", testAPIKey, string(raw))
	var result struct {
		Results []accountBatchRow `json:"results"`
		Stop    bool              `json:"stop"`
	}
	if json.Unmarshal(w.Body.Bytes(), &result) != nil || w.Code != 200 || len(result.Results) != 2 || result.Stop {
		t.Fatalf("mixed batch=%d %s", w.Code, w.Body.String())
	}
	if result.Results[0].Provider != provider.CodeArts || result.Results[0].AccountID != id || result.Results[0].Status != "failed" || result.Results[0].Code != "account_busy" || !result.Results[0].Retryable {
		t.Fatalf("busy receipt: %#v", result.Results[0])
	}
	if result.Results[1].UID != "wb-free" || result.Results[1].Status != "success" || h.cfg.Pool.AuthByUID("wb-free") != nil {
		t.Fatalf("free account receipt: %#v", result.Results[1])
	}
	if _, err := rt.Get(context.Background(), id); err != nil {
		t.Fatal("in-flight account was deleted")
	}
}

func TestAccountReferenceBatchValidationAndLargeReferences(t *testing.T) {
	h := newTestHandler(t, Config{APIKey: testAPIKey, Pool: pool.New("")})
	mux := registryTestMux(h.Handler)
	for _, raw := range []string{`{"action":"disable","uids":["legacy"],"accounts":[]}`, `{"action":"disable","accounts":[]}`, `{"action":"disable","accounts":[{"provider":"unknown","account_id":"x"}]}`, `{"action":"groups","mode":"invalid","accounts":[{"provider":"workbuddy","account_id":"x"}]}`} {
		w := codeArtsRequest(mux, "POST", "/admin/accounts/batch", testAPIKey, raw)
		if w.Code != 400 {
			t.Fatalf("invalid batch accepted: %d %s", w.Code, w.Body.String())
		}
	}
	refs := make([]accountReference, 100)
	for i := range refs {
		refs[i] = accountReference{Provider: provider.WorkBuddy, AccountID: strings.Repeat("x", 180) + time.Unix(int64(i), 0).Format("150405")}
	}
	raw, _ := json.Marshal(map[string]any{"action": "disable", "accounts": refs})
	w := codeArtsRequest(mux, "POST", "/admin/accounts/batch", testAPIKey, string(raw))
	var result struct {
		Results []accountBatchRow `json:"results"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Results) != 100 {
		t.Fatalf("large supported selection: %d %s", w.Code, w.Body.String())
	}
}

func TestAccountRegistryInvalidPatchDoesNotDisableOrRegroup(t *testing.T) {
	h, rt, _, id, gs := codeArtsHarness(t)
	mux := registryTestMux(h.Handler)
	raw, _ := json.Marshal(map[string]any{"enabled": false, "groups": []string{}, "label": strings.Repeat("x", 513)})
	w := codeArtsRequest(mux, "PATCH", "/admin/accounts/codearts/"+id, testAPIKey, string(raw))
	if w.Code != 400 {
		t.Fatalf("invalid patch=%d %s", w.Code, w.Body.String())
	}
	a, err := rt.Get(context.Background(), id)
	if err != nil || !a.Enabled || len(gs.SnapshotAccountGroups()[id]) != 1 {
		t.Fatal("invalid metadata patch partially changed account")
	}
	h.cfg.Pool = pool.New("")
	h.cfg.Pool.Add(&auth.Auth{UID: "wb-label", Nickname: "unchanged"})
	w = codeArtsRequest(mux, "PATCH", "/admin/accounts/workbuddy/wb-label", testAPIKey, `{"label":"new","enabled":false}`)
	if w.Code != 400 || h.cfg.Pool.IsDisabled("wb-label") || h.cfg.Pool.AuthByUID("wb-label").Snapshot().Nickname != "unchanged" {
		t.Fatal("unsupported WB patch mutated state")
	}
}

func TestAccountReferenceBatchAppendGroupsSupportsBothModeNames(t *testing.T) {
	for _, mode := range []string{"append", "add"} {
		t.Run(mode, func(t *testing.T) {
			h, rt, _, id, gs := codeArtsHarness(t)
			h.cfg.Pool = pool.New("")
			h.cfg.Pool.Add(&auth.Auth{UID: "wb-append", ExpiresAt: 9999999999})
			if err := gs.CreateWithRegion("extra", groups.RegionCN); err != nil {
				t.Fatal(err)
			}
			if err := gs.SetAccountGroups("wb-append", []string{"huawei"}); err != nil {
				t.Fatal(err)
			}
			refs := []accountReference{{provider.WorkBuddy, "wb-append"}, {provider.CodeArts, id}}
			raw, _ := json.Marshal(accountBatchRequest{Accounts: &refs, Action: "groups", Mode: mode, Groups: []string{"extra"}})
			w := codeArtsRequest(registryTestMux(h.Handler), "POST", "/admin/accounts/batch", testAPIKey, string(raw))
			var body struct {
				Results []accountBatchRow `json:"results"`
				Stop    bool              `json:"stop"`
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Results) != len(refs) || body.Stop {
				t.Fatalf("append=%d %s", w.Code, w.Body.String())
			}
			for i, ref := range refs {
				if body.Results[i].Status != "success" || !slices.Equal(gs.SnapshotAccountGroups()[ref.AccountID], []string{"extra", "huawei"}) {
					t.Fatalf("append lost provider membership: %s", w.Body.String())
				}
			}
			account, err := rt.Get(context.Background(), id)
			if err != nil || account.Enabled || h.cfg.Pool.IsDisabled("wb-append") {
				t.Fatal("append changed provider-specific enablement rules")
			}
		})
	}
}

func TestAccountReferenceBatchRemoveLastGroupPreservesProviderSemantics(t *testing.T) {
	h, rt, _, id, gs := codeArtsHarness(t)
	h.cfg.Pool = pool.New("")
	for _, uid := range []string{"wb-composite", "wb-legacy"} {
		h.cfg.Pool.Add(&auth.Auth{UID: uid, ExpiresAt: 9999999999})
		if err := gs.SetAccountGroups(uid, []string{"huawei"}); err != nil {
			t.Fatal(err)
		}
	}
	refs := []accountReference{{provider.WorkBuddy, "wb-composite"}, {provider.CodeArts, id}}
	raw, _ := json.Marshal(accountBatchRequest{Accounts: &refs, Action: "groups", Mode: "remove", Groups: []string{"huawei"}})
	mux := registryTestMux(h.Handler)
	w := codeArtsRequest(mux, "POST", "/admin/accounts/batch", testAPIKey, string(raw))
	var body struct {
		Results []accountBatchRow `json:"results"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Results) != 2 || body.Results[0].Status != "success" || body.Results[1].Status != "success" {
		t.Fatalf("remove=%d %s", w.Code, w.Body.String())
	}
	legacy, _ := json.Marshal(accountBatchRequest{UIDs: []string{"wb-legacy"}, Action: "groups", Mode: "remove", Groups: []string{"huawei"}})
	w = codeArtsRequest(mux, "POST", "/admin/accounts/batch", testAPIKey, string(legacy))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"success"`) {
		t.Fatalf("legacy remove=%d %s", w.Code, w.Body.String())
	}
	memberships := gs.SnapshotAccountGroups()
	for _, uid := range []string{"wb-composite", "wb-legacy"} {
		if !slices.Equal(memberships[uid], []string{groups.DefaultGroup}) || !gs.AccountsInGroup(groups.DefaultGroup)[uid] || h.cfg.Pool.IsDisabled(uid) {
			t.Fatalf("WorkBuddy lost default admission: %s %v", uid, memberships[uid])
		}
	}
	if names, exists := memberships[id]; !exists || len(names) != 0 || gs.AccountsInGroup(groups.DefaultGroup)[id] {
		t.Fatalf("CodeArts gained implicit default membership: %v", names)
	}
	account, err := rt.Get(context.Background(), id)
	if err != nil || account.Enabled {
		t.Fatal("CodeArts reassignment must leave the account disabled")
	}
}

func TestAccountReferenceBatchRemoveLastGroupRejectsIncompatibleDefault(t *testing.T) {
	h, _, _ := newGroupTestHandler(t)
	if err := h.cfg.Groups.SetGroupRegion(groups.DefaultGroup, groups.RegionCN); err != nil {
		t.Fatal(err)
	}
	if err := h.cfg.Groups.CreateWithRegion("global", groups.RegionGlobal); err != nil {
		t.Fatal(err)
	}
	h.cfg.Pool.Add(&auth.Auth{UID: "wb-global", Domain: "www.workbuddy.ai", ExpiresAt: 9999999999})
	if err := h.cfg.Groups.SetAccountGroups("wb-global", []string{"global"}); err != nil {
		t.Fatal(err)
	}
	refs := []accountReference{{provider.WorkBuddy, "wb-global"}}
	w := transferRequest(t, h, "/admin/accounts/batch", accountBatchRequest{Accounts: &refs, Action: "groups", Mode: "remove", Groups: []string{"global"}})
	var body struct {
		Results []accountBatchRow `json:"results"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Results) != 1 || body.Results[0].Status != "failed" {
		t.Fatalf("incompatible fallback=%d %s", w.Code, w.Body.String())
	}
	if !slices.Equal(h.cfg.Groups.SnapshotAccountGroups()["wb-global"], []string{"global"}) || h.cfg.Groups.AccountsInGroup(groups.DefaultGroup)["wb-global"] {
		t.Fatal("incompatible fallback changed membership")
	}
}

func TestAccountReferenceBatchStorageStopKeepsCompleteReceipts(t *testing.T) {
	h, _, _ := newGroupTestHandler(t)
	refs := []accountReference{{provider.WorkBuddy, "u1"}, {provider.CodeArts, "ca-unavailable"}, {provider.WorkBuddy, "u2"}}
	w := transferRequest(t, h, "/admin/accounts/batch", accountBatchRequest{Accounts: &refs, Action: "disable"})
	var body struct {
		Results []accountBatchRow `json:"results"`
		Stop    bool              `json:"stop"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Results) != len(refs) || !body.Stop {
		t.Fatalf("storage stop=%d %s", w.Code, w.Body.String())
	}
	for i, status := range []string{"success", "failed", "skipped"} {
		if body.Results[i].Provider != refs[i].Provider || body.Results[i].AccountID != refs[i].AccountID || body.Results[i].Status != status {
			t.Fatalf("incomplete receipt: %s", w.Body.String())
		}
	}
	if body.Results[1].Code != "account_store_unavailable" || body.Results[2].Code != "batch_stopped" || !body.Results[2].Retryable {
		t.Fatalf("lost stop details: %s", w.Body.String())
	}
	if !h.cfg.Pool.IsDisabled("u1") || h.cfg.Pool.IsDisabled("u2") {
		t.Fatal("stop receipts disagree with applied state")
	}
}

func TestAccountReferenceBatchWorkBuddyClearCooldownMatchesLegacy(t *testing.T) {
	for _, selection := range []string{"legacy", "composite"} {
		for _, state := range []string{"enabled", "disabled"} {
			t.Run(selection+"/"+state, func(t *testing.T) {
				h, _, _ := newGroupTestHandler(t)
				p := h.cfg.Pool
				p.SetBreaker(1, time.Hour, time.Hour)
				p.Cooldown("u1", pool.CoolHard, time.Hour, "synthetic cooling")
				p.CooldownModel("u1", "fixture-model", time.Hour, "synthetic model cooling")
				if _, ok := p.BeginAuthRecovery(p.AuthByUID("u1"), time.Hour); !ok {
					t.Fatal("failed to arrange authentication isolation")
				}
				if state == "disabled" {
					p.Disable("u1", "manual fixture")
				}
				before, _ := p.Status("u1")
				if before.BreakerUntil.IsZero() || before.AuthUntil.IsZero() || len(before.ModelCooldowns) == 0 {
					t.Fatal("cooldown fixture did not cover legacy recovery state")
				}
				req := accountBatchRequest{UIDs: []string{"u1"}, Action: "clear-cooldown"}
				if selection == "composite" {
					refs := []accountReference{{provider.WorkBuddy, "u1"}}
					req.UIDs, req.Accounts = nil, &refs
				}
				w := transferRequest(t, h, "/admin/accounts/batch", req)
				if w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"success"`) {
					t.Fatalf("clear=%d %s", w.Code, w.Body.String())
				}
				after, _ := p.Status("u1")
				if after.Cooling || !after.Until.IsZero() || !after.BreakerUntil.IsZero() || after.BreakerFails != 0 || !after.AuthUntil.IsZero() || len(after.ModelCooldowns) != 0 || after.Disabled != (state == "disabled") {
					t.Fatalf("legacy recovery state not preserved: %+v", after)
				}
				if selection == "composite" && !strings.Contains(w.Body.String(), "冷却与熔断已清除") {
					t.Fatal("receipt does not describe WorkBuddy recovery")
				}
			})
		}
	}
}
