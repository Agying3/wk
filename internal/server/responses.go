package server

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"
	"workbuddy2api/internal/responsehistory"
	"workbuddy2api/internal/session"
	"workbuddy2api/internal/settings/bodylimit"
	"workbuddy2api/internal/upstream"
)

// responses adapts the OpenAI Responses API to the existing Chat Completions
// execution path, preserving account rotation, retries, sticky sessions and
// upstream error handling in one place.
func (h *Handler) responses(w http.ResponseWriter, r *http.Request) {
	// responsesAPIEnabled：关闭时 Responses 端点整体 404（含会话历史
	// 存取路径）。WebUI 特性开关可运行时切换。
	if !h.responsesAPIEnabled() {
		writeOpenAIError(w, http.StatusNotFound, "endpoint_disabled", "Responses API is disabled on this deployment (features.responses_api=false)")
		return
	}
	body, tooLarge, err := h.readRequestBody(r)
	if tooLarge {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request_too_large",
			fmt.Sprintf("request body exceeds %d MB limit", h.currentMaxRequestBody()/bodylimit.BytesPerMB))
		return
	}
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	chatBody, stream, err, requestDoc := h.responsesToChat(body)
	if err != nil {
		if errors.Is(err, upstream.ErrInvalidToolHistory) {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_tool_history", "tool call history is incomplete or out of sequence")
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	var chatDoc map[string]any
	// nil 检查与 chat 路径同理：`null` 会解码成功但留下 nil map，
	// 后续 map 写入会 panic（"assignment to entry in nil map"）。
	// requestDoc 复用 responsesToChat 内部的解码结果，不再重复解码 body。
	if requestDoc == nil || json.Unmarshal(chatBody, &chatDoc) != nil || chatDoc == nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid request body")
		return
	}
	currentMessages, _ := chatDoc["messages"].([]any)
	turnMessages := responseMessages(currentMessages)
	messages := turnMessages
	routeKey, _ := session.ExplicitIdentity(requestDoc, r.Header)
	previousID, _ := requestDoc["previous_response_id"].(string)
	owner := h.responseHistoryOwner(r)
	owner = h.providerHistoryOwner(chatDoc, owner)
	if owner == "" {
		writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "missing request identity")
		return
	}
	if previousID != "" {
		previousMessages, previousRouteKey, release, historyErr := h.acquireResponseHistory(previousID, owner)
		if historyErr != nil {
			if errors.Is(historyErr, errResponseHistoryOwner) {
				writeOpenAIError(w, http.StatusBadRequest, "previous_response_scope_mismatch", "previous_response_id is not available to this request identity; start a new conversation with complete history")
			} else if errors.Is(historyErr, responsehistory.ErrNotFound) {
				writeOpenAIError(w, http.StatusBadRequest, "previous_response_not_found", "previous_response_id is unknown or idle-expired")
			} else {
				log.Printf("[responses] history acquisition failed: %v", historyErr)
				writeOpenAIError(w, http.StatusServiceUnavailable, "response_history_unavailable", "response history is temporarily unavailable")
			}
			return
		}
		defer release()
		var permitted bool
		previousRouteKey, permitted = h.playgroundHistoryRoute(r, previousRouteKey)
		if !permitted {
			writeOpenAIError(w, http.StatusBadRequest, "previous_response_scope_mismatch", "previous_response_id belongs to another request scope; start a new conversation")
			return
		}
		// Top-level Responses instructions apply to the current request. Keep
		// them before the restored transcript and never insert them between a
		// prior assistant tool call and its function_call_output.
		messages = append(responseInstructionMessages(messages), stripInstructionMessages(previousMessages)...)
		messages = append(messages, responseInputMessages(turnMessages)...)
		routeKey = previousRouteKey
	}
	fallbackResponseID := newResponseID()
	if routeKey == "" {
		routeKey = "responses:" + fallbackResponseID
	}
	chatDoc["messages"] = messages
	meta, _ := chatDoc["metadata"].(map[string]any)
	if meta == nil {
		meta = make(map[string]any)
		chatDoc["metadata"] = meta
	}
	meta["conversation_id"] = routeKey
	chatBody, err = json.Marshal(chatDoc)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	chatReq := convertedChatRequest(r)
	chatReq.Body = io.NopCloser(bytes.NewReader(chatBody))
	// Responses consumes normalized Chat events, never a vendor-specific raw stream.
	chatReq.Header = r.Header.Clone()
	chatReq.Header.Set("X-WorkBuddy-Passthrough", "false")
	if !stream {
		rec := newConvertedChatResponse()
		h.chatCompletions(rec, chatReq)
		chat, ok := rec.aggregate()
		if !ok {
			rec.copyTo(w)
			return
		}
		responseID := upstream.ResponseID(chat)
		if responseID == "" {
			responseID = fallbackResponseID
		}
		upstream.CopyResponseIDHeaders(w.Header(), rec.Header())
		if w.Header().Get("X-Request-Id") == "" {
			w.Header().Set("X-Request-Id", responseID)
		}
		response := chatToResponse(chat, responseID)
		if assistant := chatAssistantMessage(chat, responseID); assistant != nil {
			responseHistoryResult(response, recordHistory(r, h.storeResponse(responseID, append(responseInputMessages(turnMessages), assistant), h.playgroundStoreRoute(r, routeKey), previousID, owner)))
		}
		writeJSON(w, http.StatusOK, response)
		return
	}
	sw := &responsesStreamWriter{header: make(http.Header), dst: w, fallbackID: fallbackResponseID}
	sw.onComplete = func(responseID string, assistant map[string]any) error {
		return recordHistory(r, h.storeResponse(responseID, append(responseInputMessages(turnMessages), assistant), h.playgroundStoreRoute(r, routeKey), previousID, owner))
	}
	h.chatCompletions(sw, chatReq)
	recordTerminal(r, sw.terminalWritten)
}

