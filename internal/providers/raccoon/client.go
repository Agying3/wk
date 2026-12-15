// Package raccoon implements the authenticated Raccoon web Chat protocol.
// Credentials never cross the provider boundary in responses or error messages.
package raccoon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"workbuddy2api/internal/provider"
)

const host = "https://xiaohuanxiong.com"
const (
	ChatPath    = "/api/web/llm/v2/chat/completions"
	CatalogPath = "/api/web/llm/v2/model_catalog"
	BalancePath = "/api/web/points/v1/balance"
)

type Credential struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	DeviceID     string `json:"device_id,omitempty"`
}

func (Credential) String() string   { return "[redacted]" }
func (Credential) GoString() string { return "[redacted]" }

var ErrCredential = errors.New("invalid_raccoon_credential")
var ErrExpired = errors.New("expired_raccoon_credential")

// Local claims support preview and deduplication only. A successful online
// catalog request is required before the account is eligible for inference.
func (c Credential) Identity(now time.Time) (string, int64, error) {
	id, exp, _, err := c.ImportIdentity(now, nil)
	return id, exp, err
}

func identifier(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		var n int64
		if json.Unmarshal(raw, &n) != nil || n <= 0 {
			return ""
		}
		s = strconv.FormatInt(n, 10)
	}
	if strings.TrimSpace(s) != s || len(s) > 256 {
		return ""
	}
	return s
}

// ImportIdentity keeps the JWT subject as the sole account key. Raccoon v1
// exports can pair a pu- subject with a separate numeric profile UID.
func (c Credential) ImportIdentity(now time.Time, exported json.RawMessage) (string, int64, string, error) {
	parts := strings.Split(c.AccessToken, ".")
	if c.RefreshToken == c.AccessToken || !validRefreshToken(c.RefreshToken) || len(parts) != 3 || parts[0] == "" || parts[2] == "" || len(c.AccessToken) > 32768 || len(c.DeviceID) > 256 || strings.ContainsAny(c.AccessToken+c.DeviceID, " \r\n\t\x00") {
		return "", 0, "", ErrCredential
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Sub json.RawMessage
		UID json.RawMessage
		Exp int64
		Iss string
	}
	if err != nil || json.Unmarshal(b, &claims) != nil || claims.Exp <= 0 {
		return "", 0, "", ErrCredential
	}
	issuer := strings.TrimSuffix(strings.TrimPrefix(claims.Iss, "https://"), "/")
	if issuer != "xiaohuanxiong.com/iam" {
		return "", 0, "", ErrCredential
	}
	if len(claims.Sub) == 0 || string(claims.Sub) == "null" {
		claims.Sub = claims.UID
	}
	sub := identifier(claims.Sub)
	if sub == "" {
		return "", 0, "", ErrCredential
	}
	id := AccountID(sub)
	// A provider-issued refresh JWT may expose the same subject. An opaque
	// token has no local identity, so recheck the returned access JWT too.
	if c.RefreshToken != "" && strings.Count(c.RefreshToken, ".") == 2 {
		other, _, e := (Credential{AccessToken: c.RefreshToken}).Identity(now)
		if (e == nil || errors.Is(e, ErrExpired)) && other != id {
			return id, claims.Exp, "", Fail(400, "identity_mismatch")
		}
	}
	if claims.Exp <= now.Unix() {
		return id, claims.Exp, "", ErrExpired
	}
	if len(exported) == 0 {
		return id, claims.Exp, "", nil
	}
	uid := identifier(exported)
	n, err := strconv.ParseInt(uid, 10, 64)
	numeric := err == nil && n > 0 && strconv.FormatInt(n, 10) == uid
	match := uid == sub
	if len(claims.UID) != 0 && string(claims.UID) != "null" {
		match = uid == identifier(claims.UID)
	} else if strings.HasPrefix(sub, "pu-") && len(sub) > 3 && numeric {
		// Without a UID claim this is unverified metadata only.
		match = true
	}
	if uid == "" || !match {
		return id, claims.Exp, "", Fail(400, "identity_mismatch")
	}
	if !numeric {
		// Do not persist opaque subjects or arbitrary claim text as metadata.
		uid = ""
	}
	return id, claims.Exp, uid, nil
}

