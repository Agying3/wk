package codearts

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func accountImportFixture(t *testing.T) map[string]any {
	t.Helper()
	jwk, err := newDPoPKey()
	if err != nil {
		t.Fatal(err)
	}
	verifier := strings.Repeat("a", 43)
	digest := sha256.Sum256([]byte(verifier))
	return map[string]any{
		"format": "agent2api-account", "provider": "codearts", "login_type": "WEB",
		"id": "source-only-reference", "name": "synthetic import",
		"access_key_id": "SYNTHETIC_AK", "secret_access_key": "SYNTHETIC_SK",
		"security_token": "SYNTHETIC_STS", "refresh_token": "SYNTHETIC_REFRESH",
		"expiration": testNow.Add(time.Hour).Format(time.RFC3339),
		"oauth_context": map[string]any{
			"dpop_key_pair": map[string]any{
				"private_key_jwk": map[string]any{"kty": jwk.Kty, "crv": jwk.Crv, "x": jwk.X, "y": jwk.Y, "d": jwk.D},
				"public_key_jwk":  map[string]any{"kty": jwk.Kty, "crv": jwk.Crv, "x": jwk.X, "y": jwk.Y},
			},
			"pkce_pair": map[string]any{"code_verifier": verifier, "code_challenge": base64.RawURLEncoding.EncodeToString(digest[:]), "code_challenge_method": "S256"},
		},
	}
}

func accountImportJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func accountImportContext(value map[string]any) map[string]any {
	return value["oauth_context"].(map[string]any)
}

func TestAccountImportAcceptsSingleAccountAndDiscardsExportedRights(t *testing.T) {
	fixture := accountImportFixture(t)
	fixture["accessToken"] = "SYNTHETIC_UNRELATED_ACCESS_TOKEN"
	fixture["enabled"] = true
	fixture["groups"] = []string{"default", "not-trusted"}
	fixture["models"] = []string{"not-trusted"}
	fixture["pluginPublic"] = map[string]any{"uid": "not-authenticated", "available": true}
	fixture["pluginState"] = map[string]any{"permissions": "not-trusted", "integer": json.Number("9007199254740993")}
	parsed, err := ParseAccountImport(accountImportJSON(t, fixture), testNow)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Label != "synthetic import" || parsed.SourceID != "source-only-reference" || parsed.Credential.SecurityToken != fixture["security_token"] || parsed.Credential.ClientID != DefaultClientID || !parsed.Credential.ExpiresAt.Equal(testNow.Add(time.Hour)) {
		t.Fatal("imported fields did not match the supported credential generation")
	}
	raw, err := json.Marshal(parsed)
	if err != nil || strings.Contains(string(raw), "SYNTHETIC_") || strings.Contains(string(raw), "not-trusted") {
		t.Fatal("parsed import JSON exposed a credential or trusted exported rights")
	}
	for _, rendered := range []string{fmt.Sprint(parsed), fmt.Sprintf("%#v", parsed)} {
		if strings.Contains(rendered, "SYNTHETIC_") || strings.Contains(rendered, parsed.Credential.DPoPPrivateJWK.D) {
			t.Fatal("import formatting exposed secrets")
		}
	}
}

func TestAccountImportAcceptsMatchingAliasesAndPluginSecretOnly(t *testing.T) {
	for _, mode := range []string{"matching", "plugin-only", "camel-refresh", "seconds", "milliseconds", "fractional", "sha256-method-alias"} {
		t.Run(mode, func(t *testing.T) {
			fixture := accountImportFixture(t)
			switch mode {
			case "matching", "plugin-only":
				secret := map[string]any{}
				for _, key := range []string{"access_key_id", "secret_access_key", "security_token", "refresh_token", "expiration", "oauth_context", "login_type"} {
					secret[key] = fixture[key]
					if mode == "plugin-only" {
						delete(fixture, key)
					}
				}
				secret["refreshToken"] = secret["refresh_token"]
				fixture["pluginSecret"] = secret
			case "camel-refresh":
				fixture["refreshToken"] = fixture["refresh_token"]
				delete(fixture, "refresh_token")
			case "seconds":
				fixture["expiresAt"] = testNow.Add(time.Hour).Unix()
			case "milliseconds":
				fixture["expiresAt"] = testNow.Add(time.Hour).UnixMilli()
				fixture["expires_at"] = fixture["expiration"]
			case "fractional":
				fixture["expiration"] = testNow.Add(time.Hour + 123456789*time.Nanosecond).Format(time.RFC3339Nano)
				fixture["expiresAt"] = testNow.Add(time.Hour).Unix()
			case "sha256-method-alias":
				accountImportContext(fixture)["pkce_pair"].(map[string]any)["code_challenge_method"] = "SHA-256"
			}
			parsed, err := ParseAccountImport(accountImportJSON(t, fixture), testNow)
			if err != nil || parsed.Credential.RefreshToken != "SYNTHETIC_REFRESH" || !parsed.Credential.ExpiresAt.Equal(testNow.Add(time.Hour)) {
				t.Fatalf("supported representation failed: %v", err)
			}
		})
	}
}

