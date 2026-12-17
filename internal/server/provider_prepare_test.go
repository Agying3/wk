package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/provider"
	"workbuddy2api/internal/providers/codearts"
	rc "workbuddy2api/internal/providers/raccoon"
	"workbuddy2api/internal/upstream"
)

func providerPreparationDoc(t *testing.T, model string) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(`{"model":"`+model+`","messages":[{"role":"system","content":"original"},{"role":"user","content":"hello"}],"conversation_id":"synthetic-prepare"}`), &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestProviderPreparationKeepsVendorBoundaries(t *testing.T) {
	up := upstream.New()
	up.ReasoningSummaryAuto = true
	up.RewriteSystem = func(doc map[string]any) error { doc["temperature"] = 0.25; return nil }
	h := newTestHandler(t, Config{Upstream: up})
	request := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	// Compare with the previous entry, including its configured RewriteSystem.
	legacy := providerPreparationDoc(t, "kimi-k3-1")
	want, err := h.preparePromptBody(legacy, request)
	if err != nil {
		t.Fatal(err)
	}
	doc := providerPreparationDoc(t, "kimi-k3-1")
	resolved, err := h.resolveSession(doc, request)
	if err != nil {
		t.Fatal(err)
	}
	got, err := h.prepareProviderRequest(provider.WorkBuddy, doc, withRequestSession(request, resolved), resolved)
	if err != nil || !bytes.Equal(got.Body, want) {
		t.Fatalf("WorkBuddy preparation drift: %v", err)
	}
	if !bytes.Contains(got.Body, []byte(`"temperature":0.25`)) {
		t.Fatal("legacy configured rewrite was skipped")
	}
	for _, id := range []string{provider.CodeArts, provider.Raccoon} {
		doc := providerPreparationDoc(t, id+"/kimi-k3-1")
		before, _ := json.Marshal(doc)
		if err := h.normalizeProviderTranscript(id, doc); err != nil {
			t.Fatal(err)
		}
		resolved, err := h.resolveSession(doc, request)
		if err != nil {
			t.Fatal(err)
		}
		prepared, err := h.prepareProviderRequest(id, doc, withRequestSession(request, resolved), resolved)
		if err != nil {
			t.Fatal(id, err)
		}
		if bytes.Contains(prepared.Body, []byte(`"temperature"`)) || bytes.Contains(prepared.Body, []byte(`"reasoning"`)) {
			t.Fatal("WorkBuddy-only preparation crossed provider", id)
		}
		if !bytes.Contains(prepared.Body, []byte(id+"/kimi-k3-1")) {
			t.Fatal("public model alias changed", id)
		}
		if id == provider.CodeArts {
			after, _ := json.Marshal(doc)
			if !bytes.Equal(before, after) {
				t.Fatal("CodeArts modified source history")
			}
		}
	}
}

func TestProviderPreparationErrorCompatibility(t *testing.T) {
	h := newTestHandler(t, Config{})
	request := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	for _, tc := range []struct {
		doc  map[string]any
		code string
	}{
		{map[string]any{}, "invalid_messages"},
		{map[string]any{"messages": []any{}}, "invalid_messages"},
		// A lone orphan is removed by the compatibility normalizer. A split
		// assistant batch with a mismatched result must be rejected.
		{map[string]any{"messages": []any{
			map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "expected"}}},
			map[string]any{"role": "assistant", "content": "fragment"},
			map[string]any{"role": "tool", "tool_call_id": "missing", "content": "answer"},
		}}, "invalid_tool_history"},
	} {
		err := h.normalizeProviderTranscript(provider.Raccoon, tc.doc)
		var failure *rc.Failure
		if !errors.As(err, &failure) || failure.Code != tc.code {
			t.Fatalf("Raccoon error=%v wanted=%s", err, tc.code)
		}
	}
	doc := providerPreparationDoc(t, "codearts/native")
	doc["messages"] = []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": "synthetic", "format": "wav"}}}}}
	_, err := h.prepareProviderRequest(provider.CodeArts, doc, request, requestSession{})
	if codearts.Classify(err).Code != "codearts_unsupported_content" {
		t.Fatal("unsupported CodeArts content changed classification", err)
	}
	doc = providerPreparationDoc(t, "codearts/native")
	doc["n"] = 2
	_, err = h.prepareProviderRequest(provider.CodeArts, doc, request, requestSession{})
	if !errors.Is(err, codeartsruntime.ErrModels) {
		t.Fatal("CodeArts option validation drift", err)
	}
}

func TestRaccoonReplayEvidenceDoesNotExpandRejection(t *testing.T) {
	for _, tc := range []struct {
		failure  *rc.Failure
		local    bool
		delivery accountpolicy.Delivery
		retry    bool
	}{
		{rc.Fail(502, "raccoon_network_error"), false, accountpolicy.Uncertain, false},
		{rc.Fail(429, "rate_limited"), false, accountpolicy.Uncertain, false},
		{rc.Fail(503, "authorization_required"), false, accountpolicy.Uncertain, false},
		{rc.Fail(503, "authorization_required"), true, accountpolicy.NotSent, true},
		{rc.Fail(503, "credential_unavailable"), true, accountpolicy.NotSent, true},
		{&rc.Failure{Status: 503, Code: "authorization_required", Rejected: true}, false, accountpolicy.Refused, true},
	} {
		delivery, retry := raccoonReplayEvidence(tc.failure, tc.local)
		if delivery != tc.delivery || retry != tc.retry {
			t.Fatalf("%s local=%t: delivery=%v retry=%t", tc.failure.Code, tc.local, delivery, retry)
		}
	}
}

func TestCodeArtsFailureProjectionUsesSafeGoldenCodes(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{codeartsruntime.ErrModels, 400, "codearts_model_not_permitted"},
		{codeartsruntime.ErrUnavailable, 503, "codearts_unavailable"},
		{codeartsruntime.ErrAuthority, 503, "codearts_unavailable"},
		{codeartsruntime.ErrRefreshUncertain, 503, "codearts_refresh_uncertain"},
		{&codearts.Error{Kind: codearts.KindInvalidRequest, Code: "codearts_unsupported_content"}, 400, "codearts_unsupported_content"},
		{errors.New("private synthetic failure"), 502, "codearts_upstream"},
	} {
		status, code, message := classifyCodeArtsFailure(tc.err)
		if status != tc.status || code != tc.code || strings.Contains(message, "private synthetic failure") {
			t.Fatalf("unexpected safe projection: %d %s %s", status, code, message)
		}
	}
}
