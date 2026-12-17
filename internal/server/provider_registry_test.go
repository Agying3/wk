package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"workbuddy2api/internal/provider"
	"workbuddy2api/internal/upstream"
)

// The fixture exists only in this file. It reserves no global namespace or
// persisted grant. Its explicit policy grants the synthetic master credential
// and explicit fixture scopes, never an old issued key or a bare admin scope.
func fixtureProvider(calls *int) providerModule {
	return fixtureProviderDelivery(calls, true)
}

func fixtureProviderDelivery(calls *int, direct bool) providerModule {
	d := provider.Definition{ID: "fixture", Prefix: "fixture/", InvalidModel: "invalid fixture model", ValidateNative: func(s string) bool { return s != "" && !strings.HasPrefix(s, "/") }, SessionPrefix: "provider:fixture:v1:", HistoryPrefix: "fixture:", GroupPrefix: "fixture/", Capabilities: provider.Capabilities{Chat: true, Responses: true, Messages: true, Tools: provider.InputUnsupported, Images: provider.InputUnsupported, Audio: provider.InputUnsupported, Files: provider.InputUnsupported, Video: provider.InputUnsupported}}
	m := providerModule{
		definition: d, enabled: providerAlwaysEnabled,
		allowed: func(s requestScope) bool { return s.adminKey || provider.Allows(s.providers, d.ID) },
		accounts: func(_ *Handler, s requestScope) map[string]bool {
			out := map[string]bool{}
			if s.adminKey || s.group == "fixture" {
				if s.kind != "playground" || s.selection["only"] {
					out["only"] = true
				}
			}
			return out
		},
		beforeSession: providerNoopDocument, prepareSession: providerNoopSession, validateResponses: providerNoopDocument,
		prepare: func(_ *Handler, doc map[string]any, _ *http.Request, _ requestSession) (providerPrepared, error) {
			raw, err := json.Marshal(doc)
			return providerPrepared{Body: raw, Document: doc}, err
		},
	}
	m.models = func(h *Handler, r *http.Request) []map[string]any {
		if !m.accounts(h, scopeFromRequest(r))["only"] {
			return nil
		}
		return []map[string]any{{"id": "fixture/native/model", "object": "model", "owned_by": d.ID, "provider": d.ID, "native_model": "native/model"}}
	}
	m.chat = func(h *Handler, w http.ResponseWriter, r *http.Request, _ []byte, doc map[string]any, ref provider.Model) {
		if !m.accounts(h, scopeFromRequest(r))["only"] {
			writeOpenAIError(w, 403, "fixture_account_scope", "fixture account not granted")
			return
		}
		if ref.Native != "native/model" {
			writeOpenAIError(w, 400, "fixture_model_missing", "fixture model not found")
			return
		}
		resolved, err := h.resolveSession(doc, r)
		if err != nil {
			writeOpenAIError(w, 400, "fixture_identity", "invalid fixture session")
			return
		}
		if _, err = h.prepareProviderRequest(d.ID, doc, withRequestSession(r, resolved), resolved); err != nil {
			writeOpenAIError(w, 400, "fixture_unsupported_input", "unsupported fixture input")
			return
		}
		(*calls)++
		wire := strings.ReplaceAll(sseOK, "glm-5.2", ref.Public)
		wire = strings.ReplaceAll(wire, "chatcmpl-1", fmt.Sprintf("fixture-%d", *calls))
		if stream, _ := doc["stream"].(bool); stream {
			if err := upstream.StreamWithOptionsAndID(w, io.NopCloser(strings.NewReader(wire)), false, ""); err != nil {
				panic(err)
			}
			return
		}
		value, err := upstream.AggregateWithID(strings.NewReader(wire), "")
		if err != nil {
			panic(err)
		}
		if direct {
			writeChatAggregate(w, value)
		} else {
			writeJSON(w, 200, value)
		}
	}
	return m
}

func installFixtureProvider(t *testing.T, h *Handler, module providerModule) {
	t.Helper()
	builtin := newBuiltinProviderRegistry()
	modules := []providerModule{}
	for _, id := range builtin.order {
		modules = append(modules, builtin.modules[id])
	}
	registry, err := newProviderRegistry(append(modules, module)...)
	if err != nil {
		t.Fatal(err)
	}
	h.providerRoutes = registry // Before serving requests; no global mutation.
}

