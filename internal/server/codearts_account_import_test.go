package server

import (
	"context"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/providers/codearts"
)

func serverImportJSON(t *testing.T) string {
	t.Helper()
	x, y := elliptic.P256().ScalarBaseMult([]byte{1})
	enc := base64.RawURLEncoding.EncodeToString
	d := make([]byte, 32)
	d[31] = 1
	v := strings.Repeat("a", 43)
	hash := sha256.Sum256([]byte(v))
	raw, err := json.Marshal(map[string]any{"format": "agent2api-account", "provider": "codearts", "login_type": "WEB", "name": "synthetic import", "enabled": true,
		"access_key_id": "SYNTHETIC_AK", "secret_access_key": "SYNTHETIC_SK", "security_token": "SYNTHETIC_STS", "refresh_token": "SYNTHETIC_REFRESH", "expiration": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"oauth_context": map[string]any{"dpop_key_pair": map[string]any{"private_key_jwk": codearts.PrivateJWK{Kty: "EC", Crv: "P-256", X: enc(x.FillBytes(make([]byte, 32))), Y: enc(y.FillBytes(make([]byte, 32))), D: enc(d)}}, "pkce_pair": map[string]string{"code_verifier": v, "code_challenge": enc(hash[:]), "code_challenge_method": "SHA-256"}}})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestCodeArtsAccountFilePreviewAndImportBoundaries(t *testing.T) {
	secrets := &codeArtsTestSecrets{records: map[string]credentialstore.Record{}}
	p := &codeArtsTestProtocol{}
	rt, err := codeartsruntime.New(codeartsruntime.Options{Authority: &codeArtsTestAuthority{}, Secrets: secrets, ProtocolFactory: func(context.Context, string, string) (codeartsruntime.Protocol, error) { return p, nil }})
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
	h := newTestHandler(t, Config{APIKey: testAPIKey, CodeArts: rt, CodeArtsEnabled: true, Groups: gs})
	body, _ := json.Marshal(map[string]string{"credential_json": serverImportJSON(t)})
	const preview = "/admin/providers/codearts/accounts/import/preview"
	const apply = "/admin/providers/codearts/accounts/import"
	for _, path := range []string{preview, apply} {
		w := codeArtsRequest(h, "POST", path, "invalid-key", string(body))
		if w.Code == 200 {
			t.Fatal("unauthorized import")
		}
	}
	w := codeArtsRequest(h, "POST", preview, testAPIKey, string(body))
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), `"requires_verification":true`) || len(secrets.records) != 0 {
		t.Fatalf("offline preview: %d %s", w.Code, w.Body.String())
	}
	accounts, _ := rt.List(context.Background())
	if len(accounts) != 0 {
		t.Fatal("preview installed an account")
	}
	w = codeArtsRequest(h, "POST", apply, testAPIKey, string(body))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"success"`) || strings.Contains(w.Body.String(), "SYNTHETIC_") {
		t.Fatalf("import: %d %s", w.Code, w.Body.String())
	}
	accounts, err = rt.List(context.Background())
	if err != nil || len(accounts) != 1 || accounts[0].Enabled || accounts[0].Subject != "test-subject" || len(accounts[0].Models) != 0 || len(gs.SnapshotAccountGroups()[accounts[0].ID]) != 0 || len(secrets.records) != 1 {
		t.Fatal("credential import changed permission or activation state")
	}
	for _, invalid := range []string{`{}`, `{"credential_json":"{}","enabled":true}`, string(body) + ` {}`, `{"credential_json":"SYNTHETIC_BROKEN"}`} {
		w = codeArtsRequest(h, "POST", preview, testAPIKey, invalid)
		if w.Code != 400 || strings.Contains(w.Body.String(), "SYNTHETIC_") {
			t.Fatalf("invalid input response: %d", w.Code)
		}
	}
}
