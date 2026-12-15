package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"workbuddy2api/internal/device"
)

const credentialPreservationUID = "synthetic-preservation-uid"

func TestCredentialPreservationRefreshRetainsFieldsAndShape(t *testing.T) {
	for _, shape := range []string{"nested", "flat", "flat_account_null", "flat_account_shadow"} {
		t.Run(shape, func(t *testing.T) {
			original := credentialPreservationFixture(t, shape)
			path := filepath.Join(t.TempDir(), "workbuddy-synthetic.json")
			credentialPreservationWrite(t, path, original)
			a := sharedAuthFixture(t, path)
			deviceBefore := a.Snapshot()
			a.ApplyRefresh("FAKE-ROTATED-ACCESS", "FAKE-ROTATED-REFRESH", "api.codebuddy.cn", 2_000_000_000)
			if err := a.SaveAtomic(); err != nil {
				t.Fatal(err)
			}
			expected := credentialPreservationObject(t, original)
			credentialPreservationSetRefresh(t, expected, shape)
			credentialPreservationAssertDocument(t, path, expected)
			reloaded := sharedAuthFixture(t, path).Snapshot()
			if reloaded.UID != credentialPreservationUID || !reloaded.ImportDisabled ||
				reloaded.DeviceID != deviceBefore.DeviceID || reloaded.DeviceProfile != deviceBefore.DeviceProfile {
				t.Fatal("save changed authoritative identity, import quarantine, or the device profile")
			}
		})
	}
}

func TestCredentialPreservationSaveMergesLatestDiskExtensions(t *testing.T) {
	for _, shape := range []string{"nested", "flat", "flat_account_null", "flat_account_shadow"} {
		t.Run(shape, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "workbuddy-synthetic.json")
			original := credentialPreservationFixture(t, shape)
			credentialPreservationWrite(t, path, original)
			stale := sharedAuthFixture(t, path)
			latest := credentialPreservationObject(t, original)
			credentialPreservationAddLatestExtensions(t, latest, shape)
			credentialPreservationWrite(t, path, credentialPreservationMarshal(t, latest))
			stale.ApplyRefresh("FAKE-ROTATED-ACCESS", "FAKE-ROTATED-REFRESH", "api.codebuddy.cn", 2_000_000_000)
			stale.ImportDisabled = false
			if err := stale.SaveAtomic(); err != nil {
				t.Fatal(err)
			}
			credentialPreservationSetRefresh(t, latest, shape)
			credentialPreservationAssertDocument(t, path, latest)
		})
	}
}

func TestCredentialPreservationOptionalMetadataKeepsUnknownJSONShapes(t *testing.T) {
	for _, shape := range []string{"nested", "flat"} {
		t.Run(shape, func(t *testing.T) {
			doc := credentialPreservationObject(t, credentialPreservationFixture(t, shape))
			tokens, account := doc, doc
			if shape == "nested" {
				tokens = credentialPreservationObject(t, doc["auth"])
				account = credentialPreservationObject(t, doc["account"])
			}
			tokens["tokenType"] = json.RawMessage(`{"future":"synthetic-token-type","large":9007199254741021}`)
			account["type"] = json.RawMessage("null")
			account["oneidAccountId"] = json.RawMessage("9007199254741023")
			account["idp"] = json.RawMessage(`{"synthetic":true}`)
			account["departmentFullName"] = json.RawMessage(`["synthetic",null]`)
			if shape == "nested" {
				doc["auth"], doc["account"] = credentialPreservationMarshal(t, tokens), credentialPreservationMarshal(t, account)
			}
			path := filepath.Join(t.TempDir(), "workbuddy-synthetic.json")
			credentialPreservationWrite(t, path, credentialPreservationMarshal(t, doc))
			a := sharedAuthFixture(t, path)
			a.ApplyRefresh("FAKE-ROTATED-ACCESS", "FAKE-ROTATED-REFRESH", "api.codebuddy.cn", 2_000_000_000)
			if err := a.SaveAtomic(); err != nil {
				t.Fatal(err)
			}
			credentialPreservationSetRefresh(t, doc, shape)
			credentialPreservationAssertDocument(t, path, doc)
		})
	}
}

