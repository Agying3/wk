package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

func tokenStatsUsageFrame(usage string) string {
	return "data: {\"choices\":[],\"usage\":" + usage + "}\n\n"
}

func TestTokenStatsIgnoreUsageAfterLogicalTerminal(t *testing.T) {
	before := tokenStatsUsageFrame(`{"prompt_tokens":1000,"completion_tokens":10,"prompt_cache_hit_tokens":900}`)
	after := tokenStatsUsageFrame(`{"prompt_tokens":10000,"completion_tokens":100,"prompt_cache_hit_tokens":9000}`)
	for _, terminal := range []string{
		"data: [DONE]\n\n",
		"data: {\"error\":{\"message\":\"fixture error\"}}\n\n",
		"data: {\"code\":11128,\"msg\":\"fixture error\"}\n\n",
		"data: {\"code\":\"11140\",\"error\":null}\n\n",
	} {
		wire := before + terminal + after
		stats := newChatStatsReaderSince(strings.NewReader(wire), time.Now())
		returned, err := io.ReadAll(stats)
		if err != nil || string(returned) != wire {
			t.Fatal("statistics changed raw bytes or read errors")
		}
		input, output, total, cached, _, _ := stats.UsageStats()
		if input != 1000 || output != 10 || total != 1010 || cached != 900 {
			t.Fatalf("post-terminal usage polluted counters: input=%d output=%d total=%d cached=%d", input, output, total, cached)
		}
	}
}

func TestTokenStatsKeepsUsageTailAfterFinishReason(t *testing.T) {
	wire := tokenStatsUsageFrame(`{"prompt_tokens":1000,"completion_tokens":10,"prompt_cache_hit_tokens":900}`) +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		tokenStatsUsageFrame(`{"input_tokens":1200,"output_tokens":12,"input_tokens_details":{"cached_tokens":0}}`) + "data: [DONE]\n\n"
	stats := newChatStatsReaderSince(strings.NewReader(wire), time.Now())
	if _, err := io.Copy(io.Discard, stats); err != nil {
		t.Fatal(err)
	}
	input, output, total, cached, _, _ := stats.UsageStats()
	if input != 1200 || output != 12 || total != 1212 || cached != 0 || !stats.CacheUsageKnown() {
		t.Fatalf("final snapshot was lost or added: input=%d output=%d total=%d cached=%d", input, output, total, cached)
	}
}