func TestAccountImportRejectsConflictingAndIncompleteGenerations(t *testing.T) {
	cases := map[string]func(map[string]any){
		"wrong-format":        func(v map[string]any) { v["format"] = "workbuddy2api-accounts" },
		"wrong-provider":      func(v map[string]any) { v["provider"] = "workbuddy" },
		"wrong-login":         func(v map[string]any) { v["login_type"] = "DEVICE" },
		"missing-secret":      func(v map[string]any) { delete(v, "secret_access_key") },
		"access-is-not-sts":   func(v map[string]any) { delete(v, "security_token"); v["accessToken"] = "SYNTHETIC_ACCESS" },
		"missing-refresh":     func(v map[string]any) { delete(v, "refresh_token") },
		"refresh-alias":       func(v map[string]any) { v["refreshToken"] = "SYNTHETIC_CONFLICT" },
		"plugin-secret":       func(v map[string]any) { v["pluginSecret"] = map[string]any{"secret_access_key": "SYNTHETIC_CONFLICT"} },
		"plugin-login":        func(v map[string]any) { v["pluginSecret"] = map[string]any{"login_type": "DEVICE"} },
		"plugin-null":         func(v map[string]any) { v["pluginSecret"] = nil },
		"secret-type":         func(v map[string]any) { v["secret_access_key"] = 10 },
		"secret-empty":        func(v map[string]any) { v["secret_access_key"] = "" },
		"secret-control":      func(v map[string]any) { v["security_token"] = "SYNTHETIC_\nSECRET" },
		"secret-whitespace":   func(v map[string]any) { v["refresh_token"] = " SYNTHETIC_SECRET" },
		"secret-unicode":      func(v map[string]any) { v["refresh_token"] = "SYNTHETIC_\u200bSECRET" },
		"secret-too-long":     func(v map[string]any) { v["refresh_token"] = strings.Repeat("a", 32769) },
		"unexpected-client":   func(v map[string]any) { v["client_id"] = "other-client" },
		"client-empty":        func(v map[string]any) { v["client_id"] = "" },
		"expiry-conflict":     func(v map[string]any) { v["expires_at"] = testNow.Add(2 * time.Hour).Format(time.RFC3339) },
		"expiry-ms-conflict":  func(v map[string]any) { v["expiresAt"] = testNow.Add(2 * time.Hour).UnixMilli() },
		"expiry-expired":      func(v map[string]any) { v["expiration"] = testNow.Format(time.RFC3339) },
		"expiry-missing":      func(v map[string]any) { delete(v, "expiration") },
		"expiry-string-ms":    func(v map[string]any) { v["expiresAt"] = "1796918523000" },
		"expiry-float":        func(v map[string]any) { v["expiresAt"] = json.Number("1796918523.25") },
		"expiry-overflow":     func(v map[string]any) { v["expiresAt"] = json.Number("9223372036854775807") },
		"expiry-invalid-date": func(v map[string]any) { v["expiration"] = "not-a-date" },
		"oauth-missing":       func(v map[string]any) { delete(v, "oauth_context") },
		"oauth-null":          func(v map[string]any) { v["oauth_context"] = nil },
		"label-too-long":      func(v map[string]any) { v["name"] = strings.Repeat("华", 67) },
		"label-control":       func(v map[string]any) { v["name"] = "label\x00" },
		"source-too-long":     func(v map[string]any) { v["id"] = strings.Repeat("i", 201) },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			fixture := accountImportFixture(t)
			change(fixture)
			result, err := ParseAccountImport(accountImportJSON(t, fixture), testNow)
			if !errors.Is(err, ErrAccountImport) || result != (AccountImport{}) {
				t.Fatal("invalid generation returned credentials or a non-sanitized error")
			}
			if strings.Contains(err.Error(), "SYNTHETIC") {
				t.Fatal("validation error leaked an input value")
			}
		})
	}
}

