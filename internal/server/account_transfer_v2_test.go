package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/provider"
)

func TestMetadataV2ExportPreviewAndImportAreSecretFreeAndDisabled(t *testing.T) {
	h, rt, p, id, gs := codeArtsHarness(t)
	mux := registryTestMux(h.Handler)
	before := p.seq.Load()
	raw, _ := json.Marshal(map[string]any{"accounts": []accountReference{{provider.CodeArts, id}}})
	exported := codeArtsRequest(mux, "POST", "/admin/accounts/export/v2", testAPIKey, string(raw))
	if exported.Code != 200 || exported.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("export=%d %s", exported.Code, exported.Body.String())
	}
	for _, private := range []string{"SYNTHETIC_", "credential_ref", "refresh_token", "security_token", "private_jwk", "subject", "tenant"} {
		if strings.Contains(exported.Body.String(), private) {
			t.Fatalf("export leaked %s", private)
		}
	}
	var document accountMetadataDocument
	if json.Unmarshal(exported.Body.Bytes(), &document) != nil || document.Version != 2 || len(document.Accounts) != 1 {
		t.Fatal("invalid exported metadata")
	}
	// Source IDs are provenance, not target IDs or authentication facts.
	document.Accounts[0].SourceAccountID = "ca_other_machine_source"
	request, _ := json.Marshal(accountMetadataRequest{Document: document})
	listed, err := rt.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	count := len(listed)
	preview := codeArtsRequest(mux, "POST", "/admin/accounts/import/preview/v2", testAPIKey, string(request))
	if preview.Code != 200 || !strings.Contains(preview.Body.String(), `"requires_authorization":true`) || !strings.Contains(preview.Body.String(), `"status":"ready"`) {
		t.Fatalf("preview=%d %s", preview.Code, preview.Body.String())
	}
	listed, err = rt.List(context.Background())
	if err != nil || len(listed) != count || p.seq.Load() != before {
		t.Fatal("preview changed state or called login")
	}
	apply := codeArtsRequest(mux, "POST", "/admin/accounts/import/v2", testAPIKey, string(request))
	var result struct {
		Results []accountMetadataReceipt `json:"results"`
	}
	if apply.Code != 200 || json.Unmarshal(apply.Body.Bytes(), &result) != nil || len(result.Results) != 1 || result.Results[0].Status != "success" {
		t.Fatalf("import=%d %s", apply.Code, apply.Body.String())
	}
	target := result.Results[0].AccountID
	account, err := rt.Get(context.Background(), target)
	if err != nil || target == "ca_other_machine_source" || target == id || account.Enabled || account.Subject != "" || account.State != "pending_credential" || len(account.ManualModels) != 1 || account.ManualModels[0] != "Native-Model" {
		t.Fatalf("metadata became authentication: %#v %v", account, err)
	}
	if len(gs.SnapshotAccountGroups()[target]) != 1 || p.seq.Load() != before {
		t.Fatal("metadata import lost groups or called provider")
	}
	// Retrying an identical config import reuses only the matching unverified
	// target, allowing recovery after an acknowledgement is lost.
	again := codeArtsRequest(mux, "POST", "/admin/accounts/import/v2", testAPIKey, string(request))
	var retry struct {
		Results []accountMetadataReceipt `json:"results"`
	}
	_ = json.Unmarshal(again.Body.Bytes(), &retry)
	if again.Code != 200 || len(retry.Results) != 1 || retry.Results[0].AccountID != target || retry.Results[0].Status != "success" {
		t.Fatalf("idempotent retry=%d %s", again.Code, again.Body.String())
	}
}

func TestMetadataV2RefusesAmbiguousExistingStubWithoutChangingGroups(t *testing.T) {
	h, rt, _, _, gs := codeArtsHarness(t)
	stub, err := rt.StageMetadata(context.Background(), "pending", []string{"manual"}, "ca_source_collision")
	if err != nil {
		t.Fatal(err)
	}
	if err := gs.SetAccountGroups(stub.ID, []string{"huawei"}); err != nil {
		t.Fatal(err)
	}
	h.cfg.Pool = pool.New("")
	h.cfg.Pool.Add(&auth.Auth{UID: stub.ID})
	doc := accountMetadataDocument{Format: accountTransferFormat, Version: 2, Mode: "metadata", Accounts: []accountMetadataEntry{{Provider: provider.CodeArts, SourceAccountID: "ca_source_collision", Label: "pending", Groups: []string{}, ManualModels: []string{"manual"}}}}
	raw, _ := json.Marshal(accountMetadataRequest{Document: doc})
	mux := registryTestMux(h.Handler)
	for _, path := range []string{"/admin/accounts/import/preview/v2", "/admin/accounts/import/v2"} {
		w := codeArtsRequest(mux, "POST", path, testAPIKey, string(raw))
		if w.Code != 200 || !strings.Contains(w.Body.String(), "ambiguous_account_id") {
			t.Fatalf("ambiguous metadata=%d %s", w.Code, w.Body.String())
		}
	}
	if len(gs.SnapshotAccountGroups()[stub.ID]) != 1 {
		t.Fatal("ambiguous import changed shared membership")
	}
}

func TestMetadataV2RejectsCredentialsWrongVersionAndDefaultGroup(t *testing.T) {
	h, rt, _, _, _ := codeArtsHarness(t)
	mux := registryTestMux(h.Handler)
	base := accountMetadataDocument{Format: accountTransferFormat, Version: 2, Mode: "metadata", Accounts: []accountMetadataEntry{{Provider: provider.CodeArts, SourceAccountID: "ca_untrusted_source", Groups: []string{"huawei"}, ManualModels: []string{"Native-Model"}}}}
	for _, change := range []func(*accountMetadataDocument){func(d *accountMetadataDocument) { d.Version = 1 }, func(d *accountMetadataDocument) { d.Accounts[0].Provider = provider.WorkBuddy }, func(d *accountMetadataDocument) { d.Accounts[0].SourceAccountID = "../secret" }, func(d *accountMetadataDocument) { d.Accounts = append(d.Accounts, d.Accounts[0]) }} {
		doc := base
		doc.Accounts = append([]accountMetadataEntry{}, base.Accounts...)
		change(&doc)
		raw, _ := json.Marshal(accountMetadataRequest{Document: doc})
		w := codeArtsRequest(mux, "POST", "/admin/accounts/import/v2", testAPIKey, string(raw))
		if w.Code != 400 {
			t.Fatalf("invalid doc=%d %s", w.Code, w.Body.String())
		}
	}
	raw := `{"document":{"format":"workbuddy2api-accounts","version":2,"mode":"metadata","accounts":[{"provider":"codearts","source_account_id":"ca_bad","credential":{"refresh_token":"NEVER_ACCEPT"}}]}}`
	w := codeArtsRequest(mux, "POST", "/admin/accounts/import/preview/v2", testAPIKey, raw)
	if w.Code != 400 || strings.Contains(w.Body.String(), "NEVER_ACCEPT") {
		t.Fatalf("credential-shaped doc accepted: %d %s", w.Code, w.Body.String())
	}
	base.Accounts[0].Groups = []string{"default"}
	encoded, _ := json.Marshal(accountMetadataRequest{Document: base})
	w = codeArtsRequest(mux, "POST", "/admin/accounts/import/v2", testAPIKey, string(encoded))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "invalid_codearts_groups") {
		t.Fatalf("default accepted: %d %s", w.Code, w.Body.String())
	}
	accounts, err := rt.List(context.Background())
	if err != nil || len(accounts) != 1 {
		t.Fatal("invalid document created an account")
	}
}
