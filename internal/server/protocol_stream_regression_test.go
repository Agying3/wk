package server

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

func TestResponsesNormalizesCompactSSEWithGlobalPassthrough(t *testing.T) {
	for _, raw := range []bool{false, true} {
		for _, newline := range []string{"\n", "\r\n"} {
			wire := "data:{\"id\":\"compact-fixture\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}" + newline + newline +
				"data:[DONE]" + newline + newline
			up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, wire, true })
			h := newTestHandler(t, Config{Pool: testPoolWith(&auth.Auth{UID: "compact-account", ExpiresAt: 9999999999}), Upstream: up, Passthrough: raw})
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"glm-5.2","input":"hi","stream":true}`))
			// An explicit per-request opt-in cannot bypass Responses normalization.
			req.Header.Set("X-WorkBuddy-Passthrough", "true")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			body := rec.Body.String()
			if rec.Code != 200 || !strings.Contains(body, "response.completed") || !strings.Contains(body, "hello") {
				t.Fatalf("raw=%t CRLF=%t status=%d body=%s", raw, newline != "\n", rec.Code, body)
			}
			if len(h.responseHistory) != 1 || strings.Count(body, "data: [DONE]") != 1 {
				t.Fatalf("successful response missing history or terminator: %s", body)
			}
			if raw {
				chat := httptest.NewRecorder()
				h.ServeHTTP(chat, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"stream":true}`)))
				if chat.Body.String() != wire {
					t.Fatal("Responses override changed ordinary Chat raw passthrough")
				}
			}
		}
	}
}

func TestProtocolBusinessErrorCannotCompleteOrStoreHistory(t *testing.T) {
	wire := "data: {\"id\":\"failed-fixture\",\"choices\":[{\"delta\":{\"content\":\"before-error\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"code\":11128,\"msg\":\"blocked-fixture\"}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"after-error\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	for _, tc := range []struct{ path, input, success, failure string }{
		{"/v1/chat/completions", `"messages":[{"role":"user","content":"hi"}]`, "", `"error"`},
		{"/v1/responses", `"input":"hi"`, "response.completed", "response.failed"},
		{"/v1/messages", `"max_tokens":100,"messages":[{"role":"user","content":"hi"}]`, "event: message_stop", "event: error"},
	} {
		for _, stream := range []bool{false, true} {
			up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, wire, true })
			h := newTestHandler(t, Config{AnthropicAPI: true, Pool: testPoolWith(&auth.Auth{UID: "error-account", ExpiresAt: 9999999999}), Upstream: up})
			flag := "false"
			if stream {
				flag = "true"
			}
			request := `{"model":"glm-5.2",` + tc.input + `,"stream":` + flag + `}`
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(request)))
			body := rec.Body.String()
			if stream {
				if rec.Code != 200 || !strings.Contains(body, tc.failure) || (tc.success != "" && strings.Contains(body, tc.success)) {
					t.Fatalf("path=%s streaming error was not terminal: %d %s", tc.path, rec.Code, body)
				}
				if !strings.Contains(body, "before-error") {
					t.Fatal("stream dropped content produced before the error")
				}
			} else if rec.Code != http.StatusBadGateway || !strings.Contains(body, `"error"`) {
				t.Fatalf("path=%s swallowed aggregate error: %d %s", tc.path, rec.Code, body)
			}
			if !strings.Contains(body, "blocked-fixture") || strings.Contains(body, "after-error") || len(h.responseHistory) != 0 {
				t.Fatalf("path=%s stream=%t error was hidden or saved: %s", tc.path, stream, body)
			}
		}
	}
}

func TestResponsesRejectsAggregateToolTruncationWithoutHistory(t *testing.T) {
	for _, ending := range []string{"", "data: [DONE]\n\n"} {
		wire := "data: {\"id\":\"truncated-fixture\",\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c\",\"type\":\"function\",\"function\":{\"name\":\"f\",\"arguments\":\"{\\\"x\\\":\"}}]}}]}\n\n" + ending
		up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, wire, true })
		h := newTestHandler(t, Config{Pool: testPoolWith(&auth.Auth{UID: "truncated-account", ExpiresAt: 9999999999}), Upstream: up})
		rec := doResponsesRequest(h, `{"model":"glm-5.2","input":"hi"}`)
		if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "truncated tool call") || len(h.responseHistory) != 0 {
			t.Fatalf("truncated tool was accepted or saved: %d %s", rec.Code, rec.Body.String())
		}
	}
}

type statsLazyReader struct{ remaining, read int }

func (r *statsLazyReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.remaining)
	for i := range p[:n] {
		p[i] = 'x'
	}
	r.remaining -= n
	r.read += n
	return n, nil
}

func TestChatStatsReaderDoesNotReadAheadToNewline(t *testing.T) {
	source := &statsLazyReader{remaining: 16 << 20}
	stats := newChatStatsReaderSince(source, time.Now())
	buf := make([]byte, 64)
	n, err := stats.Read(buf)
	if err != nil || n != len(buf) || source.read != len(buf) {
		t.Fatalf("small read pulled an entire unterminated line: n=%d consumed=%d err=%v", n, source.read, err)
	}
}

func TestChatStatsReaderPreservesDownstreamFrameLimit(t *testing.T) {
	source := &statsLazyReader{remaining: 16 << 20}
	stats := newChatStatsReaderSince(source, time.Now())
	err := upstream.Stream(httptest.NewRecorder(), stats)
	if err == nil || !strings.Contains(err.Error(), "frame exceeds maximum size") {
		t.Fatalf("expected downstream frame limit, got %v", err)
	}
	if source.read > (1<<20)+(8<<10) {
		t.Fatalf("statistics bypassed downstream limit: consumed=%d", source.read)
	}
}

func TestChatStatsReaderSkipsOversizedObservationAndResumes(t *testing.T) {
	const oversized = maxChatStatsLineBytes + 32
	tail := "\ndata: {\"id\":\"after-large-line\",\"usage\":{\"completion_tokens\":9}}\n\n"
	stats := newChatStatsReaderSince(io.MultiReader(&statsLazyReader{remaining: oversized}, strings.NewReader(tail)), time.Now())
	n, err := io.Copy(io.Discard, stats)
	if err != nil || n != int64(oversized+len(tail)) {
		t.Fatalf("raw bytes were dropped or changed: n=%d err=%v", n, err)
	}
	if tokens, ok := stats.Tokens(); !ok || tokens != 9 || stats.ResponseID() != "after-large-line" {
		t.Fatal("statistics did not resume after oversized line")
	}
}

type statsDataErrorReader struct {
	data []byte
	err  error
}

func (r *statsDataErrorReader) Read(p []byte) (int, error) {
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, r.err
	}
	return n, nil
}

func TestChatStatsReaderPreservesDataAndSameReadError(t *testing.T) {
	wire := `data: {"id":"stats-fixture","usage":{"completion_tokens":7}}`
	wantErr := errors.New("fixture read failure")
	stats := newChatStatsReaderSince(&statsDataErrorReader{data: []byte(wire), err: wantErr}, time.Now())
	buf := make([]byte, len(wire)+10)
	n, err := stats.Read(buf)
	if n != len(wire) || string(buf[:n]) != wire || !errors.Is(err, wantErr) {
		t.Fatalf("reader changed data/error: n=%d err=%v", n, err)
	}
	if tokens, ok := stats.Tokens(); !ok || tokens != 7 || stats.ResponseID() != "stats-fixture" {
		t.Fatal("unterminated final line lost statistics")
	}
}
