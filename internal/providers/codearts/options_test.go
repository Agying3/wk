package codearts

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestNormalizeChatOptionsPreservesWhitelistAndAlias(t *testing.T) {
	input := map[string]json.RawMessage{
		"max_completion_tokens": json.RawMessage("1024"), "temperature": json.RawMessage("0.2"), "top_p": json.RawMessage("0.9"),
		"reasoning_effort": json.RawMessage(`"high"`), "parallel_tool_calls": json.RawMessage("true"), "stop": json.RawMessage(`["stop"]`),
		"seed": json.RawMessage("-2"), "presence_penalty": json.RawMessage("0.5"), "frequency_penalty": json.RawMessage("-0.5"),
	}
	out, err := NormalizeChatOptions(input)
	if err != nil {
		t.Fatal(err)
	}
	if string(out["max_tokens"]) != "1024" || len(out) != 9 || out["max_completion_tokens"] != nil {
		t.Fatal("legacy whitelist or alias lost")
	}
	out["temperature"][0] = '1'
	if string(input["temperature"]) != "0.2" {
		t.Fatal("normalization aliases input")
	}
	for _, canonical := range []string{"64", "null"} {
		out, err = NormalizeChatOptions(map[string]json.RawMessage{"max_tokens": json.RawMessage(canonical), "max_completion_tokens": json.RawMessage("128")})
		if err != nil || string(out["max_tokens"]) != canonical {
			t.Fatal("canonical token limit did not win")
		}
	}
}

func TestUnsupportedAndMalformedOptionsFailBeforeAnySend(t *testing.T) {
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer s.Close()
	c := testClient(t, s, Config{})
	cred := testCredential(t)
	for _, options := range []map[string]json.RawMessage{
		{"response_format": json.RawMessage(`{"type":"json_schema"}`)},
		{"private-unknown-key": json.RawMessage(`"private-secret"`)},
		{"max_tokens": json.RawMessage(`"1024"`)}, {"parallel_tool_calls": json.RawMessage(`"true"`)},
		{"top_p": json.RawMessage(`{}`)}, {"stop": json.RawMessage(`[1]`)},
	} {
		if err := ValidateChatOptions(options); err == nil {
			t.Fatal("invalid options accepted by early validation")
		}
		stream, err := c.ChatStream(context.Background(), cred, ChatRequest{Model: "model", Messages: json.RawMessage(`[]`), Options: options})
		if stream != nil || err == nil || Classify(err).Kind != KindInvalidRequest || strings.Contains(err.Error(), "private") {
			t.Fatal("invalid parameter reached transport or leaked input")
		}
	}
	if calls.Load() != 0 {
		t.Fatal("unsupported parameters consumed a request")
	}
}

func TestNormalizedAliasIsSignedAsActualMaxTokens(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "max_completion_tokens") || !strings.Contains(string(body), `"max_tokens":128`) || r.Header.Get("X-Sdk-Content-Sha256") != sha256Hex(body) {
			t.Error("alias transformed after signing or lost")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer s.Close()
	body, err := testClient(t, s, Config{}).ChatStream(context.Background(), testCredential(t), ChatRequest{Model: "model", Messages: json.RawMessage(`[]`), Options: map[string]json.RawMessage{"max_completion_tokens": json.RawMessage("128")}})
	if err != nil {
		t.Fatal(err)
	}
	body.Close()
}

func TestUnsupportedNativeMediaStillRejected(t *testing.T) {
	for _, kind := range []string{"input_audio", "video_url", "input_file"} {
		raw, _ := json.Marshal([]any{map[string]any{"role": "user", "content": []any{map[string]any{"type": kind, "data": "private-content"}}}})
		_, err := NormalizeMessages(raw)
		if err == nil || Classify(err).Kind != KindInvalidRequest || strings.Contains(err.Error(), "private") {
			t.Fatal("unverified media protocol silently passed through")
		}
	}
}
