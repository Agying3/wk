package codearts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func callbackURI(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || !isLoopback(u.Hostname()) ||
		u.Path != "/oauth/callback" || u.RawPath != "" || u.Fragment != "" {
		return nil, localError(KindOAuthSession)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return nil, localError(KindOAuthSession)
	}
	return u, nil
}

func (c *Client) NewOAuthSession(redirectURI string) (*OAuthSession, error) {
	redirect, err := callbackURI(redirectURI)
	if err != nil || redirect.RawQuery != "" {
		return nil, localError(KindOAuthSession)
	}
	// The portal derives the callback from uri_scheme+port and always sends it
	// to 127.0.0.1. Preserve this same URI for the token exchange.
	redirect.Host = net.JoinHostPort("127.0.0.1", redirect.Port())
	id, err := randomHex(24)
	if err != nil {
		return nil, err
	}
	ticket, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	verifier := make([]byte, 32)
	if _, err := rand.Read(verifier); err != nil {
		return nil, localError(KindProtocol)
	}
	encoded := base64.RawURLEncoding.EncodeToString(verifier)
	challenge := sha256.Sum256([]byte(encoded))
	jwk, err := newDPoPKey()
	if err != nil {
		return nil, err
	}
	now := c.now()
	session := &OAuthSession{
		ID: id, RedirectURI: redirect.String(), CreatedAt: now, ExpiresAt: now.Add(5 * time.Minute),
		ClientID: DefaultClientID, PKCEVerifier: encoded, DPoPPrivateJWK: jwk, TicketID: ticket,
	}
	authorize, _ := url.Parse(c.endpoints.AuthorizeURL)
	query := authorize.Query()
	query.Set("theme", "2")
	query.Set("locale", "zh-cn")
	query.Set("uri_scheme", DefaultClientID)
	query.Set("client_id", DefaultClientID)
	query.Set("port", redirect.Port())
	query.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:]))
	// Huawei's portal uses SHA-256, rather than OAuth's usual S256 label.
	query.Set("code_challenge_method", "SHA-256")
	query.Set("ticket_id", ticket)
	query.Set("state", id)
	query.Set("plugin-name", "snap_AIIDE")
	query.Set("plugin-version", "5.2.0")
	authorize.RawQuery = query.Encode()
	session.AuthorizeURL = authorize.String()
	return session, nil
}