func TestCredentialPreservationOptionalStringsCanBeCleared(t *testing.T) {
	for _, shape := range []string{"nested", "flat"} {
		for _, mode := range []string{"serial", "shared"} {
			t.Run(shape+"/"+mode, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "workbuddy-synthetic.json")
				doc := credentialPreservationObject(t, credentialPreservationFixture(t, shape))
				credentialPreservationWrite(t, path, credentialPreservationMarshal(t, doc))
				a := sharedAuthFixture(t, path)
				if mode == "shared" {
					restore := SetSharedAuthority(&credentialAuthorityFixture{})
					defer restore()
				}
				a.Authority = Authority{}
				a.ApplyRefresh("FAKE-ROTATED-ACCESS", "FAKE-ROTATED-REFRESH", "api.codebuddy.cn", 2_000_000_000)
				if err := a.SaveAtomic(); err != nil {
					t.Fatal(err)
				}
				credentialPreservationSetRefresh(t, doc, shape)
				tokens, account := doc, doc
				if shape == "nested" {
					tokens = credentialPreservationObject(t, doc["auth"])
					account = credentialPreservationObject(t, doc["account"])
				}
				tokens["tokenType"] = json.RawMessage(`""`)
				for _, key := range []string{"type", "oneidAccountId", "idp", "departmentFullName"} {
					account[key] = json.RawMessage(`""`)
				}
				if shape == "nested" {
					doc["auth"], doc["account"] = credentialPreservationMarshal(t, tokens), credentialPreservationMarshal(t, account)
				}
				credentialPreservationAssertDocument(t, path, doc)
				if reloaded := sharedAuthFixture(t, path); reloaded.Snapshot().Authority != a.Snapshot().Authority {
					t.Fatal("cleared optional strings disagree between memory and disk")
				}
				// In shared mode this also catches a digest committed for the
				// cleared snapshot while stale strings remained on disk.
				if err := a.SaveAtomic(); err != nil {
					t.Fatalf("second save rejected its own persisted metadata: %v", err)
				}
				credentialPreservationAssertDocument(t, path, doc)
			})
		}
	}
}

func TestCredentialPreservationSharedSaveAtomicRetainsExtensions(t *testing.T) {
	for _, shape := range []string{"nested", "flat", "flat_account_null", "flat_account_shadow"} {
		t.Run(shape, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "workbuddy-synthetic.json")
			original := credentialPreservationFixture(t, shape)
			credentialPreservationWrite(t, path, original)
			a := sharedAuthFixture(t, path)
			latest := credentialPreservationObject(t, original)
			credentialPreservationAddLatestExtensions(t, latest, shape)
			credentialPreservationWrite(t, path, credentialPreservationMarshal(t, latest))
			restore := SetSharedAuthority(&credentialAuthorityFixture{})
			defer restore()
			a.ApplyRefresh("FAKE-ROTATED-ACCESS", "FAKE-ROTATED-REFRESH", "api.codebuddy.cn", 2_000_000_000)
			if err := a.SaveAtomic(); err != nil {
				t.Fatal(err)
			}
			credentialPreservationSetRefresh(t, latest, shape)
			credentialPreservationAssertDocument(t, path, latest)
			reloaded := sharedAuthFixture(t, path).Snapshot()
			current := a.Snapshot()
			if reloaded.AccessToken != current.AccessToken || reloaded.RefreshToken != current.RefreshToken ||
				reloaded.ExpiresAt != current.ExpiresAt || reloaded.Domain != current.Domain {
				t.Fatal("shared SaveAtomic did not durably install refreshed credentials")
			}
		})
	}
}

func TestCredentialPreservationSharedRefreshKeepsConcurrentExtensions(t *testing.T) {
	for _, shape := range []string{"nested", "flat", "flat_account_shadow"} {
		t.Run(shape, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "workbuddy-synthetic.json")
			original := credentialPreservationFixture(t, shape)
			credentialPreservationWrite(t, path, original)
			a, staleWaiter := sharedAuthFixture(t, path), sharedAuthFixture(t, path)
			restore := SetSharedAuthority(&credentialAuthorityFixture{})
			defer restore()
			expected := credentialPreservationObject(t, original)
			calls := 0
			enabled, err := a.RefreshShared(context.Background(), func(current Credentials) (Credentials, error) {
				calls++
				// A writer updates only extensions while this refresh is in
				// progress. The credential digest and authoritative UID stay put.
				credentialPreservationAddLatestExtensions(t, expected, shape)
				credentialPreservationWrite(t, path, credentialPreservationMarshal(t, expected))
				current.AccessToken = "FAKE-ROTATED-ACCESS"
				current.RefreshToken = "FAKE-ROTATED-REFRESH"
				current.Domain = "api.codebuddy.cn"
				current.ExpiresAt = 2_000_000_000
				return current, nil
			})
			if !enabled || err != nil || calls != 1 {
				t.Fatalf("shared refresh: enabled=%t calls=%d error=%v", enabled, calls, err)
			}
			credentialPreservationSetRefresh(t, expected, shape)
			credentialPreservationAssertDocument(t, path, expected)
			enabled, err = staleWaiter.RefreshShared(context.Background(), func(current Credentials) (Credentials, error) {
				calls++
				return current, nil
			})
			if !enabled || err != nil || calls != 1 || staleWaiter.Snapshot().AccessToken != "FAKE-ROTATED-ACCESS" {
				t.Fatalf("stale waiter did not reuse durable credentials: enabled=%t calls=%d error=%v", enabled, calls, err)
			}
			credentialPreservationAssertDocument(t, path, expected)
		})
	}
}

