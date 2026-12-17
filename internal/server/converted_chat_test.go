package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"workbuddy2api/internal/upstream"
)

func TestConvertedChatAggregatePreservesToolsAndErrors(t *testing.T) {
	const frames = `data: {"id":"fixture","model":"fixture-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"tool1","type":"function","function":{"name":"weather","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":7}}

data: [DONE]

`
	doc, err := upstream.Aggregate(strings.NewReader(frames))
	if err != nil {
		t.Fatal(err)
	}
	c := newConvertedChatResponse()
	writeChatAggregate(c, doc)
	got, ok := c.aggregate()
	if !ok || c.body.Len() != 0 || got["id"] != "fixture" {
		t.Fatal("expected direct aggregate")
	}
	resp := chatToResponse(got, "fixture")
	items := resp["output"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["call_id"] != "tool1" {
		t.Fatal("tool lost in Responses")
	}
	msg, err := anthropicResponse(got, "fixture-model")
	if err != nil || msg["stop_reason"] != "tool_use" || msg["content"].([]any)[0].(map[string]any)["id"] != "tool1" {
		t.Fatal("tool lost in Messages", err)
	}
	if n, _ := numberInt(resp["usage"].(map[string]any)["output_tokens"]); n != 7 {
		t.Fatal("usage lost")
	}
	c = newConvertedChatResponse()
	writeJSON(c, http.StatusOK, doc)
	legacy, ok := c.aggregate()
	if !ok || c.body.Len() == 0 || len(chatToResponse(legacy, "fixture")["output"].([]any)) != 1 {
		t.Fatal("compatibility aggregate not decoded")
	}
	c = newConvertedChatResponse()
	c.Header().Set("X-Request-Id", "fixture")
	writeOpenAIError(c, http.StatusBadGateway, "upstream_parse", "fixture error")
	if _, ok := c.aggregate(); ok {
		t.Fatal("HTTP error became aggregate")
	}
	rec := httptest.NewRecorder()
	c.copyTo(rec)
	if rec.Code != 502 || rec.Header().Get("X-Request-Id") != "fixture" || !strings.Contains(rec.Body.String(), "upstream_parse") {
		t.Fatal("HTTP error changed")
	}
}