// ValidateCallback uses the explicitly selected session, never searches or
// tries other pending sessions. A code-only callback is allowed because the
// portal does not always echo state/ticket; its PKCE exchange still binds it.
// Validation does not consume an authorization code; Exchange does so once.
func (c *Client) ValidateCallback(session *OAuthSession, raw string) (string, error) {
	if session == nil {
		return "", localError(KindOAuthSession)
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	return c.validateCallbackLocked(session, raw)
}

func (c *Client) validateCallbackLocked(session *OAuthSession, raw string) (string, error) {
	if len(raw) > 16384 || session.used || !c.now().Before(session.ExpiresAt) || session.ID == "" {
		return "", localError(KindOAuthSession)
	}
	u, err := callbackURI(raw)
	if err != nil {
		return "", err
	}
	expected, err := callbackURI(session.RedirectURI)
	if err != nil || u.Port() != expected.Port() {
		return "", localError(KindOAuthSession)
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", localError(KindOAuthSession)
	}
	for _, field := range []string{"code", "state", "ticket_id", "secret", "redirect", "error"} {
		if len(query[field]) > 1 {
			return "", localError(KindOAuthSession)
		}
	}
	if state := query.Get("state"); state != "" && state != session.ID {
		return "", localError(KindOAuthSession)
	}
	if ticket := query.Get("ticket_id"); ticket != "" && ticket != session.TicketID {
		return "", localError(KindOAuthSession)
	}
	if query.Get("error") != "" {
		return "", localError(KindOAuthSession)
	}
	code, secret := query.Get("code"), query.Get("secret")
	if code != "" {
		if next := query.Get("redirect"); next != "" {
			return "", localError(KindOAuthSession)
		}
		if secret != "" && session.portalSecret != "" && subtle.ConstantTimeCompare([]byte(secret), []byte(session.portalSecret)) != 1 {
			return "", localError(KindOAuthSession)
		}
		return code, nil
	}
	next, err := url.Parse(query.Get("redirect"))
	portal, _ := url.Parse(c.endpoints.AuthorizeURL)
	if secret == "" || err != nil || next.User != nil || next.Scheme != portal.Scheme ||
		!strings.EqualFold(next.Host, portal.Host) || next.Fragment != "" ||
		(next.Path != "/authorize" && next.Path != "/portal/authorize" && next.Path != portal.Path) {
		return "", localError(KindOAuthSession)
	}
	nextQuery, err := url.ParseQuery(next.RawQuery)
	if err != nil || len(nextQuery["ticket_id"]) != 1 || nextQuery.Get("ticket_id") != session.TicketID ||
		(len(nextQuery["state"]) > 0 && (len(nextQuery["state"]) != 1 || nextQuery.Get("state") != session.ID)) {
		return "", localError(KindOAuthSession)
	}
	if session.portalSecret != "" && subtle.ConstantTimeCompare([]byte(secret), []byte(session.portalSecret)) != 1 {
		return "", localError(KindOAuthSession)
	}
	session.portalSecret = secret
	// No ticket polling is started. The administrator continues the portal.
	return "", &CallbackContinuationError{AuthorizeURL: next.String()}
}

func (c *Client) CompleteOAuth(ctx context.Context, session *OAuthSession, callbackURL string) (Credential, error) {
	if session == nil {
		return Credential{}, localError(KindOAuthSession)
	}
	session.mu.Lock()
	code, err := c.validateCallbackLocked(session, callbackURL)
	if err != nil {
		session.mu.Unlock()
		return Credential{}, err
	}
	session.used = true
	base := Credential{ClientID: session.ClientID, PKCEVerifier: session.PKCEVerifier, DPoPPrivateJWK: session.DPoPPrivateJWK}
	redirect := session.RedirectURI
	session.mu.Unlock()
	return c.exchange(ctx, base, code, redirect)
}

// Exchange consumes the selected session exactly once, including ambiguous
// network failures. CompleteOAuth is preferable when accepting a callback URL.
func (c *Client) Exchange(ctx context.Context, session *OAuthSession, code string) (Credential, error) {
	if session == nil || code == "" || len(code) > 8192 {
		return Credential{}, localError(KindOAuthSession)
	}
	session.mu.Lock()
	if session.used || !c.now().Before(session.ExpiresAt) {
		session.mu.Unlock()
		return Credential{}, localError(KindOAuthSession)
	}
	session.used = true
	base := Credential{ClientID: session.ClientID, PKCEVerifier: session.PKCEVerifier, DPoPPrivateJWK: session.DPoPPrivateJWK}
	redirect := session.RedirectURI
	session.mu.Unlock()
	return c.exchange(ctx, base, code, redirect)
}

func (c *Client) exchange(ctx context.Context, base Credential, code, redirect string) (Credential, error) {
	form := url.Values{"client_id": {base.ClientID}, "code": {code}, "code_verifier": {base.PKCEVerifier},
		"grant_type": {"authorization_code"}, "redirect_uri": {redirect}}
	return c.requestToken(ctx, base, form)
}

// Refresh sends exactly one request. Its caller must durably record an intent
// and own cross-process serialization before calling, then atomically save the
// result before releasing that ownership. This method never retries.
func (c *Client) Refresh(ctx context.Context, current Credential) (Credential, error) {
	if current.RefreshToken == "" || current.ClientID == "" || current.PKCEVerifier == "" {
		return Credential{}, localError(KindReauthenticate)
	}
	form := url.Values{"client_id": {current.ClientID}, "code_verifier": {current.PKCEVerifier},
		"grant_type": {"refresh_token"}, "refresh_token": {current.RefreshToken}}
	return c.requestToken(ctx, current, form)
}

func (c *Client) requestToken(ctx context.Context, base Credential, form url.Values) (Credential, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	proof, err := dpopProof(base.DPoPPrivateJWK, http.MethodPost, c.endpoints.TokenURL, c.now())
	if err != nil {
		return Credential{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoints.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Credential{}, localError(KindInvalidRequest)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("DPoP", proof)
	resp, err := c.do(req)
	if err != nil {
		return Credential{}, err
	}
	defer resp.Body.Close()
	data, err := readBounded(resp.Body, responseLimit)
	if err != nil {
		return Credential{}, &Error{Kind: KindProtocol, HTTPStatus: resp.StatusCode, Action: ActionUnknown, Scope: ScopeAccount, UnknownResult: true}
	}
	if failure := responseError(resp.StatusCode, data); failure != nil {
		if resp.StatusCode >= 500 {
			failure.UnknownResult, failure.Action, failure.Scope = true, ActionUnknown, ScopeAccount
		}
		return Credential{}, failure
	}
	var out struct {
		RefreshToken string `json:"refresh_token"`
		Credentials  struct {
			AccessKey     string `json:"access_key_id"`
			SecretKey     string `json:"secret_access_key"`
			SecurityToken string `json:"security_token"`
			Expiration    string `json:"expiration"`
		} `json:"credentials"`
	}
	if json.Unmarshal(data, &out) != nil {
		return Credential{}, unknownTokenResult(resp.StatusCode)
	}
	expires, err := time.Parse(time.RFC3339, out.Credentials.Expiration)
	if err != nil || !expires.After(c.now()) || out.Credentials.AccessKey == "" || out.Credentials.SecretKey == "" ||
		out.Credentials.SecurityToken == "" || out.RefreshToken == "" {
		// A malformed success may already have rotated the refresh token. Do
		// not retain/replay the old token when a new one is missing.
		return Credential{}, unknownTokenResult(resp.StatusCode)
	}
	base.AccessKey = out.Credentials.AccessKey
	base.SecretKey = out.Credentials.SecretKey
	base.SecurityToken = out.Credentials.SecurityToken
	base.RefreshToken = out.RefreshToken
	base.ExpiresAt = expires
	return base, nil
}

func unknownTokenResult(status int) *Error {
	return &Error{Kind: KindProtocol, HTTPStatus: status, Action: ActionUnknown, Scope: ScopeAccount, UnknownResult: true}
}
