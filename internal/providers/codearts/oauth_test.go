package codearts

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 8, 1, 2, 3, 0, time.UTC)

const tokenSuccess = `{"refresh_token":"new-refresh-token","credentials":{"access_key_id":"test-ak","secret_access_key":"test-sk","security_token":"test-security","expiration":"2099-01-01T00:00:00Z"}}`

func testClient(t *testing.T, server *httptest.Server, cfg Config) *Client {
	t.Helper()
	cfg.HTTPClient = server.Client()
	cfg.Endpoints = Endpoints{
		AuthorizeURL: server.URL + "/portal/authorize", TokenURL: server.URL + "/tokens", ChatURL: server.URL + "/chat", IdentityURL: server.URL + "/identity",
		AgentListURL: server.URL + "/agents", AgentDetailURL: server.URL + "/detail",
		BuiltinModelsURL: server.URL + "/builtin", BenefitConfigURL: server.URL + "/benefit",
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return testNow }
	}
	client, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func testCredential(t *testing.T) Credential {
	t.Helper()
	jwk, err := newDPoPKey()
	if err != nil {
		t.Fatal(err)
	}
	return Credential{AccessKey: "test-ak", SecretKey: "test-sk", SecurityToken: "test-security", RefreshToken: "old-refresh-token",
		ExpiresAt: testNow.Add(time.Hour), ClientID: DefaultClientID, PKCEVerifier: "test-verifier-retained", DPoPPrivateJWK: jwk}
}

func verifyDPoP(t *testing.T, raw, endpoint string, expected PrivateJWK) {
	t.Helper()
	segments := strings.Split(raw, ".")
	if len(segments) != 3 {
		t.Error("DPoP not a compact JWS")
		return
	}
	decode := func(part string) []byte {
		b, err := base64.RawURLEncoding.DecodeString(part)
		if err != nil {
			t.Error("invalid DPoP encoding")
		}
		return b
	}
	var header struct {
		Alg string            `json:"alg"`
		Typ string            `json:"typ"`
		JWK map[string]string `json:"jwk"`
	}
	var payload struct {
		HTM string `json:"htm"`
		HTU string `json:"htu"`
		IAT int64  `json:"iat"`
		JTI string `json:"jti"`
	}
	if json.Unmarshal(decode(segments[0]), &header) != nil || json.Unmarshal(decode(segments[1]), &payload) != nil {
		t.Error("invalid DPoP JSON")
		return
	}
	if header.Alg != "ES256" || header.Typ != "dpop+jwt" || header.JWK["d"] != "" ||
		header.JWK["x"] != expected.X || header.JWK["y"] != expected.Y || payload.HTM != "POST" || payload.HTU != endpoint || payload.IAT != testNow.Unix() || payload.JTI == "" {
		t.Error("DPoP binding/header does not match the selected session")
	}
	key, err := privateKey(expected)
	if err != nil {
		t.Fatal(err)
	}
	sig := decode(segments[2])
	if len(sig) != 64 {
		t.Error("DPoP signature not JOSE R||S")
		return
	}
	digest := sha256.Sum256([]byte(segments[0] + "." + segments[1]))
	if !ecdsa.Verify(&key.PublicKey, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("DPoP signature invalid")
	}
}

