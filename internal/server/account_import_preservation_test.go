package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/device"
)

func TestAccountImportPreservationSurvivesRefreshAndSave(t *testing.T) {
	for _, shape := range []string{"nested", "flat", "flat_account_null", "flat_account_shadow"} {
		t.Run(shape, func(t *testing.T) {
			h, _ := testTransferHandler(t)
			upstreamCalls := 0
			h.cfg.Upstream = newFakeUpstream(t, func(string) (int, string, bool) {
				upstreamCalls++
				return http.StatusServiceUnavailable, `{"error":"synthetic upstream must not be called"}`, false
			})
			original := accountImportPreservationFixture(t, shape)
			const uid = "synthetic-import-preservation-uid"
			w := transferRequest(t, h, "/admin/accounts/import", accountImportRequest{
				Credential: original, UIDs: []string{uid},
			})
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"success":1`) {
				t.Fatalf("synthetic import failed: status=%d body=%s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "FAKE-IMPORT-ACCESS") || strings.Contains(w.Body.String(), "FAKE-IMPORT-REFRESH") {
				t.Fatal("import response exposed synthetic credential contents")
			}
			a := h.cfg.Pool.AuthByUID(uid)
			if a == nil || a.Snapshot().UID != uid || !a.ImportDisabled || !h.cfg.Pool.IsDisabled(uid) {
				t.Fatal("import selected shadow account metadata or lost quarantine")
			}
			expected := accountImportPreservationObject(t, original)
			expected["_import_disabled"] = json.RawMessage("true")
			accountImportPreservationAssertDocument(t, a.FilePath, expected)
			deviceBefore := a.Snapshot()
			a.ApplyRefresh("FAKE-IMPORT-ROTATED-ACCESS", "FAKE-IMPORT-ROTATED-REFRESH", "api.codebuddy.cn", 2_000_000_000)
			if err := a.SaveAtomic(); err != nil {
				t.Fatal(err)
			}
			tokens := expected
			if shape == "nested" {
				tokens = accountImportPreservationObject(t, expected["auth"])
			}
			tokens["accessToken"] = accountImportPreservationMarshal(t, "FAKE-IMPORT-ROTATED-ACCESS")
			tokens["refreshToken"] = accountImportPreservationMarshal(t, "FAKE-IMPORT-ROTATED-REFRESH")
			tokens["expiresAt"] = json.RawMessage("2000000000")
			tokens["domain"] = accountImportPreservationMarshal(t, "api.codebuddy.cn")
			if shape == "nested" {
				expected["auth"] = accountImportPreservationMarshal(t, tokens)
			}
			accountImportPreservationAssertDocument(t, a.FilePath, expected)
			loaded, err := auth.LoadDir(h.cfg.AuthDir, auth.RegionAll)
			if err != nil || len(loaded) != 1 {
				t.Fatalf("reload imported credential: count=%d error=%v", len(loaded), err)
			}
			after := loaded[0].Snapshot()
			if after.UID != uid || after.AccessToken != "FAKE-IMPORT-ROTATED-ACCESS" ||
				after.RefreshToken != "FAKE-IMPORT-ROTATED-REFRESH" || after.ExpiresAt != 2_000_000_000 ||
				!after.ImportDisabled || after.DeviceID != deviceBefore.DeviceID || after.DeviceProfile != deviceBefore.DeviceProfile ||
				!h.cfg.Pool.IsDisabled(uid) {
				t.Fatal("refresh failed to update credentials or changed identity, device, or quarantine")
			}
			if upstreamCalls != 0 {
				t.Fatalf("import/save unexpectedly called upstream: calls=%d", upstreamCalls)
			}
		})
	}
}

func accountImportPreservationFixture(t *testing.T, shape string) json.RawMessage {
	t.Helper()
	id := strings.Repeat("b", 36)
	profile, err := device.MacProfileForIdentity(id)
	if err != nil {
		t.Fatal(err)
	}
	profileDoc := accountImportPreservationObject(t, accountImportPreservationMarshal(t, profile))
	profileDoc["synthetic_future_extension"] = json.RawMessage(`{"large":9007199254741011,"flags":[true,null]}`)
	doc := map[string]json.RawMessage{
		"_import_disabled": json.RawMessage("false"),
		"_device_identity": accountImportPreservationMarshal(t, id),
		"_device_profile":  accountImportPreservationMarshal(t, profileDoc),
		"phone":            accountImportPreservationMarshal(t, "NOT-A-PHONE-IMPORT-FIXTURE"),
		"cookie":           accountImportPreservationMarshal(t, "FAKE-COOKIE-NOT-A-SESSION"),
		"link":             accountImportPreservationMarshal(t, "https://example.invalid/synthetic-import"),
		"gift_info":        json.RawMessage(`{"id":9007199254741013,"large":123456789012345678901234567891,"nested":{"keep_null":null,"items":[false,"synthetic"]}}`),
		"provider_extra":   json.RawMessage(`{"keep_empty":{},"keep_array":[],"keep_bool":false}`),
	}
	tokens := map[string]json.RawMessage{
		"accessToken":  accountImportPreservationMarshal(t, "FAKE-IMPORT-ACCESS"),
		"refreshToken": accountImportPreservationMarshal(t, "FAKE-IMPORT-REFRESH"),
		"expiresAt":    json.RawMessage("1893456000000"),
		"domain":       accountImportPreservationMarshal(t, "www.codebuddy.cn"),
		"tokenType":    accountImportPreservationMarshal(t, "synthetic-token-type"),
		"realm":        accountImportPreservationMarshal(t, "synthetic-import-realm"),
		"auth_unknown": json.RawMessage(`{"large":9007199254741015,"keep":"synthetic auth extension"}`),
	}
	account := map[string]json.RawMessage{
		"uid":                accountImportPreservationMarshal(t, "synthetic-import-preservation-uid"),
		"enterpriseId":       accountImportPreservationMarshal(t, "synthetic-import-enterprise"),
		"nickname":           accountImportPreservationMarshal(t, "Synthetic imported account"),
		"type":               accountImportPreservationMarshal(t, "synthetic-account-type"),
		"oneidAccountId":     accountImportPreservationMarshal(t, "synthetic-import-oneid"),
		"idp":                accountImportPreservationMarshal(t, "synthetic-import-idp"),
		"departmentFullName": accountImportPreservationMarshal(t, "Synthetic import department"),
		"account_unknown":    json.RawMessage(`{"large":9007199254741017,"keep":"synthetic account extension"}`),
	}
	if shape == "nested" {
		doc["auth"], doc["account"] = accountImportPreservationMarshal(t, tokens), accountImportPreservationMarshal(t, account)
	} else {
		for key, value := range tokens {
			doc[key] = value
		}
		for key, value := range account {
			doc[key] = value
		}
		switch shape {
		case "flat_account_null":
			doc["account"] = json.RawMessage("null")
		case "flat_account_shadow":
			doc["account"] = json.RawMessage(`{"uid":"synthetic-import-shadow-uid","nickname":"Synthetic shadow","keep":{"large":9007199254741019}}`)
		}
	}
	return accountImportPreservationMarshal(t, doc)
}

func accountImportPreservationAssertDocument(t *testing.T, path string, expected map[string]json.RawMessage) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	gotDecoder := json.NewDecoder(bytes.NewReader(raw))
	gotDecoder.UseNumber()
	wantDecoder := json.NewDecoder(bytes.NewReader(accountImportPreservationMarshal(t, expected)))
	wantDecoder.UseNumber()
	if err := gotDecoder.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if err := wantDecoder.Decode(&want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("imported field, shape, or integer precision lost:\n got: %s\nwant: %s",
			raw, accountImportPreservationMarshal(t, expected))
	}
}

func accountImportPreservationObject(t *testing.T, raw []byte) map[string]json.RawMessage {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		t.Fatalf("invalid synthetic object: %v", err)
	}
	return doc
}

func accountImportPreservationMarshal(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
