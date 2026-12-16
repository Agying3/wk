package server

import (
	"encoding/json"
	"strings"
	"testing"

	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/auth"
)

func TestTransferPolicyRoundtripAndLegacy(t *testing.T) {
	source, _ := testTransferHandler(t)
	a, err := auth.Parse(testTransferDoc().Accounts[0].Credential)
	if err != nil {
		t.Fatal(err)
	}
	source.cfg.Pool.Add(a)
	st, _ := source.cfg.Pool.Status(a.UID)
	reserve := 12.0
	policy := accountpolicy.Scheduling{Weight: 7, ReserveCredits: &reserve, DisabledModels: []string{"model-one"}}
	label := "local label"
	if err := source.cfg.Pool.UpdatePolicy(a.UID, st.PolicyRevision, &policy, &label); err != nil {
		t.Fatal(err)
	}
	exported := transferRequest(t, source, "/admin/accounts/export", map[string]any{"uids": []string{a.UID}, "password": transferTestPassword})
	if exported.Code != 200 {
		t.Fatal(exported.Body.String())
	}
	var b accountTransferBundle
	if err := json.Unmarshal(exported.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if b.Version != 2 {
		t.Fatal("new policy must not be readable by v1 servers")
	}
	target, _ := testTransferHandler(t)
	result := transferRequest(t, target, "/admin/accounts/import", accountImportRequest{Bundle: b, Password: transferTestPassword, UIDs: []string{a.UID}})
	if result.Code != 200 || !strings.Contains(result.Body.String(), `"success":1`) {
		t.Fatal(result.Body.String())
	}
	got, ok := target.cfg.Pool.Status(a.UID)
	if !ok || !got.Disabled || got.Label != label || got.Scheduling.Weight != 7 || got.Scheduling.ReserveCredits == nil || *got.Scheduling.ReserveCredits != reserve || len(got.Scheduling.DisabledModels) != 1 {
		t.Fatalf("policy lost: %+v", got)
	}
	// Legacy encryption keeps its exact AAD and remains readable.
	legacy, err := sealTransfer(testTransferDoc(), transferTestPassword, accountTransferFormat)
	if err != nil {
		t.Fatal(err)
	}
	if legacy.Version != 1 {
		t.Fatal("legacy fixture is not v1")
	}
	if _, err := openAccounts(legacy, transferTestPassword); err != nil {
		t.Fatal(err)
	}
	b.Version = 1
	if _, err := openAccounts(b, transferTestPassword); err == nil {
		t.Fatal("version downgrade accepted")
	}
}

func TestTransferPolicyNormalizesAliasesBeforeImport(t *testing.T) {
	doc := testTransferDoc()
	doc.Accounts[0].Scheduling.DisabledModels = []string{" kimi-k3-1 ", "kimi-k3"}
	b, err := sealAccounts(doc, transferTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := openAccounts(b, transferTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	if ids := opened.Accounts[0].Scheduling.DisabledModels; len(ids) != 1 || ids[0] != "kimi-k3" {
		t.Fatalf("unresolved aliases: %v", ids)
	}
}

func TestTransferRejectsPendingAndExplicitEmptyGroups(t *testing.T) {
	for _, pending := range []bool{false, true} {
		h, _ := testTransferHandler(t)
		a, _ := auth.Parse(testTransferDoc().Accounts[0].Credential)
		if pending {
			if _, err := h.cfg.Pool.AddPending(a, "pending", []string{"default"}); err != nil {
				t.Fatal(err)
			}
		} else {
			h.cfg.Pool.Add(a)
			if err := h.cfg.Groups.SetAccountGroups(a.UID, []string{}); err != nil {
				t.Fatal(err)
			}
		}
		result := transferRequest(t, h, "/admin/accounts/export", map[string]any{"uids": []string{a.UID}, "password": transferTestPassword})
		if result.Code != 409 {
			t.Fatalf("unsafe export accepted: %d %s", result.Code, result.Body.String())
		}
	}
	h, _ := testTransferHandler(t)
	a, _ := auth.Parse(testTransferDoc().Accounts[0].Credential)
	if _, issue := h.resolveImportGroups(a, []string{}, accountImportRequest{GroupMode: "source"}); issue == "" {
		t.Fatal("empty groups expanded to default")
	}
}

func TestTransferRejectsDeletingAndUnavailableGroups(t *testing.T) {
	h, _ := testTransferHandler(t)
	a, _ := auth.Parse(testTransferDoc().Accounts[0].Credential)
	h.cfg.Pool.Add(a)
	if account, busy, err := h.cfg.Pool.BeginDelete(a.UID); account == nil || busy || err != nil {
		t.Fatalf("delete intent: %v %v", busy, err)
	}
	if result := transferRequest(t, h, "/admin/accounts/export", map[string]any{"uids": []string{a.UID}, "password": transferTestPassword}); result.Code != 409 {
		t.Fatalf("deleting export: %d", result.Code)
	}
	h, _ = testTransferHandler(t)
	h.cfg.Pool.Add(a)
	h.cfg.Groups.SetSharedAuthority(failedRouteAuthority{}, true)
	if result := transferRequest(t, h, "/admin/accounts/export", map[string]any{"uids": []string{a.UID}, "password": transferTestPassword}); result.Code != 503 {
		t.Fatalf("failed groups export: %d", result.Code)
	}
	b, err := sealAccounts(testTransferDoc(), transferTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	result := transferRequest(t, h, "/admin/accounts/import", accountImportRequest{Bundle: b, Password: transferTestPassword, UIDs: []string{a.UID}})
	if result.Code != 503 {
		t.Fatalf("failed groups import: %d", result.Code)
	}
}
