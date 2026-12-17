package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"workbuddy2api/internal/upstream"
)

// Hide the event interface to exercise the retained serialized Write fallback.
type protocolLegacyWriter struct{ http.ResponseWriter }

func TestUnifiedProtocolDirectEventsMatchLegacyEncoders(t *testing.T) {
	wire := responseOrderStream(t, []string{"call-high", "message", "call-low", "reasoning"})
	for _, protocol := range []string{"responses", "anthropic"} {
		t.Run(protocol, func(t *testing.T) {
			bodies := make([]string, 2)
			for i, direct := range []bool{false, true} {
				rec := httptest.NewRecorder()
				var consumer http.ResponseWriter
				var finish func() bool
				if protocol == "responses" {
					writer := &responsesStreamWriter{header: make(http.Header), dst: rec}
					consumer = writer
					finish = func() bool { return writer.terminalWritten }
				} else {
					writer := newAnthropicStream(rec, "glm-5.2")
					consumer, finish = writer, writer.finish
				}
				if !direct {
					consumer = protocolLegacyWriter{consumer}
				}
				if err := upstream.Stream(consumer, strings.NewReader(wire)); err != nil {
					t.Fatal(err)
				}
				if !finish() {
					t.Fatal("missing protocol terminal")
				}
				bodies[i] = rec.Body.String()
			}
			if bodies[0] != bodies[1] {
				t.Fatalf("direct conversion diverged from legacy Write:\n%s\n%s", bodies[0], bodies[1])
			}
			if protocol == "responses" {
				var types []any
				for _, e := range responseOrderEvents(t, bodies[1]) {
					if e.name == "response.output_item.added" {
						types = append(types, e.data["item"].(map[string]any)["type"])
					}
				}
				if !reflect.DeepEqual(types, []any{"function_call", "message", "function_call", "reasoning"}) {
					t.Fatalf("allocated order=%v", types)
				}
			} else {
				var order []any
				for _, e := range responseOrderEvents(t, bodies[1]) {
					if e.name != "content_block_start" {
						continue
					}
					block := e.data["content_block"].(map[string]any)
					if block["type"] == "text" {
						order = append(order, "message")
					} else {
						order = append(order, block["id"])
					}
				}
				if !reflect.DeepEqual(order, []any{"message", "call-low", "call-high"}) {
					t.Fatalf("Anthropic order=%v", order)
				}
			}
		})
	}
}

func protocolSyntheticFrame(t *testing.T, kind string, delta map[string]any, finish any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"id": "synthetic-protocol", "choices": []any{map[string]any{"index": 0, kind: delta, "finish_reason": finish}}})
	if err != nil {
		t.Fatal(err)
	}
	return "data: " + string(raw) + "\n\n"
}
func TestUnifiedAnthropicNameFragmentsAndRepeatedSnapshots(t *testing.T) {
	call := func(name, args string, id bool) map[string]any {
		c := map[string]any{"index": 0, "type": "function", "function": map[string]any{"name": name, "arguments": args}}
		if id {
			c["id"] = "synthetic-call"
		}
		return map[string]any{"tool_calls": []any{c}}
	}
	wire := protocolSyntheticFrame(t, "delta", call("look", `{"a":`, true), nil) +
		protocolSyntheticFrame(t, "delta", call("up", `1}`, false), nil) +
		protocolSyntheticFrame(t, "message", call("lookup", `{"a":1}`, true), nil) +
		protocolSyntheticFrame(t, "message", call("lookup", `{"a":1}`, true), "tool_calls") + "data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	writer := newAnthropicStream(rec, "synthetic")
	if err := upstream.Stream(writer, strings.NewReader(wire)); err != nil {
		t.Fatal(err)
	}
	if !writer.finish() || !writer.finish() {
		t.Fatal("valid tool did not finish")
	}
	starts, stops := 0, 0
	for _, e := range responseOrderEvents(t, rec.Body.String()) {
		if e.name == "content_block_start" {
			starts++
			block := e.data["content_block"].(map[string]any)
			if block["name"] != "lookup" || block["id"] != "synthetic-call" {
				t.Fatalf("fragment/snapshot name=%v", block)
			}
		}
		if e.name == "content_block_delta" {
			delta := e.data["delta"].(map[string]any)
			if delta["partial_json"] != `{"a":1}` {
				t.Fatalf("arguments=%v", delta)
			}
		}
		if e.name == "message_stop" {
			stops++
		}
	}
	if starts != 1 || stops != 1 {
		t.Fatalf("block starts=%d message stops=%d", starts, stops)
	}
}

