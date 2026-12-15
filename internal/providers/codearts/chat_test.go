package codearts

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestChatSignsExactlyTransmittedBytesIncludingBenefit(t *testing.T) {
	const finalJSON = `{"chat_id":"chat-stable","messages":[{"role":"user","content":"你好 \u003c\u0026\u003e"}],"model":"native-model","prompt_cache_key":"chat-stable","stream":true,"stream_options":{"include_usage":true},"temperature":0.25,"tool_stream":true,"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`
	const stream = "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != finalJSON {
			t.Errorf("unexpected final JSON: %s", body)
		}
		digest := sha256.Sum256(body)
		bodyHash := hex.EncodeToString(digest[:])
		if r.Header.Get("X-Sdk-Content-Sha256") != bodyHash || r.Header.Get("Maas_Type") != "benefit" ||
			r.Header.Get("X-Auth-Token") != "test-security" || r.Header.Get("X-Security-Token") != "test-security" ||
			r.Header.Get("Chat-Id") != "chat-stable" || r.Header.Get("Session-Id") != "session-stable" {
			t.Error("signed authentication/routing headers missing")
		}
		// Independently construct the expected SDK canonical string. The
		// transport-added User-Agent/Accept-Encoding and routing IDs are not
		// signed; all authentication and benefit-routing headers are signed.
		const names = "accept;app-id;content-type;host;is_confidential;maas_type;x-auth-token;x-language;x-sdk-content-sha256;x-sdk-date;x-security-token;x-snap-traceid"
		headers := "accept:text/event-stream\napp-id:CodeAgent3.0\ncontent-type:application/json\nhost:" + r.Host +
			"\nis_confidential:false\nmaas_type:benefit\nx-auth-token:test-security\nx-language:zh-cn\nx-sdk-content-sha256:" + bodyHash +
			"\nx-sdk-date:20261208T010203Z\nx-security-token:test-security\nx-snap-traceid:trace-stable\n"
		canonical := "POST\n/chat/\n\n" + headers + "\n" + names + "\n" + bodyHash
		canonicalHash := sha256.Sum256([]byte(canonical))
		toSign := "SDK-HMAC-SHA256\n20261208T010203Z\n" + hex.EncodeToString(canonicalHash[:])
		mac := hmac.New(sha256.New, []byte("test-sk"))
		_, _ = mac.Write([]byte(toSign))
		expectedAuth := "SDK-HMAC-SHA256 Access=test-ak, SignedHeaders=" + names + ", Signature=" + hex.EncodeToString(mac.Sum(nil))
		if r.Header.Get("Authorization") != expectedAuth {
			t.Error("SDK signature does not authenticate the actual bytes and benefit header")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	defer server.Close()
	client := testClient(t, server, Config{})
	body, err := client.ChatStream(context.Background(), testCredential(t), ChatRequest{
		Model: "native-model", Messages: json.RawMessage(`[{"role":"user","content":"你好 <&>"}]`),
		Tools:   json.RawMessage(`[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]`),
		Options: map[string]json.RawMessage{"temperature": json.RawMessage("0.25")},
		ChatID:  "chat-stable", SessionID: "session-stable", TraceID: "trace-stable", Benefit: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	got, err := io.ReadAll(body)
	if err != nil || string(got) != stream {
		t.Fatal("preflight did not replay the exact complete SSE bytes")
	}
}

func TestChatOmitsNullOptionalTools(t *testing.T) {
	for _, null := range []string{"null", " \n\t null \r\n"} {
		t.Run(null, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				if json.NewDecoder(r.Body).Decode(&body) != nil {
					t.Error("request body is invalid")
				}
				if _, exists := body["tools"]; exists {
					t.Error("null tools was forwarded instead of omitted")
				}
				if _, exists := body["tool_choice"]; exists {
					t.Error("null tool_choice was forwarded instead of omitted")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}))
			defer server.Close()
			client := testClient(t, server, Config{})
			body, err := client.ChatStream(context.Background(), testCredential(t), ChatRequest{
				Model: "model", Messages: json.RawMessage(`[]`), Tools: json.RawMessage(null), ToolChoice: json.RawMessage(null),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer body.Close()
		})
	}
}

func TestSSEErrorAfterRoleIsClassifiedBeforeOutput(t *testing.T) {
	cases := []struct {
		name, payload string
		kind          ErrorKind
		code          string
		scope         ErrorScope
	}{
		{"queue", `{"error":{"code":"TM.00001041","message":"queue full private-detail"}}`, KindQueue, "TM.00001041", ScopeAccount},
		{"model", `{"error_code":"TM.000010051","error_msg":"private-detail"}`, KindModelPermission, "TM.000010051", ScopeAccountModel},
		{"signature", `{"error_code":"APIG.0301","error_msg":"SignatureDoesNotMatch private-detail"}`, KindSignature, "APIG.0301", ScopeRequest},
		{"binding", `{"error":"InvalidDPoPHeader","error_msg":"private-detail"}`, KindDPoPBinding, "InvalidDPoPHeader", ScopeAccount},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: "+item.payload+"\n\n")
			}))
			defer server.Close()
			client := testClient(t, server, Config{})
			body, err := client.ChatStream(context.Background(), testCredential(t), ChatRequest{Model: "model", Messages: json.RawMessage(`[]`)})
			if body != nil || err == nil {
				t.Fatal("embedded SSE error escaped preflight")
			}
			got := Classify(err)
			if got.Kind != item.kind || got.Code != item.code || got.Scope != item.scope {
				t.Fatalf("wrong class: %+v", got)
			}
			if strings.Contains(err.Error(), "private-detail") {
				t.Fatal("upstream message escaped in Error")
			}
		})
	}
}

