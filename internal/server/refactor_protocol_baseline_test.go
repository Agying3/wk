package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

// These fixtures pin the WT-04 compatibility differences at 6082c61. A clean
// EOF after text is intentionally distinct from an upstream completion marker.
func refactorProtocolTextEOF() string {
	return strings.SplitN(sseOK, "\n\n", 2)[0] + "\n\n"
}

type refactorProtocolHistoryStore struct {
	writes  int
	fail    bool
	records map[string][]byte
}

func (*refactorProtocolHistoryStore) ResponseHistoryOnDisk() bool { return true }
func (s *refactorProtocolHistoryStore) PersistResponse(id string, raw []byte, _ time.Duration) (bool, error) {
	s.writes++
	if s.fail {
		return false, errors.New("synthetic private persistence detail")
	}
	s.records[id] = append([]byte(nil), raw...)
	return true, nil
}
func (s *refactorProtocolHistoryStore) SaveResponse(id string, raw []byte, ttl time.Duration) {
	_, _ = s.PersistResponse(id, raw, ttl)
}
func (s *refactorProtocolHistoryStore) LoadResponse(id string) ([]byte, bool) {
	raw, ok := s.records[id]
	return raw, ok
}

func refactorProtocolFixture(t *testing.T, payload string, historyFails bool) (authedHandler, *refactorProtocolHistoryStore, *atomic.Int32) {
	t.Helper()
	sends := new(atomic.Int32)
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		sends.Add(1)
		return http.StatusOK, payload, true
	})
	store := &refactorProtocolHistoryStore{fail: historyFails, records: make(map[string][]byte)}
	h := newTestHandler(t, Config{
		AnthropicAPI: true, Upstream: up, ResponseStore: store, MaxRotate: 3,
		Pool: testPoolWith(
			&auth.Auth{UID: "baseline-one", AccessToken: "synthetic-one", ExpiresAt: 9999999999},
			&auth.Auth{UID: "baseline-two", AccessToken: "synthetic-two", ExpiresAt: 9999999999},
		),
	})
	return h, store, sends
}

func refactorProtocolRequest(protocol string, stream bool) *http.Request {
	path := "/v1/chat/completions"
	body := `"messages":[{"role":"user","content":"synthetic baseline"}]`
	if protocol == "responses" {
		path, body = "/v1/responses", `"input":"synthetic baseline"`
	} else if protocol == "anthropic" {
		path, body = "/v1/messages", `"max_tokens":64,`+body
	}
	return httptest.NewRequest(http.MethodPost, path, strings.NewReader(fmt.Sprintf(`{"model":"glm-5.2","stream":%t,%s}`, stream, body)))
}

func refactorProtocolNoReplayOrLease(t *testing.T, h authedHandler, sends *atomic.Int32) {
	t.Helper()
	if sends.Load() != 1 {
		t.Fatalf("actual upstream sends=%d, want exactly one despite spare account and retry budget", sends.Load())
	}
	for _, account := range h.cfg.Pool.List() {
		if account.InFlight != 0 {
			t.Fatalf("account %s retained an inference lease", account.UID)
		}
	}
}

func refactorProtocolResponse(t *testing.T, rec *httptest.ResponseRecorder, stream bool) map[string]any {
	t.Helper()
	if stream {
		var response map[string]any
		completed := 0
		for _, event := range responseOrderEvents(t, rec.Body.String()) {
			if event.name == "response.completed" {
				completed++
				response, _ = event.data["response"].(map[string]any)
			}
			if event.name == "response.failed" || event.name == "response.incomplete" {
				t.Fatalf("unexpected business terminal: %s", rec.Body)
			}
		}
		if completed != 1 || strings.Count(rec.Body.String(), "data: [DONE]") != 1 {
			t.Fatalf("expected one completion and one transport sentinel: %s", rec.Body)
		}
		return response
	}
	var response map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response
}

func refactorProtocolHistory(t *testing.T, h authedHandler, store *refactorProtocolHistoryStore, want int) {
	t.Helper()
	if store.writes != want || len(store.records) != want || len(h.responseHistory) != want {
		t.Fatalf("history writes=%d durable=%d cache=%d, want %d", store.writes, len(store.records), len(h.responseHistory), want)
	}
	if want == 0 {
		return
	}
	messages, _, err := h.readResponseHistory("chatcmpl-1", h.testHistoryOwner())
	if err != nil || len(messages) != 2 || messages[1]["role"] != "assistant" || messages[1]["content"] != "你好" {
		t.Fatalf("persisted response is not the single expected turn: messages=%v err=%v", messages, err)
	}
}