func TestAccountImportRejectsDPoPAndPKCEMismatch(t *testing.T) {
	cases := map[string]func(map[string]any){
		"bad-private-scalar": func(v map[string]any) {
			accountImportContext(v)["dpop_key_pair"].(map[string]any)["private_key_jwk"].(map[string]any)["d"] = strings.Repeat("A", 43)
		},
		"wrong-curve": func(v map[string]any) {
			accountImportContext(v)["dpop_key_pair"].(map[string]any)["private_key_jwk"].(map[string]any)["crv"] = "P-384"
		},
		"public-mismatch": func(v map[string]any) {
			accountImportContext(v)["dpop_key_pair"].(map[string]any)["public_key_jwk"].(map[string]any)["x"] = "different"
		},
		"public-private-field": func(v map[string]any) {
			accountImportContext(v)["dpop_key_pair"].(map[string]any)["public_key_jwk"].(map[string]any)["d"] = "private"
		},
		"pkce-missing": func(v map[string]any) { delete(accountImportContext(v), "pkce_pair") },
		"pkce-short": func(v map[string]any) {
			accountImportContext(v)["pkce_pair"].(map[string]any)["code_verifier"] = "short"
		},
		"pkce-invalid-character": func(v map[string]any) {
			accountImportContext(v)["pkce_pair"].(map[string]any)["code_verifier"] = strings.Repeat("a", 43) + "/"
		},
		"pkce-challenge": func(v map[string]any) {
			accountImportContext(v)["pkce_pair"].(map[string]any)["code_challenge"] = strings.Repeat("a", 43)
		},
		"pkce-method": func(v map[string]any) {
			accountImportContext(v)["pkce_pair"].(map[string]any)["code_challenge_method"] = "plain"
		},
		"second-context": func(v map[string]any) {
			other := accountImportFixture(t)
			v["pluginSecret"] = map[string]any{"oauth_context": other["oauth_context"]}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			fixture := accountImportFixture(t)
			change(fixture)
			if _, err := ParseAccountImport(accountImportJSON(t, fixture), testNow); !errors.Is(err, ErrAccountImport) {
				t.Fatal("inconsistent proof binding accepted")
			}
		})
	}
}

func TestAccountImportEnforcesWholeEncodedCredentialRecordLimit(t *testing.T) {
	for _, entry := range []struct {
		name     string
		token    string
		accepted bool
	}{
		{"within-record-limit", strings.Repeat("a", 30000), true},
		{"individually-valid-combined-overflow", strings.Repeat("a", 32768), false},
		{"json-escaping-overflow", strings.Repeat("\"", 20000), false},
	} {
		t.Run(entry.name, func(t *testing.T) {
			fixture := accountImportFixture(t)
			fixture["security_token"], fixture["refresh_token"] = entry.token, entry.token
			result, err := ParseAccountImport(accountImportJSON(t, fixture), testNow)
			if entry.accepted {
				if err != nil {
					t.Fatal("credential within the complete record limit was rejected")
				}
			} else if !errors.Is(err, ErrAccountImport) || result != (AccountImport{}) {
				t.Fatal("oversized complete record was accepted or leaked partial credentials")
			}
		})
	}
}

func TestAccountImportRejectsAmbiguousJSONAndOversizedDocuments(t *testing.T) {
	valid := string(accountImportJSON(t, accountImportFixture(t)))
	for name, raw := range map[string][]byte{
		"array":            []byte("[" + valid + "]"),
		"second-object":    []byte(valid + " {}"),
		"duplicate-root":   []byte(strings.Replace(valid, `"provider":"codearts"`, `"provider":"codearts","provider":"codearts"`, 1)),
		"duplicate-nested": []byte(strings.Replace(valid, `"oauth_context":{`, `"unknown":{"x":1,"\u0078":1},"oauth_context":{`, 1)),
		"deep-unknown":     []byte(strings.TrimSuffix(valid, "}") + `,"unknown":` + strings.Repeat("[", 66) + "0" + strings.Repeat("]", 66) + "}"),
		"large-unknown":    []byte(strings.TrimSuffix(valid, "}") + `,"padding":"` + strings.Repeat("a", AccountImportMaxBytes) + `"}`),
		"invalid-utf8":     append([]byte(valid), 0xff),
		"truncated":        []byte(valid[:len(valid)-1]),
		"empty":            nil,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseAccountImport(raw, testNow); !errors.Is(err, ErrAccountImport) {
				t.Fatal("ambiguous or invalid JSON was accepted")
			}
		})
	}
	if _, err := ParseAccountImport([]byte(valid), time.Time{}); !errors.Is(err, ErrAccountImport) {
		t.Fatal("missing validation time accepted")
	}
}