func TestCredentialPreservationNewCredentialKeepsNestedSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workbuddy-synthetic-new.json")
	a := &Auth{
		UID: credentialPreservationUID, AccessToken: "FAKE-NEW-ACCESS", RefreshToken: "FAKE-NEW-REFRESH",
		ExpiresAt: 2_000_000_000, Domain: "www.codebuddy.cn", EnterpriseID: "synthetic-enterprise",
		Nickname: "Synthetic new credential", FilePath: path,
	}
	if err := a.SaveAtomic(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	doc := credentialPreservationObject(t, raw)
	if doc["auth"] == nil || doc["account"] == nil || doc["accessToken"] != nil || doc["uid"] != nil {
		t.Fatal("new credentials no longer use the existing nested schema")
	}
	reloaded := sharedAuthFixture(t, path).Snapshot()
	if reloaded.UID != a.UID || reloaded.AccessToken != a.AccessToken || reloaded.RefreshToken != a.RefreshToken ||
		reloaded.ExpiresAt != a.ExpiresAt || reloaded.EnterpriseID != a.EnterpriseID {
		t.Fatal("new nested credential failed its normal round trip")
	}
}

func TestCredentialPreservationRefusesInvalidOrForeignDiskDocument(t *testing.T) {
	for _, shape := range []string{"nested", "flat"} {
		for _, replacement := range []string{"malformed", "null", "different_uid"} {
			t.Run(shape+"/"+replacement, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "workbuddy-synthetic.json")
				original := credentialPreservationFixture(t, shape)
				credentialPreservationWrite(t, path, original)
				stale := sharedAuthFixture(t, path)
				target := []byte(`{"broken":`)
				switch replacement {
				case "null":
					target = []byte("null")
				case "different_uid":
					target = bytes.ReplaceAll(original, []byte(credentialPreservationUID), []byte("synthetic-different-uid"))
				}
				credentialPreservationWrite(t, path, target)
				stale.ApplyRefresh("FAKE-ROTATED-ACCESS", "FAKE-ROTATED-REFRESH", "", 2_000_000_000)
				if err := stale.SaveAtomic(); err == nil {
					t.Fatal("save overwrote an invalid or different-account document")
				}
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(after, target) {
					t.Fatalf("rejected save changed the existing file: error=%v", err)
				}
			})
		}
	}
}