// AccountID derives an opaque identifier from the JWT subject (or legacy UID).
func AccountID(uid string) string {
	sum := sha256.Sum256([]byte("raccoon/v1/" + uid))
	return "rc_" + hex.EncodeToString(sum[:16])
}

type Model struct {
	Name string   `json:"name"`
	Rate *float64 `json:"billing_effective_multiplier,omitempty"`
	Tags []string `json:"tags,omitempty"`
}
type Failure struct {
	Status          int
	RestrictionCode string // Only the two recognized provider codes, never raw error text.
	Code            string
	RetryAt         int64
	LocalExpiry     bool // Locally expired JWT, without an upstream rejection.
	Renewable401    bool // Never renew a device binding rejection or account restriction.
	Rejected        bool // explicit pre-stream HTTP rejection, never inferred from an SSE frame
}

func (e *Failure) Error() string            { return e.Code }
func Fail(status int, code string) *Failure { return &Failure{Status: status, Code: code} }
func Classify(status int, body []byte, retry string) *Failure {
	return classify(status, body, retry, false)
}

// Optional account resources can be forbidden even for a valid chat session.
// Preserve explicit upstream account restrictions and credential rejections.
func classify(status int, body []byte, retry string, optional bool) *Failure {
	var env struct {
		Error struct{ Code any }
		Code  any
	}
	_ = json.Unmarshal(body, &env)
	v := env.Error.Code
	if v == nil {
		v = env.Code
	}
	raw, _ := json.Marshal(v)
	code := strings.Trim(string(raw), "\"")
	kind := "raccoon_upstream_error"
	httpStatus := 502
	switch {
	case code == "200108" || code == "200109":
		kind = "account_restricted"
		httpStatus = 429
	case status == 401 || code == "invalid_token" || code == "200811" || status == 403 && !optional:
		kind = "authorization_required"
		httpStatus = 503
	case status == 402 || code == "insufficient_balance" || code == "insufficient_quota":
		kind = "insufficient_balance"
		httpStatus = 402
	case code == "user_model_rate_limited":
		kind = "model_rate_limited"
		httpStatus = 429
	case status == 403:
		kind = "resource_forbidden"
		httpStatus = 403
	case status == 429:
		kind = "rate_limited"
		httpStatus = 429
	case status == 400 || status == 422 || status == 404:
		kind = "invalid_request"
		httpStatus = status
	}
	e := Fail(httpStatus, kind)
	e.Renewable401 = status == 401 && kind == "authorization_required" && code != "200811"
	if kind == "account_restricted" {
		e.RestrictionCode = code
	}
	if s, err := strconv.Atoi(retry); err == nil && s > 0 && s <= 86400*30 {
		e.RetryAt = time.Now().Unix() + int64(s)
	} else if t, err := http.ParseTime(retry); err == nil {
		e.RetryAt = t.Unix()
	}
	return e
}

type Client struct {
	HTTP       *http.Client
	Credential Credential
}