func TestTokenStatsLogOnlyUsageBeforeClientVisibleTerminal(t *testing.T) {
	before := "data: {\"id\":\"visible-usage-fixture\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n" +
		tokenStatsUsageFrame(`{"prompt_tokens":1000,"completion_tokens":10,"prompt_cache_hit_tokens":900}`)
	after := tokenStatsUsageFrame(`{"prompt_tokens":10000,"completion_tokens":100,"prompt_cache_hit_tokens":9000}`)
	for _, terminal := range []string{"data: [DONE]\n\n", "data: {\"code\":11128,\"msg\":\"fixture error\"}\n\n"} {
		for _, path := range []string{"/v1/chat/completions", "/v1/responses"} {
			// The bounded observer may read this entire body before the adapter
			// handles its first frame. Bytes after the terminal are not a second
			// completion and must not replace the first completion's statistics.
			up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, before + terminal + after, true })
			logs := &captureRequestLogStore{}
			h := newTestHandler(t, Config{Upstream: up, Pool: testPoolWith(&auth.Auth{UID: "visible-account", ExpiresAt: 9999999999}), RequestLogStore: logs})
			input := `"messages":[{"role":"user","content":"hi"}]`
			if path == "/v1/responses" {
				input = `"input":"hi"`
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"glm-5.2",`+input+`,"stream":true}`)))
			if rec.Code != 200 || len(logs.records) != 1 {
				t.Fatalf("status=%d records=%d", rec.Code, len(logs.records))
			}
			row := logs.records[0]
			if row.InputTokens != 1000 || row.OutputTokens != 10 || row.CacheReadTokens != 900 {
				t.Fatalf("invisible tail replaced logged counters: input=%d output=%d cached=%d", row.InputTokens, row.OutputTokens, row.CacheReadTokens)
			}
			if strings.Contains(rec.Body.String(), `10000`) || strings.Contains(rec.Body.String(), `9000`) {
				t.Fatal("adapter forwarded bytes after logical terminal")
			}
		}
	}
}

type tokenStatsMetrics struct{ requests, input, output, total, cached int64 }

func (m *tokenStatsMetrics) AddMetrics(requests, successes, failures, inputTokens, outputTokens, totalTokens, cacheRead, cacheWrite, toolCalls, ttfbMillis, ttfbSamples, latencyMillis, lastRequestUnix int64) error {
	m.requests += requests
	m.input += inputTokens
	m.output += outputTokens
	m.total += totalTokens
	m.cached += cacheRead
	return nil
}

func (m *tokenStatsMetrics) SnapshotMetrics() map[string]any { return map[string]any{} }

func TestTokenStatsRepeatedSnapshotsAndRetryRecordOneCompletion(t *testing.T) {
	wire := "data: {\"id\":\"token-stats-fixture\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n" +
		strings.Repeat(tokenStatsUsageFrame(`{"prompt_tokens":1000,"completion_tokens":10,"prompt_cache_hit_tokens":900}`), 10) +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	for _, mode := range []struct {
		name, path, input string
		stream, raw       bool
	}{
		{"chat_sync", "/v1/chat/completions", `"messages":[{"role":"user","content":"hi"}]`, false, false},
		{"chat_stream", "/v1/chat/completions", `"messages":[{"role":"user","content":"hi"}]`, true, false},
		{"chat_raw", "/v1/chat/completions", `"messages":[{"role":"user","content":"hi"}]`, true, true},
		{"responses_sync", "/v1/responses", `"input":"hi"`, false, false},
		{"responses_stream", "/v1/responses", `"input":"hi"`, true, false},
		{"anthropic_sync", "/v1/messages", `"max_tokens":100,"messages":[{"role":"user","content":"hi"}]`, false, false},
		{"anthropic_stream", "/v1/messages", `"max_tokens":100,"messages":[{"role":"user","content":"hi"}]`, true, false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			attempts := 0
			up := newFakeUpstream(t, func(string) (int, string, bool) {
				attempts++
				if attempts == 1 {
					// A retry needs proof of rejection. A 5xx can follow a completed inference.
					return 401, `{"message":"authorization required"}`, false
				}
				return 200, wire, true
			})
			logs, metrics := &captureRequestLogStore{}, &tokenStatsMetrics{}
			h := newTestHandler(t, Config{AnthropicAPI: true, MaxRotate: 2, Passthrough: mode.raw, Upstream: up,
				Pool:            testPoolWith(&auth.Auth{UID: "token-account-a", ExpiresAt: 9999999999}, &auth.Auth{UID: "token-account-b", ExpiresAt: 9999999999}),
				RequestLogStore: logs, MetricsStore: metrics})
			stream := "false"
			if mode.stream {
				stream = "true"
			}
			req := `{"model":"glm-5.2",` + mode.input + `,"stream":` + stream + `}`
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, mode.path, strings.NewReader(req)))
			if rec.Code != 200 || attempts != 2 || len(logs.records) != 1 {
				t.Fatalf("completion/retry count: status=%d attempts=%d logs=%d body=%s", rec.Code, attempts, len(logs.records), rec.Body.String())
			}
			row := logs.records[0]
			if row.InputTokens != 1000 || row.OutputTokens != 10 || row.TotalTokens != 1010 || row.CacheReadTokens != 900 {
				t.Fatalf("repeated snapshots inflated persisted usage: %d/%d/%d cached=%d", row.InputTokens, row.OutputTokens, row.TotalTokens, row.CacheReadTokens)
			}
			if *metrics != (tokenStatsMetrics{requests: 1, input: 1000, output: 10, total: 1010, cached: 900}) {
				t.Fatalf("completion metrics were recorded twice: %+v", metrics)
			}
			if mode.path == "/v1/messages" {
				// Anthropic counters partition total input. The WB log deliberately
				// retains 1000 total input, while the wire reports 100 uncached +
				// 900 cached. Comparing uncached input alone produces a 10x ratio.
				var usage map[string]any
				if mode.stream {
					for _, line := range strings.Split(rec.Body.String(), "\n") {
						if strings.HasPrefix(line, "data: ") {
							var event map[string]any
							if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event) == nil && event["type"] == "message_delta" {
								usage, _ = event["usage"].(map[string]any)
							}
						}
					}
				} else {
					var message map[string]any
					if err := json.Unmarshal(rec.Body.Bytes(), &message); err != nil {
						t.Fatal(err)
					}
					usage, _ = message["usage"].(map[string]any)
				}
				if usage["input_tokens"] != float64(100) || usage["cache_read_input_tokens"] != float64(900) {
					t.Fatalf("Anthropic input partition changed: %v", usage)
				}
			}
		})
	}
}