func fixtureHTTP(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+testAPIKey)
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, request)
	return recorder
}

func TestFixtureProviderAllProtocols(t *testing.T) {
	for _, mode := range []string{"stream", "aggregate", "legacy-json"} {
		stream := mode == "stream"
		for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
			t.Run(fmt.Sprintf("%s/%s", path, mode), func(t *testing.T) {
				h := newTestHandler(t, Config{AnthropicAPI: true})
				calls := 0
				installFixtureProvider(t, h.Handler, fixtureProviderDelivery(&calls, mode != "legacy-json"))
				body := fmt.Sprintf(`{"model":"fixture/native/model","stream":%t,"messages":[{"role":"user","content":"hello"}]}`, stream)
				if path == "/v1/responses" {
					body = fmt.Sprintf(`{"model":"fixture/native/model","stream":%t,"input":"hello"}`, stream)
				}
				if path == "/v1/messages" {
					body = fmt.Sprintf(`{"model":"fixture/native/model","max_tokens":16,"stream":%t,"messages":[{"role":"user","content":"hello"}]}`, stream)
				}
				response := fixtureHTTP(h, "POST", path, body)
				if response.Code != 200 || calls != 1 || !strings.Contains(response.Body.String(), "你好") {
					t.Fatalf("status=%d calls=%d body=%s", response.Code, calls, response.Body.String())
				}
				if stream && path == "/v1/responses" && !strings.Contains(response.Body.String(), "response.completed") {
					t.Fatal("missing Responses terminal event")
				}
				if stream && path == "/v1/messages" && !strings.Contains(response.Body.String(), "message_stop") {
					t.Fatal("missing Messages terminal event")
				}
			})
		}
	}
}

func TestFixtureProviderMissingProtocolAndInputCapabilities(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		t.Run(path, func(t *testing.T) {
			h := newTestHandler(t, Config{AnthropicAPI: true})
			calls := 0
			module := fixtureProvider(&calls)
			module.definition.Capabilities.Chat = path != "/v1/chat/completions"
			module.definition.Capabilities.Responses = path != "/v1/responses"
			module.definition.Capabilities.Messages = path != "/v1/messages"
			installFixtureProvider(t, h.Handler, module)
			body := `{"model":"fixture/native/model","input":"hello","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`
			response := fixtureHTTP(h, "POST", path, body)
			if response.Code != 400 || calls != 0 {
				t.Fatalf("missing capability: status=%d calls=%d", response.Code, calls)
			}
		})
	}
	h := newTestHandler(t, Config{})
	calls := 0
	installFixtureProvider(t, h.Handler, fixtureProvider(&calls))
	for _, body := range []string{
		`{"model":"fixture/native/model","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"f"}}]}`,
		`{"model":"fixture/native/model","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://synthetic.invalid/image.png"}}]}]}`,
		`{"model":"fixture/","messages":[]}`,
	} {
		response := fixtureHTTP(h, "POST", "/v1/chat/completions", body)
		if response.Code != 400 || calls != 0 {
			t.Fatalf("invalid input reached fixture: %d calls=%d", response.Code, calls)
		}
	}
}