func TestRefactorProtocolCleanEOFBaseline(t *testing.T) {
	// The second input is a success control for every protocol/mode, so an EOF
	// error cannot pass merely because the fixture or endpoint never succeeds.
	for _, explicitEnd := range []bool{false, true} {
		for _, protocol := range []string{"chat", "responses", "anthropic"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%t/explicit_end=%t", protocol, stream, explicitEnd), func(t *testing.T) {
					payload := refactorProtocolTextEOF()
					if explicitEnd {
						payload = sseOK
					}
					h, store, sends := refactorProtocolFixture(t, payload, false)
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, refactorProtocolRequest(protocol, stream))
					refactorProtocolNoReplayOrLease(t, h, sends)
					body := rec.Body.String()
					wantCode := http.StatusOK
					if !explicitEnd && !stream {
						wantCode = http.StatusBadGateway
					}
					if rec.Code != wantCode {
						t.Fatalf("HTTP=%d want=%d body=%s", rec.Code, wantCode, body)
					}
					wantHistory := 0
					if rec.Code == http.StatusOK {
						if !strings.Contains(body, "你好") {
							t.Fatalf("text lost: %s", body)
						}
						switch protocol {
						case "chat":
							if stream && (strings.Count(body, "data: [DONE]") != 1 || strings.Contains(body, `"error"`)) {
								t.Fatalf("Chat should normalize text EOF to one sentinel: %s", body)
							}
						case "responses":
							response := refactorProtocolResponse(t, rec, stream)
							if response["id"] != "chatcmpl-1" || response["status"] != "completed" || response["output_text"] != "你好" || response["history_error"] != nil {
								t.Fatalf("Responses completion changed: %v", response)
							}
							wantHistory = 1
						case "anthropic":
							if stream {
								wantStop, wantError := 0, 1
								if explicitEnd {
									wantStop, wantError = 1, 0
								}
								if strings.Count(body, "event: message_stop\n") != wantStop || strings.Count(body, "event: error\n") != wantError {
									t.Fatalf("Anthropic completion/error boundary changed: %s", body)
								}
								if !explicitEnd && !strings.Contains(body, "upstream stream interrupted") {
									t.Fatalf("missing interruption reason: %s", body)
								}
							}
						}
					} else if !strings.Contains(body, "upstream stream ended before completion") || !strings.Contains(body, `"error"`) {
						t.Fatalf("aggregate EOF failure lost: %s", body)
					}
					refactorProtocolHistory(t, h, store, wantHistory)
				})
			}
		}
	}
}

func TestRefactorProtocolBusinessErrorNeverStoresHistory(t *testing.T) {
	// A transport sentinel after a late business error must not turn partial
	// text into a successful response or a resumable conversation.
	payload := refactorProtocolTextEOF() + "data: " + `{"error":{"type":"upstream_error","code":"synthetic_failure","message":"synthetic business failure"}}` + "\n\ndata: [DONE]\n\n"
	for _, protocol := range []string{"chat", "responses", "anthropic"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", protocol, stream), func(t *testing.T) {
				h, store, sends := refactorProtocolFixture(t, payload, false)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, refactorProtocolRequest(protocol, stream))
				refactorProtocolNoReplayOrLease(t, h, sends)
				refactorProtocolHistory(t, h, store, 0)
				body := rec.Body.String()
				wantCode := http.StatusBadGateway
				if stream {
					wantCode = http.StatusOK
				}
				if rec.Code != wantCode || !strings.Contains(body, "synthetic business failure") {
					t.Fatalf("business error lost: HTTP=%d body=%s", rec.Code, body)
				}
				if stream {
					switch protocol {
					case "chat":
						if strings.Count(body, `"error":`) != 1 || strings.Count(body, "data: [DONE]") != 1 {
							t.Fatalf("Chat error transport boundary changed: %s", body)
						}
					case "responses":
						if strings.Count(body, "event: response.failed\n") != 1 || strings.Contains(body, "event: response.completed\n") || strings.Count(body, "data: [DONE]") != 1 {
							t.Fatalf("Responses error became successful: %s", body)
						}
					case "anthropic":
						if strings.Count(body, "event: error\n") != 1 || strings.Contains(body, "event: message_stop\n") {
							t.Fatalf("Anthropic error became successful: %s", body)
						}
					}
				}
			})
		}
	}
}

func TestRefactorResponsesHistoryFailureDoesNotReplay(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, explicitEnd := range []bool{false, true} {
			// Non-stream text EOF fails aggregation before persistence is tried.
			if !stream && !explicitEnd {
				continue
			}
			t.Run(fmt.Sprintf("stream=%t/explicit_end=%t", stream, explicitEnd), func(t *testing.T) {
				payload := refactorProtocolTextEOF()
				if explicitEnd {
					payload = sseOK
				}
				h, store, sends := refactorProtocolFixture(t, payload, true)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, refactorProtocolRequest("responses", stream))
				refactorProtocolNoReplayOrLease(t, h, sends)
				if rec.Code != http.StatusOK || store.writes != 1 || len(store.records) != 0 || len(h.responseHistory) != 0 {
					t.Fatalf("history failure retried or cached: HTTP=%d writes=%d durable=%d cache=%d", rec.Code, store.writes, len(store.records), len(h.responseHistory))
				}
				response := refactorProtocolResponse(t, rec, stream)
				historyErr, _ := response["history_error"].(map[string]any)
				if response["status"] != "completed" || response["output_text"] != "你好" || response["history_stored"] != false || historyErr["code"] != "response_history_unavailable" {
					t.Fatalf("generation/history outcomes conflated: %v", response)
				}
				if strings.Contains(rec.Body.String(), "synthetic private persistence detail") {
					t.Fatal("private persistence failure exposed to client")
				}
			})
		}
	}
}

type refactorProtocolTerminalFailure struct {
	*httptest.ResponseRecorder
	attempts int
}

func (w *refactorProtocolTerminalFailure) Write(raw []byte) (int, error) {
	if strings.Contains(string(raw), "event: response.completed\n") {
		w.attempts++
		return 0, errors.New("synthetic terminal delivery failure")
	}
	return w.ResponseRecorder.Write(raw)
}

func TestRefactorResponsesTerminalWriteFailureKeepsCommittedHistory(t *testing.T) {
	h, store, sends := refactorProtocolFixture(t, sseOK, false)
	w := &refactorProtocolTerminalFailure{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(w, refactorProtocolRequest("responses", true))
	refactorProtocolNoReplayOrLease(t, h, sends)
	refactorProtocolHistory(t, h, store, 1)
	if w.attempts != 1 || strings.Contains(w.Body.String(), "event: response.completed\n") || strings.Contains(w.Body.String(), "data: [DONE]") {
		t.Fatalf("terminal failure was hidden or retried: attempts=%d body=%s", w.attempts, w.Body)
	}
}