func TestOAuthPKCECallbackAssociationAndSingleConsumption(t *testing.T) {
	var calls atomic.Int32
	var session *OAuthSession
	var endpoint string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/tokens" || r.Method != "POST" {
			t.Error("unexpected OAuth endpoint")
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if r.Form.Get("client_id") != DefaultClientID || r.Form.Get("code_verifier") != session.PKCEVerifier ||
			r.Form.Get("redirect_uri") != session.RedirectURI || r.Form.Get("code") != "AUTH_CODE" || r.Form.Get("grant_type") != "authorization_code" {
			t.Error("exchange is not bound to the selected OAuth session")
		}
		verifyDPoP(t, r.Header.Get("DPoP"), endpoint, session.DPoPPrivateJWK)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(tokenSuccess))
	}))
	defer server.Close()
	client := testClient(t, server, Config{})
	endpoint = server.URL + "/tokens"
	var err error
	session, err = client.NewOAuthSession("http://127.0.0.1:28666/oauth/callback")
	if err != nil {
		t.Fatal(err)
	}
	authorize, _ := url.Parse(session.AuthorizeURL)
	challenge := sha256.Sum256([]byte(session.PKCEVerifier))
	if authorize.Query().Get("code_challenge") != base64.RawURLEncoding.EncodeToString(challenge[:]) || authorize.Query().Get("code_challenge_method") != "SHA-256" || authorize.Query().Get("state") != session.ID {
		t.Fatal("portal PKCE/session query wrong")
	}
	for _, raw := range []string{
		"http://127.0.0.1:28667/oauth/callback?code=AUTH_CODE",
		"http://evil.invalid:28666/oauth/callback?code=AUTH_CODE",
		"http://127.0.0.1:28666/wrong?code=AUTH_CODE",
		session.RedirectURI + "?code=AUTH_CODE&state=another-session",
		session.RedirectURI + "?code=AUTH_CODE&ticket_id=another-ticket",
		session.RedirectURI + "?code=AUTH_CODE&code=SECOND",
	} {
		if _, err := client.CompleteOAuth(context.Background(), session, raw); err == nil {
			t.Error("accepted mismatched callback")
		}
	}
	if calls.Load() != 0 {
		t.Fatal("invalid callback made a token request")
	}
	cred, err := client.CompleteOAuth(context.Background(), session, session.RedirectURI+"?code=AUTH_CODE")
	if err != nil {
		t.Fatal(err)
	}
	if cred.RefreshToken != "new-refresh-token" || cred.DPoPPrivateJWK != session.DPoPPrivateJWK || cred.PKCEVerifier != session.PKCEVerifier {
		t.Fatal("missing bound credential bundle")
	}
	if _, err := client.CompleteOAuth(context.Background(), session, session.RedirectURI+"?code=AUTH_CODE"); err == nil {
		t.Fatal("authorization code reused")
	}
	if calls.Load() != 1 {
		t.Fatalf("token calls=%d", calls.Load())
	}
}

func TestOAuthPortalContinuationRestrictedToOriginAndTicket(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	client := testClient(t, server, Config{})
	session, err := client.NewOAuthSession("http://127.0.0.1:28666/oauth/callback")
	if err != nil {
		t.Fatal(err)
	}
	for _, next := range []string{"https://evil.invalid/authorize?ticket_id=" + session.TicketID, server.URL + "/portal/authorize?ticket_id=other"} {
		_, err := client.CompleteOAuth(context.Background(), session, session.RedirectURI+"?secret=portal-value&redirect="+url.QueryEscape(next))
		var continuation *CallbackContinuationError
		if err == nil || errors.As(err, &continuation) {
			t.Fatal("accepted untrusted portal continuation")
		}
	}
	next := server.URL + "/portal/authorize?ticket_id=" + session.TicketID
	_, err = client.CompleteOAuth(context.Background(), session, session.RedirectURI+"?secret=portal-value&redirect="+url.QueryEscape(next))
	var continuation *CallbackContinuationError
	if !errors.As(err, &continuation) || continuation.AuthorizeURL != next {
		t.Fatal("portal continuation missing")
	}
	if strings.Contains(err.Error(), "portal-value") || strings.Contains(err.Error(), next) {
		t.Fatal("continuation Error leaks URL or secret")
	}
	if _, err := client.ValidateCallback(session, session.RedirectURI+"?code=AUTH_CODE&secret=different"); err == nil {
		t.Fatal("portal secret mismatch accepted")
	}
}