func TestSSEAfterVisibleOutputIsPassedWithoutReplay(t *testing.T) {
	stream := "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"lookup\",\"arguments\":\"\"}}]}}]}\n\ndata: {\"error_code\":\"TM.00001041\"}\n\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	defer server.Close()
	client := testClient(t, server, Config{})
	body, err := client.ChatStream(context.Background(), testCredential(t), ChatRequest{Model: "model", Messages: json.RawMessage(`[]`)})
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	got, _ := io.ReadAll(body)
	if string(got) != stream {
		t.Fatal("SSE changed after visible tool output")
	}
}

func TestParseLateSSEErrorRetainsCodeWithoutUpstreamSecrets(t *testing.T) {
	if ParseStreamError([]byte(`{"choices":[{"delta":{"content":"hello"}}]}`)) != nil || ParseStreamError([]byte("[DONE]")) != nil {
		t.Fatal("ordinary late frame was classified as an error")
	}
	err := ParseStreamError([]byte(`{"error":{"code":"TM.000010051","message":"test-security old-refresh-token private-detail"}}`))
	if err == nil || Classify(err).Code != "TM.000010051" || Classify(err).Scope != ScopeAccountModel {
		t.Fatal("late string business error not classified")
	}
	for _, secret := range []string{"test-security", "old-refresh-token", "private-detail"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatal("late error leaks upstream message")
		}
	}
}

func TestSSEPreflightBoundsBytesAndTime(t *testing.T) {
	t.Run("bytes", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ": "+strings.Repeat("x", 4096))
		}))
		defer server.Close()
		client := testClient(t, server, Config{PreflightLimit: 1024})
		body, err := client.ChatStream(context.Background(), testCredential(t), ChatRequest{Model: "model", Messages: json.RawMessage(`[]`)})
		if body != nil || Classify(err).Kind != KindProtocol {
			t.Fatal("unbounded SSE prefix accepted")
		}
	})
	t.Run("time", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		defer server.Close()
		client := testClient(t, server, Config{PreflightTimeout: 20 * time.Millisecond})
		body, err := client.ChatStream(context.Background(), testCredential(t), ChatRequest{Model: "model", Messages: json.RawMessage(`[]`)})
		if body != nil || Classify(err).Kind != KindTimeout {
			t.Fatal("stalled preflight has no deadline")
		}
	})
}

func TestVerifySubjectOnlyUsesAuthenticatedIdentity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/identity" || r.Method != "GET" || !strings.HasPrefix(r.Header.Get("Authorization"), "SDK-HMAC-SHA256 ") || r.Header.Get("X-Security-Token") == "" {
			t.Error("identity request was not signed")
		}
		_, _ = io.WriteString(w, `{"account_id":"tenant-one","principal_id":"subject-one","principal_urn":"do-not-trust-for-display"}`)
	}))
	defer server.Close()
	client := testClient(t, server, Config{})
	identity, err := client.VerifySubject(context.Background(), testCredential(t))
	if err != nil || identity.Subject != "subject-one" || identity.Tenant != "tenant-one" || identity.Scope == "" {
		t.Fatal("verified subject missing")
	}
}