func TestUnifiedProtocolFailureEndNeverCompletesHistory(t *testing.T) {
	wire := protocolSyntheticFrame(t, "delta", map[string]any{"content": "before error"}, nil) + "data: {\"error\":{\"message\":\"synthetic late failure\"}}\n\ndata: [DONE]\n\n"
	rec := httptest.NewRecorder()
	history := 0
	responses := &responsesStreamWriter{header: make(http.Header), dst: rec, onComplete: func(string, map[string]any) error { history++; return nil }}
	if err := upstream.Stream(responses, strings.NewReader(wire)); err == nil {
		t.Fatal("business error became success")
	}
	if err := responses.WriteChatEvent(upstream.ChatEvent{Kind: upstream.ChatEnd}); err != nil {
		t.Fatal(err)
	}
	if history != 0 || strings.Contains(rec.Body.String(), "event: response.completed") || strings.Count(rec.Body.String(), "event: response.failed") != 1 || strings.Count(rec.Body.String(), "data: [DONE]") != 1 {
		t.Fatalf("failure changed history/terminal: history=%d body=%s", history, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	anthropic := newAnthropicStream(rec, "synthetic")
	if err := upstream.Stream(anthropic, strings.NewReader(wire)); err == nil || anthropic.finish() {
		t.Fatal("Anthropic error became success")
	}
	if strings.Contains(rec.Body.String(), "event: message_stop") || strings.Count(rec.Body.String(), "event: error") != 1 {
		t.Fatalf("invalid Anthropic error terminal: %s", rec.Body.String())
	}
}
func TestUnifiedResponsesCommittedHistorySurvivesTerminalError(t *testing.T) {
	wire := protocolSyntheticFrame(t, "delta", map[string]any{"content": "answer"}, "length") + "data: [DONE]\n\n"
	terminal := &refactorProtocolTerminalFailure{ResponseRecorder: httptest.NewRecorder()}
	// The baseline writer fails response.completed only. Exercise length output
	// independently below, then inject a terminal failure for normal completion.
	rec := httptest.NewRecorder()
	saves := 0
	writer := &responsesStreamWriter{header: make(http.Header), dst: rec, onComplete: func(string, map[string]any) error { saves++; return errors.New("synthetic history unavailable") }}
	if err := upstream.Stream(writer, strings.NewReader(wire)); err != nil {
		t.Fatal(err)
	}
	if saves != 1 || !strings.Contains(rec.Body.String(), "event: response.incomplete") || !strings.Contains(rec.Body.String(), `"history_stored":false`) {
		t.Fatalf("length/history changed: saves=%d body=%s", saves, rec.Body.String())
	}
	wire = protocolSyntheticFrame(t, "delta", map[string]any{"content": "answer"}, "stop") + "data: [DONE]\n\n"
	saves = 0
	writer = &responsesStreamWriter{header: make(http.Header), dst: terminal, onComplete: func(string, map[string]any) error { saves++; return nil }}
	if err := upstream.Stream(writer, strings.NewReader(wire)); err == nil {
		t.Fatal("terminal write failure hidden")
	}
	if err := writer.WriteChatEvent(upstream.ChatEvent{Kind: upstream.ChatEnd}); err != nil {
		t.Fatal(err)
	}
	if saves != 1 || terminal.attempts != 1 || writer.terminalWritten {
		t.Fatalf("terminal retried history or recorded success: saves=%d attempts=%d written=%t", saves, terminal.attempts, writer.terminalWritten)
	}
}
func TestUnifiedProtocolStructuredOversizedLineFails(t *testing.T) {
	wire := protocolSyntheticFrame(t, "delta", map[string]any{"content": "before"}, nil) + "data: " + strings.Repeat("x", 1<<20)
	rec := httptest.NewRecorder()
	responses := &responsesStreamWriter{header: make(http.Header), dst: rec}
	if err := upstream.Stream(responses, strings.NewReader(wire)); err == nil {
		t.Fatal("oversized line accepted")
	}
	if strings.Contains(rec.Body.String(), "event: response.completed") || !strings.Contains(rec.Body.String(), "event: response.failed") {
		t.Fatal("oversized line did not fail Responses")
	}
	rec = httptest.NewRecorder()
	anthropic := newAnthropicStream(rec, "synthetic")
	if err := upstream.Stream(anthropic, strings.NewReader(wire)); err == nil || anthropic.finish() {
		t.Fatal("oversized line became Anthropic completion")
	}
	if strings.Contains(rec.Body.String(), "event: message_stop") || !strings.Contains(rec.Body.String(), "event: error") {
		t.Fatal("oversized line did not fail Anthropic")
	}
}
