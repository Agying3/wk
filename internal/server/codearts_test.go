package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/promptguard"
	"workbuddy2api/internal/provider"
	"workbuddy2api/internal/providers/codearts"
)

// Synthetic, process-local test backends. No application config or credential
// manager is read and no production endpoint can be called through this harness.
type codeArtsTestAuthority struct {
	mu  sync.Mutex
	raw json.RawMessage
}

func (a *codeArtsTestAuthority) View(ctx context.Context, _ string) (json.RawMessage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append(json.RawMessage(nil), a.raw...), ctx.Err()
}
func (a *codeArtsTestAuthority) Update(ctx context.Context, _ string, fn func(json.RawMessage) (json.RawMessage, error)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	next, e := fn(append(json.RawMessage(nil), a.raw...))
	if e == nil {
		a.raw = next
	}
	return e
}

type codeArtsTestSecrets struct {
	mu      sync.Mutex
	records map[string]credentialstore.Record
}

func (s *codeArtsTestSecrets) Kind() string     { return "test-only" }
func (s *codeArtsTestSecrets) Identity() string { return "test-only" }
func (s *codeArtsTestSecrets) Load(ctx context.Context, ref string) (credentialstore.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.records[ref]
	if !ok {
		return v, credentialstore.ErrNotFound
	}
	v.Payload = append(json.RawMessage(nil), v.Payload...)
	return v, ctx.Err()
}
func (s *codeArtsTestSecrets) Save(ctx context.Context, ref string, v credentialstore.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	v.Payload = append(json.RawMessage(nil), v.Payload...)
	s.records[ref] = v
	return ctx.Err()
}
func (s *codeArtsTestSecrets) Delete(ctx context.Context, ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.records, ref)
	return ctx.Err()
}

type codeArtsTestProtocol struct {
	seq   atomic.Int64
	mu    sync.Mutex
	calls []codearts.ChatRequest
	chat  func(context.Context, codearts.ChatRequest) (io.ReadCloser, error)
}

func (p *codeArtsTestProtocol) NewOAuthSession(uri string) (*codearts.OAuthSession, error) {
	return &codearts.OAuthSession{ID: fmt.Sprintf("test-%d", p.seq.Add(1)), AuthorizeURL: "https://example.invalid/authorize", RedirectURI: uri, ExpiresAt: time.Now().Add(time.Hour)}, nil
}
func (p *codeArtsTestProtocol) CompleteOAuth(context.Context, *codearts.OAuthSession, string) (codearts.Credential, error) {
	return codearts.Credential{AccessKey: "SYNTHETIC_ACCESS", SecretKey: "SYNTHETIC_SECRET", SecurityToken: "SYNTHETIC_TOKEN", RefreshToken: "SYNTHETIC_REFRESH", ExpiresAt: time.Now().Add(time.Hour)}, nil
}
func (p *codeArtsTestProtocol) VerifySubject(context.Context, codearts.Credential) (codearts.VerifiedSubject, error) {
	return codearts.VerifiedSubject{Subject: "test-subject", Tenant: "test-tenant", Scope: "test-scope"}, nil
}
func (p *codeArtsTestProtocol) Refresh(context.Context, codearts.Credential) (codearts.Credential, error) {
	return codearts.Credential{}, fmt.Errorf("unexpected refresh of a fresh test credential")
}
func (p *codeArtsTestProtocol) ChatStream(ctx context.Context, _ codearts.Credential, req codearts.ChatRequest) (io.ReadCloser, error) {
	p.mu.Lock()
	p.calls = append(p.calls, req)
	fn := p.chat
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return io.NopCloser(strings.NewReader(sseOK)), nil
}

type codeArtsTestLogs struct{ rows []RequestLog }

func (l *codeArtsTestLogs) RecordRequest(r RequestLog) error         { l.rows = append(l.rows, r); return nil }
func (l *codeArtsTestLogs) RecentRequests(int) ([]RequestLog, error) { return l.rows, nil }