func responseInstructionMessages(messages []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, 1)
	for _, message := range messages {
		if role, _ := message["role"].(string); role == "system" || role == "developer" {
			out = append(out, message)
		}
	}
	return out
}

func responseInputMessages(messages []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(messages))
	for _, message := range messages {
		if role, _ := message["role"].(string); role != "system" && role != "developer" {
			out = append(out, message)
		}
	}
	return out
}

func stripInstructionMessages(messages []map[string]any) []map[string]any {
	return responseInputMessages(messages)
}

func responseMessages(raw []any) []map[string]any {
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if message, ok := item.(map[string]any); ok {
			out = append(out, message)
		}
	}
	return out
}

func newResponseID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err == nil {
		return "resp_" + hex.EncodeToString(b)
	}
	return fmt.Sprintf("resp_%d", time.Now().UnixNano())
}

func (h *Handler) loadResponseHistory(id, owner string) ([]map[string]any, string, bool) {
	messages, key, release, err := h.acquireResponseHistory(id, owner)
	if err != nil {
		return nil, "", false
	}
	defer release()
	return messages, key, true
}

func (h *Handler) acquireResponseHistory(id, owner string) ([]map[string]any, string, func(), error) {
	if owner == "" {
		return nil, "", nil, errResponseHistoryOwner
	}
	release := func() {}
	if store, ok := h.cfg.ResponseStore.(interface{ AcquireResponse(string) (func(), error) }); ok {
		var err error
		release, err = store.AcquireResponse(id)
		if err != nil {
			return nil, "", nil, err
		}
	}
	messages, key, err := h.readResponseHistory(id, owner)
	if err != nil {
		release()
		return nil, "", nil, err
	}
	return messages, key, release, nil
}

func (h *Handler) readResponseHistory(id, owner string) ([]map[string]any, string, error) {
	if owner == "" {
		return nil, "", errResponseHistoryOwner
	}
	seen := make(map[string]struct{})
	var routeKey string
	var turns [][]map[string]any
	for id != "" {
		if _, duplicate := seen[id]; duplicate {
			return nil, "", responsehistory.ErrNotFound
		}
		seen[id] = struct{}{}
		record, ok, err := h.loadResponseRecordResult(id)
		if err != nil {
			return nil, "", err
		}
		if !ok {
			return nil, "", responsehistory.ErrNotFound
		}
		// Check every ancestor, not just the requested leaf. Legacy records have
		// no trustworthy owner and cannot be adopted by the first reader.
		if record.Owner == "" || record.Owner != owner {
			return nil, "", errResponseHistoryOwner
		}
		if routeKey == "" {
			routeKey = record.RouteKey
		}
		turns = append(turns, record.Messages)
		id = record.ParentID
	}
	history := make([]map[string]any, 0)
	for i := len(turns) - 1; i >= 0; i-- {
		history = append(history, turns[i]...)
	}
	return history, routeKey, nil
}