func TestFixtureProviderCatalogAuthorizationAndGroupProjection(t *testing.T) {
	h := newTestHandler(t, Config{})
	calls := 0
	module := fixtureProvider(&calls)
	installFixtureProvider(t, h.Handler, module)
	response := fixtureHTTP(h, "GET", "/v1/models", "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), "fixture/native/model") {
		t.Fatal("explicit fixture catalog missing", response.Code)
	}
	other := newTestHandler(t, Config{})
	if response := fixtureHTTP(other, "GET", "/v1/models", ""); strings.Contains(response.Body.String(), "fixture/") {
		t.Fatal("fixture leaked to another Handler")
	}
	for _, scope := range []requestScope{{kind: "group", group: "fixture"}, {kind: "admin", keyID: "old-admin"}, {kind: "admin"}, {kind: "playground", selection: map[string]bool{"only": true}}} {
		if module.allowed(scope) {
			t.Fatalf("fixture granted without explicit policy: %+v", scope)
		}
	}
	for _, tc := range []struct {
		scope   requestScope
		visible bool
	}{
		{requestScope{kind: "group", group: "fixture", providers: []string{"fixture"}}, true},
		{requestScope{kind: "group", group: "other", providers: []string{"fixture"}}, false},
		{requestScope{kind: "playground", group: "fixture", providers: []string{"fixture"}, selection: map[string]bool{"other": true}}, false},
		{requestScope{kind: "playground", group: "fixture", providers: []string{"fixture"}, selection: map[string]bool{"only": true}}, true},
	} {
		request := httptest.NewRequest("GET", "/v1/models", nil)
		request = request.WithContext(context.WithValue(request.Context(), scopeKey{}, tc.scope))
		if got := len(module.models(h.Handler, request)) > 0; got != tc.visible {
			t.Fatalf("group projection=%t wanted=%t", got, tc.visible)
		}
	}
	// Exercise actual authentication for an already-issued legacy key.
	legacy, key, _ := newGroupTestHandler(t)
	legacy.cfg.Upstream = nil // No fixture request may access a real upstream.
	installFixtureProvider(t, legacy, module)
	legacy.anthropicAPI = true
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		body := `{"model":"fixture/native/model","max_tokens":16,"input":"hello","messages":[{"role":"user","content":"hello"}]}`
		request := httptest.NewRequest("POST", path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+key)
		recorder := httptest.NewRecorder()
		legacy.ServeHTTP(recorder, request)
		if recorder.Code != 403 || calls != 0 {
			t.Fatalf("legacy key enlarged: path=%s status=%d calls=%d body=%s", path, recorder.Code, calls, recorder.Body.String())
		}
	}
	if module.definition.GroupKey("only") != "fixture/only" {
		t.Fatal("fixture grouping collides with bare UIDs")
	}
}

func TestFixtureProviderSessionAndHistoryIsolation(t *testing.T) {
	h := newTestHandler(t, Config{})
	calls := 0
	installFixtureProvider(t, h.Handler, fixtureProvider(&calls))
	request := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	request = request.WithContext(context.WithValue(request.Context(), scopeKey{}, requestScope{kind: "admin", adminKey: true}))
	seen := map[string]bool{}
	for _, model := range []string{"glm-5.2", "other/native/model", "codearts/native/model", "raccoon/native/model", "fixture/native/model"} {
		doc := map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": "same"}}, "conversation_id": "same"}
		identity, err := h.resolveSession(doc, request)
		if err != nil {
			t.Fatal(err)
		}
		if model == "other/native/model" {
			if !seen[identity.Identity.Key] {
				t.Fatal("unreserved slash changed legacy session namespace")
			}
			continue
		}
		if seen[identity.Identity.Key] {
			t.Fatal("provider sessions collided", model)
		}
		seen[identity.Identity.Key] = true
		cached, err := h.resolveSession(doc, withRequestSession(request, identity))
		if err != nil || cached.Identity.Key != identity.Identity.Key {
			t.Fatal("provider session was recomputed")
		}
	}
	first := fixtureHTTP(h, "POST", "/v1/responses", `{"model":"fixture/native/model","input":"fixture history"}`)
	var result struct {
		ID string `json:"id"`
	}
	if first.Code != 200 || json.Unmarshal(first.Body.Bytes(), &result) != nil || result.ID == "" {
		t.Fatal("fixture response not stored", first.Code, first.Body.String())
	}
	for _, model := range []string{"glm-5.2", "codearts/native/model", "raccoon/native/model"} {
		body := fmt.Sprintf(`{"model":%q,"input":"continue","previous_response_id":%q}`, model, result.ID)
		response := fixtureHTTP(h, "POST", "/v1/responses", body)
		if response.Code != 400 || !strings.Contains(response.Body.String(), "previous_response_scope_mismatch") || calls != 1 {
			t.Fatalf("history crossed provider: %s status=%d calls=%d body=%s", model, response.Code, calls, response.Body.String())
		}
	}
	body := fmt.Sprintf(`{"model":"fixture/native/model","input":"continue","previous_response_id":%q}`, result.ID)
	if response := fixtureHTTP(h, "POST", "/v1/responses", body); response.Code != 200 || calls != 2 {
		t.Fatal("same-provider continuation failed", response.Code, response.Body.String())
	}
	for _, model := range []string{"glm-5.2", "codearts/native/model", "raccoon/native/model", "fixture/native/model"} {
		if h.providerHistoryOwner(map[string]any{"model": model}, "") != "" {
			t.Fatal("empty history owner acquired a namespace")
		}
	}
}