func (c Client) do(ctx context.Context, path string, body []byte) (io.ReadCloser, error) {
	method := http.MethodGet
	accept := "application/json"
	if path == RefreshPath {
		method = http.MethodPost
	}
	if path == ChatPath {
		method = http.MethodPost
		accept = "text/event-stream"
	}
	req, err := http.NewRequestWithContext(ctx, method, host+path, bytes.NewReader(body))
	if err != nil {
		return nil, Fail(500, "request_setup_failed")
	}
	if path != RefreshPath {
		req.Header.Set("Authorization", "Bearer "+c.Credential.AccessToken)
	}
	req.Header.Set("Accept", accept)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Credential.DeviceID != "" {
		req.Header.Set("X-Client-Device-Id", c.Credential.DeviceID)
	}
	client := *c.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, Fail(502, "raccoon_network_error")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		endpoint := req.URL.Path
		optional := endpoint == BillsPath || endpoint == SettingsPath || endpoint == UserInfoPath
		f := classify(resp.StatusCode, b, resp.Header.Get("Retry-After"), optional)
		if path == RefreshPath && (resp.StatusCode == 400 || resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 422) && f.Code != "account_restricted" && f.Code != "rate_limited" {
			return nil, Fail(409, "refresh_rejected")
		}
		f.Rejected = (resp.StatusCode == 401 && f.Code == "authorization_required") || (resp.StatusCode == 402 && f.Code == "insufficient_balance")
		return nil, f
	}
	return resp.Body, nil
}

func (c Client) read(ctx context.Context, path string, target any) error {
	return c.readBody(ctx, path, nil, target)
}
func (c Client) readBody(ctx context.Context, path string, body []byte, target any) error {
	rc, err := c.do(ctx, path, body)
	if err != nil {
		return err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, (2<<20)+1))
	var env struct {
		Data  json.RawMessage
		Code  any
		Error any
	}
	if err != nil || len(b) > 2<<20 || json.Unmarshal(b, &env) != nil {
		return Fail(502, "invalid_raccoon_response")
	}
	if env.Error != nil || env.Code != nil && env.Code != float64(0) && env.Code != "0" && env.Code != float64(200) && env.Code != "200" {
		return Classify(200, b, "")
	}
	if len(env.Data) == 0 || json.Unmarshal(env.Data, target) != nil {
		return Fail(502, "invalid_raccoon_response")
	}
	return nil
}
func (c Client) Catalog(ctx context.Context) ([]Model, error) {
	var data struct {
		Categories []struct {
			Models []struct {
				Model
				Alt string `json:"model_name"`
			}
		}
	}
	if err := c.read(ctx, CatalogPath, &data); err != nil {
		return nil, err
	}
	var result []Model
	seen := map[string]bool{}
	for _, cat := range data.Categories {
		for _, m := range cat.Models {
			if m.Name == "" {
				m.Name = m.Alt
			}
			m.Name = strings.TrimSpace(m.Name)
			if _, err := provider.Parse("raccoon/" + m.Name); err != nil || len(m.Name) > 256 || seen[m.Name] {
				continue
			}
			seen[m.Name] = true
			result = append(result, m.Model)
		}
	}
	if len(result) == 0 {
		return nil, Fail(502, "empty_raccoon_catalog")
	}
	return result, nil
}
func (c Client) Balance(ctx context.Context) (float64, error) {
	var data struct {
		Points *float64 `json:"available_points"`
	}
	if err := c.read(ctx, BalancePath, &data); err != nil {
		return 0, err
	}
	if data.Points == nil {
		return 0, Fail(502, "missing_raccoon_balance")
	}
	return *data.Points, nil
}
func (c Client) Chat(ctx context.Context, doc map[string]any, model string) (io.ReadCloser, error) {
	messages, ok := doc["messages"].([]any)
	if !ok || len(messages) == 0 {
		return nil, Fail(400, "invalid_messages")
	}
	for _, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, Fail(400, "invalid_messages")
		}
		if m["role"] == "developer" {
			m["role"] = "system"
		}
	}
	for _, k := range []string{"previous_response_id", "conversation_id", "session_id", "prompt_cache_key", "prompt_cache_retention", "metadata", "user", "store"} {
		delete(doc, k)
	}
	doc["model"] = model
	doc["stream"] = true
	opts, _ := doc["stream_options"].(map[string]any)
	if opts == nil {
		opts = map[string]any{}
	}
	opts["include_usage"] = true
	doc["stream_options"] = opts
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, Fail(400, "invalid_request")
	}
	return c.do(ctx, ChatPath, raw)
}