func TestRefreshRotatesBundleWithoutChangingDPoPOrPKCE(t *testing.T) {
	old := testCredential(t)
	var calls atomic.Int32
	var endpoint string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = r.ParseForm()
		if r.Form.Get("refresh_token") != old.RefreshToken || r.Form.Get("code_verifier") != old.PKCEVerifier ||
			r.Form.Get("client_id") != old.ClientID || r.Form.Get("grant_type") != "refresh_token" {
			t.Error("refresh binding changed")
		}
		verifyDPoP(t, r.Header.Get("DPoP"), endpoint, old.DPoPPrivateJWK)
		_, _ = w.Write([]byte(tokenSuccess))
	}))
	defer server.Close()
	endpoint = server.URL + "/tokens"
	client := testClient(t, server, Config{})
	updated, err := client.Refresh(context.Background(), old)
	if err != nil {
		t.Fatal(err)
	}
	if updated.RefreshToken == old.RefreshToken || updated.DPoPPrivateJWK != old.DPoPPrivateJWK || updated.PKCEVerifier != old.PKCEVerifier || updated.ClientID != old.ClientID {
		t.Fatal("refresh lost binding or did not rotate")
	}
	if old.RefreshToken != "old-refresh-token" || calls.Load() != 1 {
		t.Fatal("refresh mutated caller snapshot or retried")
	}
}

func TestAmbiguousRefreshFailsClosedAndErrorsAreRedacted(t *testing.T) {
	old := testCredential(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"credentials":{"access_key_id":"secret-ak"}}`))
	}))
	defer server.Close()
	client := testClient(t, server, Config{})
	_, err := client.Refresh(context.Background(), old)
	if err == nil || !Classify(err).UnknownResult || calls.Load() != 1 {
		t.Fatal("ambiguous rotating refresh not marked for recovery")
	}
	for _, value := range []any{old, old.DPoPPrivateJWK, err} {
		formatted := fmt.Sprintf("%+v %#v", value, value)
		for _, secret := range []string{old.AccessKey, old.SecretKey, old.SecurityToken, old.RefreshToken, old.PKCEVerifier, old.DPoPPrivateJWK.D, "secret-ak"} {
			if strings.Contains(formatted, secret) {
				t.Fatal("diagnostic contains secret")
			}
		}
	}
}

func TestEndpointOverridesRejectNonLoopback(t *testing.T) {
	if _, err := New(Config{Endpoints: Endpoints{TokenURL: "https://evil.invalid/tokens"}}); err == nil {
		t.Fatal("production credential endpoint override accepted")
	}
}

func TestTokenRedirectIsNotFollowedAndNoAutomaticRetry(t *testing.T) {
	var targetCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
		_, _ = w.Write([]byte(tokenSuccess))
	}))
	defer target.Close()
	var tokenCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		w.Header().Set("Location", target.URL+"/steal")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	client := testClient(t, server, Config{})
	_, err := client.Refresh(context.Background(), testCredential(t))
	if err == nil || tokenCalls.Load() != 1 || targetCalls.Load() != 0 {
		t.Fatal("token credentials followed a redirect or request retried")
	}
}

func TestRefreshDPoPRejectionIsRecoverableAndServerErrorIsUncertain(t *testing.T) {
	for _, item := range []struct {
		name    string
		status  int
		body    string
		kind    ErrorKind
		unknown bool
	}{
		{"binding", http.StatusBadRequest, `{"error_code":"InvalidDPoPHeader","error_msg":"private-detail"}`, KindDPoPBinding, false},
		{"server", http.StatusInternalServerError, `{"error_msg":"private-detail"}`, KindUpstream, true},
	} {
		t.Run(item.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(item.status)
				_, _ = w.Write([]byte(item.body))
			}))
			defer server.Close()
			client := testClient(t, server, Config{})
			old := testCredential(t)
			key := old.DPoPPrivateJWK
			_, err := client.Refresh(context.Background(), old)
			got := Classify(err)
			if err == nil || got.Kind != item.kind || got.UnknownResult != item.unknown || calls.Load() != 1 || old.DPoPPrivateJWK != key {
				t.Fatal("refresh recovery disposition or key changed")
			}
			if item.kind == KindDPoPBinding && got.Action != ActionRecoverBinding {
				t.Fatal("DPoP binding was turned into terminal reauthentication")
			}
		})
	}
}
