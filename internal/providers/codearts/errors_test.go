package codearts

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUnknownUnauthorizedDoesNotRequestRefresh(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `<html>WAF denied private-security-detail</html>`)
	}))
	defer server.Close()
	client := testClient(t, server, Config{})
	body, err := client.ChatStream(context.Background(), testCredential(t), ChatRequest{Model: "model", Messages: json.RawMessage(`[]`)})
	if body != nil || err == nil {
		t.Fatal("unknown 401 was accepted")
	}
	got := Classify(err)
	if got.Kind != KindUpstream || got.Action != ActionNone || got.HTTPStatus != http.StatusUnauthorized {
		t.Fatalf("unknown 401 requested credential recovery: %+v", got)
	}
	if strings.Contains(err.Error(), "private-security-detail") {
		t.Fatal("upstream body escaped in Error")
	}
}

func TestExplicitTokenExpiryRequestsRefresh(t *testing.T) {
	for _, payload := range []string{
		`{"error_code":"ExpiredToken","error_msg":"private-security-detail"}`,
		`{"error":{"message":"token expired private-security-detail"}}`,
	} {
		t.Run(payload, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, payload)
			}))
			defer server.Close()
			client := testClient(t, server, Config{})
			body, err := client.ChatStream(context.Background(), testCredential(t), ChatRequest{Model: "model", Messages: json.RawMessage(`[]`)})
			if body != nil || err == nil {
				t.Fatal("expired credential was accepted")
			}
			got := Classify(err)
			if got.Kind != KindAuthExpired || got.Action != ActionRefresh || got.Scope != ScopeAccount {
				t.Fatalf("explicit expiry was not refreshable: %+v", got)
			}
			if strings.Contains(err.Error(), "private-security-detail") {
				t.Fatal("upstream message escaped in Error")
			}
		})
	}
}

func TestImageUpstreamRejectionsAreRequestScoped(t *testing.T) {
	for _, tc := range []struct {
		code, message, wantCode string
	}{
		{"InferHub.001001020", "The request model is not multimodal", "codearts_model_not_multimodal"},
		{"InferHub.001001020.406", "private diagnostic", "codearts_model_not_multimodal"},
		{"InferHub.001001046", "multimodal content incorrect", "codearts_invalid_image"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotAcceptable)
				_ = json.NewEncoder(w).Encode(map[string]string{"error_code": tc.code, "error_msg": tc.message + " private-image-secret"})
			}))
			defer server.Close()
			client := testClient(t, server, Config{})
			stream, err := client.ChatStream(context.Background(), testCredential(t), ChatRequest{Model: "text-model", Messages: json.RawMessage(`[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.invalid/image.png"}}]}]`)})
			if stream != nil || err == nil {
				t.Fatal("upstream image rejection was accepted")
			}
			class := Classify(err)
			if class.Kind != KindInvalidRequest || class.Code != tc.wantCode || class.Scope != ScopeRequest || class.Action != ActionFixRequest || strings.Contains(err.Error(), "private-image-secret") {
				t.Fatalf("image rejection changed account state or exposed private data: %+v", class)
			}
		})
	}
}