func codeArtsHarness(t *testing.T) (authedHandler, *codeartsruntime.Runtime, *codeArtsTestProtocol, string, *groups.Store) {
	t.Helper()
	p := &codeArtsTestProtocol{}
	rt, e := codeartsruntime.New(codeartsruntime.Options{Authority: &codeArtsTestAuthority{}, Secrets: &codeArtsTestSecrets{records: map[string]credentialstore.Record{}}, ProtocolFactory: func(context.Context, string, string) (codeartsruntime.Protocol, error) { return p, nil }})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), time.Second)
		defer c()
		if err := rt.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	login, e := rt.BeginLogin(context.Background(), "http://127.0.0.1:18686/oauth/callback")
	if e != nil {
		t.Fatal(e)
	}
	result, e := rt.CompleteLogin(context.Background(), login.SessionID, "synthetic callback", "test", []string{"Native-Model"})
	if e != nil {
		t.Fatal(e)
	}
	gs, e := groups.New(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	if e = gs.Create("huawei"); e != nil {
		t.Fatal(e)
	}
	if e = gs.SetAccountGroups(result.AccountID, []string{"huawei"}); e != nil {
		t.Fatal(e)
	}
	if e = rt.SetEnabled(context.Background(), result.AccountID, true); e != nil {
		t.Fatal(e)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, CodeArts: rt, CodeArtsEnabled: true, Groups: gs, AnthropicAPI: true})
	return h, rt, p, result.AccountID, gs
}
func codeArtsRequest(h http.Handler, method, path, key, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestCodeArtsRoutesAndProviderKeyIsolation(t *testing.T) {
	h, _, p, _, gs := codeArtsHarness(t)
	old, e := gs.CreateKey("legacy", "huawei")
	if e != nil {
		t.Fatal(e)
	}
	key, e := gs.CreateKeyWithProviders("huawei", "huawei", []string{provider.CodeArts})
	if e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct {
		key     string
		present bool
	}{{old.Key, false}, {key.Key, true}, {testAPIKey, true}} {
		w := codeArtsRequest(h, "GET", "/v1/models", tc.key, "")
		if w.Code != 200 {
			t.Fatalf("models status=%d", w.Code)
		}
		if strings.Contains(w.Body.String(), "codearts/Native-Model") != tc.present {
			t.Fatalf("provider visibility=%s", w.Body.String())
		}
	}
	w := codeArtsRequest(h, "GET", "/v1/models/codearts/Native-Model", key.Key, "")
	if w.Code != 200 {
		t.Fatalf("namespaced model lookup=%d %s", w.Code, w.Body.String())
	}
	body := `{"model":"codearts/Native-Model","messages":[{"role":"user","content":"hello"}]}`
	if w = codeArtsRequest(h, "POST", "/v1/chat/completions", old.Key, body); w.Code != 403 {
		t.Fatalf("legacy key reached CodeArts: %d", w.Code)
	}
	if w = codeArtsRequest(h, "POST", "/v1/chat/completions", key.Key, `{"model":"glm-5.2","messages":[]}`); w.Code != 403 {
		t.Fatalf("CodeArts key reached WB: %d", w.Code)
	}
	if len(p.calls) != 0 {
		t.Fatal("unauthorized request reached provider")
	}
	for _, invalid := range []string{"codearts/", " codearts/ "} {
		raw, _ := json.Marshal(map[string]any{"model": invalid, "messages": []any{map[string]any{"role": "user", "content": "hello"}}})
		if w = codeArtsRequest(h, "POST", "/v1/chat/completions", testAPIKey, string(raw)); w.Code != 400 {
			t.Fatalf("invalid CodeArts namespace crossed provider: %d", w.Code)
		}
	}
	if w = codeArtsRequest(h, "POST", "/v1/chat/completions", key.Key, body); w.Code != 200 || !strings.Contains(w.Body.String(), "codearts/Native-Model") {
		t.Fatalf("chat=%d %s", w.Code, w.Body.String())
	}
	if w = codeArtsRequest(h, "GET", "/admin/providers/codearts", key.Key, ""); w.Code != 401 && w.Code != 403 {
		t.Fatalf("group key entered admin: %d", w.Code)
	}
	if w = codeArtsRequest(h, "GET", "/admin/providers/codearts", testAPIKey, ""); w.Code != 200 {
		t.Fatalf("metadata=%d", w.Code)
	}
	for _, secret := range []string{"SYNTHETIC_ACCESS", "SYNTHETIC_SECRET", "SYNTHETIC_TOKEN", "SYNTHETIC_REFRESH"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatal("credential exposed in metadata")
		}
	}
}