func credentialPreservationFixture(t *testing.T, shape string) []byte {
	t.Helper()
	id := strings.Repeat("a", 36)
	profile, err := device.MacProfileForIdentity(id)
	if err != nil {
		t.Fatal(err)
	}
	profileDoc := credentialPreservationObject(t, credentialPreservationMarshal(t, profile))
	profileDoc["future_device_extension"] = json.RawMessage(`{"counter":9007199254740993,"enabled":true}`)
	doc := map[string]json.RawMessage{
		"_import_disabled":  json.RawMessage("true"),
		"_device_identity":  credentialPreservationMarshal(t, id),
		"_device_profile":   credentialPreservationMarshal(t, profileDoc),
		"phone":             credentialPreservationMarshal(t, "NOT-A-PHONE-SYNTHETIC"),
		"cookie":            credentialPreservationMarshal(t, "FAKE-COOKIE-NOT-A-SESSION"),
		"link":              credentialPreservationMarshal(t, "https://example.invalid/synthetic-gift"),
		"gift_info":         json.RawMessage(`{"gift_id":9007199254740993,"huge":123456789012345678901234567890,"items":[null,false,{"label":"synthetic"}]}`),
		"unknown_top_level": json.RawMessage(`{"keep_null":null,"keep_array":[1,"two",false],"keep_empty":{}}`),
	}
	tokens := map[string]json.RawMessage{
		"accessToken":    credentialPreservationMarshal(t, "FAKE-ORIGINAL-ACCESS"),
		"refreshToken":   credentialPreservationMarshal(t, "FAKE-ORIGINAL-REFRESH"),
		"expiresAt":      json.RawMessage("1893456000000"),
		"domain":         credentialPreservationMarshal(t, "www.codebuddy.cn"),
		"tokenType":      credentialPreservationMarshal(t, "synthetic-token-type"),
		"realm":          credentialPreservationMarshal(t, "synthetic-realm"),
		"auth_extension": json.RawMessage(`{"unknown":true,"large":9007199254740995}`),
	}
	account := map[string]json.RawMessage{
		"uid":                credentialPreservationMarshal(t, credentialPreservationUID),
		"enterpriseId":       credentialPreservationMarshal(t, "synthetic-enterprise"),
		"nickname":           credentialPreservationMarshal(t, "Synthetic credential"),
		"type":               credentialPreservationMarshal(t, "synthetic-account-type"),
		"oneidAccountId":     credentialPreservationMarshal(t, "synthetic-oneid"),
		"idp":                credentialPreservationMarshal(t, "synthetic-idp"),
		"departmentFullName": credentialPreservationMarshal(t, "Synthetic department"),
		"account_extension":  json.RawMessage(`{"unknown":[true,null],"large":9007199254740997}`),
	}
	if shape == "nested" {
		doc["auth"], doc["account"] = credentialPreservationMarshal(t, tokens), credentialPreservationMarshal(t, account)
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
			doc["account"] = json.RawMessage(`{"uid":"synthetic-shadow-uid","nickname":"Synthetic shadow metadata","nested":{"large":9007199254740999}}`)
		}
	}
	return credentialPreservationMarshal(t, doc)
}

func credentialPreservationSetRefresh(t *testing.T, doc map[string]json.RawMessage, shape string) {
	t.Helper()
	tokens := doc
	if shape == "nested" {
		tokens = credentialPreservationObject(t, doc["auth"])
	}
	tokens["accessToken"] = credentialPreservationMarshal(t, "FAKE-ROTATED-ACCESS")
	tokens["refreshToken"] = credentialPreservationMarshal(t, "FAKE-ROTATED-REFRESH")
	tokens["expiresAt"] = json.RawMessage("2000000000")
	tokens["domain"] = credentialPreservationMarshal(t, "api.codebuddy.cn")
	if shape == "nested" {
		doc["auth"] = credentialPreservationMarshal(t, tokens)
	}
}

func credentialPreservationAddLatestExtensions(t *testing.T, doc map[string]json.RawMessage, shape string) {
	t.Helper()
	doc["phone"] = credentialPreservationMarshal(t, "NOT-A-PHONE-LATEST-SYNTHETIC")
	doc["added_after_load"] = json.RawMessage(`{"revision":9007199254741001,"latest":true}`)
	gift := credentialPreservationObject(t, doc["gift_info"])
	gift["added_after_load"] = json.RawMessage(`["synthetic",9007199254741003]`)
	doc["gift_info"] = credentialPreservationMarshal(t, gift)
	profile := credentialPreservationObject(t, doc["_device_profile"])
	profile["future_device_extension"] = json.RawMessage(`{"counter":9007199254741005,"enabled":false}`)
	profile["new_device_extension"] = json.RawMessage(`{"keep":"latest synthetic device metadata"}`)
	doc["_device_profile"] = credentialPreservationMarshal(t, profile)
	if shape == "nested" {
		for _, key := range []string{"auth", "account"} {
			part := credentialPreservationObject(t, doc[key])
			part["late_extension"] = json.RawMessage(`{"keep":true,"number":9007199254741007}`)
			doc[key] = credentialPreservationMarshal(t, part)
		}
	}
}

func credentialPreservationAssertDocument(t *testing.T, path string, expected map[string]json.RawMessage) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	gotDecoder := json.NewDecoder(bytes.NewReader(raw))
	gotDecoder.UseNumber()
	wantDecoder := json.NewDecoder(bytes.NewReader(credentialPreservationMarshal(t, expected)))
	wantDecoder.UseNumber()
	if err := gotDecoder.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if err := wantDecoder.Decode(&want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("credential fields, JSON shape, or number precision changed:\n got: %s\nwant: %s",
			raw, credentialPreservationMarshal(t, expected))
	}
}

func credentialPreservationObject(t *testing.T, raw []byte) map[string]json.RawMessage {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		t.Fatalf("invalid synthetic object: %v", err)
	}
	return doc
}

func credentialPreservationMarshal(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func credentialPreservationWrite(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
