package server

import (
	"bytes"
	"encoding/json"
	"net/http"
)

// A converted request can consume a successful aggregate without a JSON
// round trip. Legacy adapters and HTTP errors still use the wire fallback.
type convertedChatResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
	result map[string]any
}

func newConvertedChatResponse() *convertedChatResponse {
	return &convertedChatResponse{header: make(http.Header)}
}

func (c *convertedChatResponse) Header() http.Header { return c.header }
func (c *convertedChatResponse) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}
func (c *convertedChatResponse) Write(b []byte) (int, error) {
	c.WriteHeader(http.StatusOK)
	return c.body.Write(b)
}
func (c *convertedChatResponse) copyTo(w http.ResponseWriter) {
	for k, values := range c.header {
		for _, v := range values {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(c.code())
	_, _ = w.Write(c.body.Bytes())
}
func (c *convertedChatResponse) code() int {
	if c.status == 0 {
		return http.StatusOK
	}
	return c.status
}
func (c *convertedChatResponse) aggregate() (map[string]any, bool) {
	if c.code() < 200 || c.code() >= 300 {
		return nil, false
	}
	if c.result != nil {
		return c.result, true
	}
	var doc map[string]any
	if json.Unmarshal(c.body.Bytes(), &doc) != nil || doc == nil {
		return nil, false
	}
	return doc, true
}

// AggregateWithID returns typed calls. Legacy JSON adapters supply []any.
func aggregateToolCalls(message map[string]any) []any {
	switch calls := message["tool_calls"].(type) {
	case []any:
		return calls
	case []map[string]any:
		out := make([]any, len(calls))
		for i, call := range calls {
			out[i] = call
		}
		return out
	}
	return nil
}

func writeChatAggregate(w http.ResponseWriter, value map[string]any) {
	if c, ok := w.(*convertedChatResponse); ok && c.status == 0 {
		c.WriteHeader(http.StatusOK)
		c.result = value
		return
	}
	writeJSON(w, http.StatusOK, value)
}