func TestCodeArtsProtocolConversionsPreserveHistoryToolsAndUnknownCost(t *testing.T) {
	h, _, p, id, _ := codeArtsHarness(t)
	logs := &codeArtsTestLogs{}
	h.cfg.RequestLogStore = logs
	h.cfg.CreditPolicy = CreditPolicy{InputPer1K: 100, OutputPer1K: 200}
	for _, tc := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":" codearts/Native-Model ","stream":true,"stream_options":{"include_usage":true},"max_completion_tokens":100,"messages":[{"role":"system","content":"user system"},{"role":"user","content":"hello"},{"role":"assistant","tool_calls":[{"id":"tool1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"tool1","content":"result"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"image_url":{"type":"string"}}}}}],"tool_choice":{"type":"function","function":{"name":"lookup"}},"conversation_id":"stable"}`},
		{"/v1/responses", `{"model":"codearts/Native-Model","input":"hello","instructions":"user system","max_output_tokens":100}`},
		{"/v1/messages", `{"model":"codearts/Native-Model","max_tokens":100,"messages":[{"role":"user","content":"hello"}]}`},
	} {
		w := codeArtsRequest(h, "POST", tc.path, testAPIKey, tc.body)
		if w.Code != 200 {
			t.Fatalf("%s=%d %s", tc.path, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "你好") {
			t.Fatalf("missing provider response: %s", w.Body.String())
		}
	}
	if len(p.calls) != 3 {
		t.Fatalf("chat calls=%d", len(p.calls))
	}
	first := p.calls[0]
	var history []map[string]any
	if json.Unmarshal(first.Messages, &history) != nil || len(history) != 4 {
		t.Fatalf("history=%s", first.Messages)
	}
	if first.Model != "Native-Model" || history[0]["content"] != "user system" || !strings.Contains(string(first.Tools), "image_url") || !strings.Contains(string(first.ToolChoice), "lookup") {
		t.Fatal("provider normalization lost model, history or native tools")
	}
	if _, ok := first.Options["stream_options"]; ok {
		t.Fatal("client stream_options leaked into signed request")
	}
	if string(first.Options["max_tokens"]) != "100" {
		t.Fatalf("max token alias=%s", first.Options["max_tokens"])
	}
	if len(logs.rows) != 3 {
		t.Fatalf("request logs=%d", len(logs.rows))
	}
	for _, row := range logs.rows {
		if row.Provider != provider.CodeArts || row.NativeModel != "Native-Model" || row.AccountID != id || row.CostUnit != "unknown" || row.CreditSource != "unknown" || row.CreditsConsumed != 0 {
			t.Fatalf("wrong supplier/cost attribution: %+v", row)
		}
	}
}

func TestCodeArtsAccountPatchValidatesBeforeAnyMutation(t *testing.T) {
	h, rt, _, id, gs := codeArtsHarness(t)
	for _, body := range []string{`{"enabled":true,"groups":[]}`, `{"groups":[],"models":["bad/model"]}`, `{"groups":["default"]}`} {
		w := codeArtsRequest(h, "PUT", "/admin/providers/codearts/accounts/"+id, testAPIKey, body)
		if w.Code != 400 {
			t.Fatalf("invalid patch=%d %s", w.Code, w.Body.String())
		}
		a, e := rt.Get(context.Background(), id)
		if e != nil || !a.Enabled || len(gs.SnapshotAccountGroups()[id]) != 1 {
			t.Fatal("invalid patch had side effects")
		}
	}
	w := codeArtsRequest(h, "PUT", "/admin/providers/codearts/accounts/"+id, testAPIKey, `{"groups":[]}`)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	a, _ := rt.Get(context.Background(), id)
	if a.Enabled {
		t.Fatal("group reassignment left account enabled")
	}
	w = codeArtsRequest(h, "PUT", "/admin/providers/codearts/accounts/"+id, testAPIKey, `{"enabled":true}`)
	if w.Code != 400 {
		t.Fatal("ungrouped CodeArts account enabled")
	}
}

func TestCodeArtsPublicReaderSanitizesMultilineErrorAndStops(t *testing.T) {
	input := strings.Split(sseOK, "data: [DONE]")[0] + "data: {\"error\":\n" + "data: {\"code\":\"TM.000010051\",\"message\":\"SECRET_UPSTREAM_TOKEN\"}}\n\n" + sseOK
	rc := io.NopCloser(strings.NewReader(input))
	failures := 0
	r := &codeArtsPublicReader{ReadCloser: rc, reader: bufio.NewReader(rc), model: "codearts/Native-Model", onFailure: func(error) { failures++ }}
	got, e := io.ReadAll(r)
	if e != nil {
		t.Fatal(e)
	}
	if failures != 1 || strings.Contains(string(got), "SECRET_UPSTREAM_TOKEN") || strings.Count(string(got), "你好") != 1 || !strings.Contains(string(got), `"type":"upstream_error"`) {
		t.Fatalf("unsafe late error: %s", got)
	}
	bad := io.NopCloser(strings.NewReader("data: not-json SECRET\n\n"))
	r = &codeArtsPublicReader{ReadCloser: bad, reader: bufio.NewReader(bad)}
	got, e = io.ReadAll(r)
	if e == nil || len(got) != 0 {
		t.Fatal("malformed event exposed raw upstream text")
	}
}

func TestCodeArtsExplicitConversationIsVendorNamespaced(t *testing.T) {
	h, _, _, _, _ := codeArtsHarness(t)
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	a, e := h.resolveSession(map[string]any{"model": "codearts/Native-Model", "conversation_id": "same"}, r)
	if e != nil {
		t.Fatal(e)
	}
	b, e := h.resolveSession(map[string]any{"model": "glm-5.2", "conversation_id": "same"}, r)
	if e != nil {
		t.Fatal(e)
	}
	if a.Identity.Key == b.Identity.Key || a.Namespace == b.Namespace {
		t.Fatal("conversation crossed provider namespace")
	}
}

func TestCodeArtsAvailabilityNeverReadsSecrets(t *testing.T) {
	h, authority := newCodeArtsSelectionHandler(t)
	got := h.codeArtsAvailability(context.Background())
	if got["registry_available"] != true || got["accounts"] != 1 {
		t.Fatalf("status=%+v", got)
	}
	authority.mu.Lock()
	authority.fail = true
	authority.mu.Unlock()
	got = h.codeArtsAvailability(context.Background())
	if got["registry_available"] != false {
		t.Fatal("failed metadata authority shown available")
	}
	// The existing WorkBuddy health result remains independent of CodeArts.
	w := httptest.NewRecorder()
	h.healthz(w, httptest.NewRequest("GET", "/healthz", nil))
	if w.Code != 200 {
		t.Fatalf("optional provider affected WorkBuddy health: %d", w.Code)
	}
}

func TestCodeArtsDiagnosticNeverFallsIntoWorkBuddy(t *testing.T) {
	h := newTestHandler(t, Config{})
	item := promptguard.Case{Model: "codearts/Native-Model"}
	probe := h.promptSession(context.Background(), item)
	if probe.Selection.Reason != "upstream_unavailable" {
		t.Fatal("diagnostic crossed vendor")
	}
	if raw, err := h.prepareDiagnosticBody(map[string]any{"model": item.Model,"messages":[]any{map[string]any{"role":"user","content":"fixture"}}}, item); err != nil || !strings.Contains(string(raw),item.Model) {
		t.Fatal("CodeArts diagnostic did not preserve its own request")
	}
}

func TestCodeArtsCaptureRedactsCredentialBundlesAndCallbacks(t *testing.T) {
	input := map[string]any{
		"access_key": "SYNTHETIC_ACCESS", "secret_key": "SYNTHETIC_SECRET",
		"security_token": "SYNTHETIC_SECURITY", "refresh_token": "SYNTHETIC_REFRESH",
		"pkce_verifier": "SYNTHETIC_PKCE", "callback_url": "http://127.0.0.1/callback?code=SYNTHETIC_CALLBACK",
		"dpop_private_jwk": map[string]any{"kty": "EC", "d": "SYNTHETIC_DPOP"},
		"messages":         []any{map[string]any{"role": "user", "content": "ordinary text"}},
	}
	raw, err := json.Marshal(captureRedact(input, nil, 0))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "SYNTHETIC_") || !strings.Contains(string(raw), "ordinary text") {
		t.Fatal("capture did not redact the credential bundle while preserving text")
	}
	headers := http.Header{"X-Auth-Token": []string{"SYNTHETIC_SECURITY"}, "X-Security-Token": []string{"SYNTHETIC_SECURITY"}, "Dpop": []string{"SYNTHETIC_DPOP"}, "Content-Type": []string{"application/json"}}
	filtered := safeCaptureHeaders(headers, nil)
	if len(filtered) != 1 || filtered.Get("Content-Type") != "application/json" {
		t.Fatal("authentication header entered capture")
	}
}