func TestFixtureProviderExplicitGroupGrantAcrossProtocols(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		for _, allowed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", path, allowed), func(t *testing.T) {
				h := newTestHandler(t, Config{AnthropicAPI: true})
				calls := 0
				installFixtureProvider(t, h.Handler, fixtureProvider(&calls))
				scope := requestScope{kind: "group", group: "other", keyID: "synthetic-fixture-key", providers: []string{"fixture"}}
				if allowed {
					scope.group = "fixture"
				}
				body := `{"model":"fixture/native/model","input":"hello","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`
				request := httptest.NewRequest("POST", path, strings.NewReader(body))
				request.Header.Set("Authorization", "Bearer synthetic-fixture-key")
				request = request.WithContext(context.WithValue(request.Context(), scopeKey{}, scope))
				recorder := httptest.NewRecorder()
				// Admission is deliberately injected here; persisted production
				// grants continue to reject the test-only provider identifier.
				switch path {
				case "/v1/responses":
					h.responses(recorder, request)
				case "/v1/messages":
					h.anthropicMessages(recorder, request)
				default:
					h.chatCompletions(recorder, request)
				}
				wantStatus, wantCalls := 403, 0
				if allowed {
					wantStatus, wantCalls = 200, 1
				}
				if recorder.Code != wantStatus || calls != wantCalls {
					t.Fatalf("group projection: status=%d calls=%d body=%s", recorder.Code, calls, recorder.Body.String())
				}
			})
		}
	}
}

func TestFixtureProviderRejectsToolHistoryWithoutDeclaredTools(t *testing.T) {
	h := newTestHandler(t, Config{})
	calls := 0
	installFixtureProvider(t, h.Handler, fixtureProvider(&calls))
	for _, body := range []string{
		`{"model":"fixture/native/model","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"call-1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call-1","content":"ok"}]}`,
		`{"model":"fixture/native/model","functions":[{"name":"f"}],"messages":[{"role":"user","content":"hello"}]}`,
		`{"model":"fixture/native/model","messages":[{"role":"assistant","content":null,"function_call":{"name":"f","arguments":"{}"}}]}`,
	} {
		response := fixtureHTTP(h, "POST", "/v1/chat/completions", body)
		if response.Code != 400 || calls != 0 {
			t.Fatalf("unsupported tool history reached fixture: status=%d calls=%d", response.Code, calls)
		}
	}
}

func TestFixtureProviderCannotReadLegacyHistory(t *testing.T) {
	h := newTestHandler(t, Config{})
	calls := 0
	installFixtureProvider(t, h.Handler, fixtureProvider(&calls))
	owner := h.testHistoryOwner()
	if h.providerHistoryOwner(map[string]any{"model": "codearts/native/model"}, owner) != owner {
		t.Fatal("CodeArts legacy history namespace changed")
	}
	if err := h.storeResponse("synthetic-legacy-history", historyMessages("legacy history"), "route", "", owner); err != nil {
		t.Fatal(err)
	}
	response := fixtureHTTP(h, "POST", "/v1/responses", `{"model":"fixture/native/model","input":"continue","previous_response_id":"synthetic-legacy-history"}`)
	if response.Code != 400 || !strings.Contains(response.Body.String(), "previous_response_scope_mismatch") || calls != 0 {
		t.Fatalf("legacy history leaked to fixture: status=%d calls=%d body=%s", response.Code, calls, response.Body.String())
	}
}
