package codearts

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

var allowedOptions = map[string]bool{
	"max_tokens": true, "temperature": true, "top_p": true,
	"reasoning_effort": true, "parallel_tool_calls": true, "stop": true,
	"seed": true, "presence_penalty": true, "frequency_penalty": true,
}

func (c *Client) PrepareChat(ctx context.Context, credential Credential, input ChatRequest) (*PreparedChat, error) {
	if strings.TrimSpace(input.Model) == "" || strings.HasPrefix(input.Model, "codearts/") {
		return nil, localError(KindInvalidRequest)
	}
	messages, err := NormalizeMessages(input.Messages)
	if err != nil {
		return nil, err
	}
	body := map[string]json.RawMessage{
		"model": mustJSON(input.Model), "messages": messages, "stream": json.RawMessage("true"),
		"stream_options": json.RawMessage(`{"include_usage":true}`), "tool_stream": json.RawMessage("true"),
	}
	if input.ChatID != "" {
		body["chat_id"] = mustJSON(input.ChatID)
		body["prompt_cache_key"] = mustJSON(input.ChatID)
	}
	if len(input.Tools) > 0 && !bytes.Equal(bytes.TrimSpace(input.Tools), []byte("null")) {
		if !json.Valid(input.Tools) || bytes.TrimSpace(input.Tools)[0] != '[' {
			return nil, localError(KindInvalidRequest)
		}
		body["tools"] = input.Tools
	}
	if len(input.ToolChoice) > 0 && !bytes.Equal(bytes.TrimSpace(input.ToolChoice), []byte("null")) {
		if !json.Valid(input.ToolChoice) {
			return nil, localError(KindInvalidRequest)
		}
		body["tool_choice"] = input.ToolChoice
	}
	options, err := NormalizeChatOptions(input.Options)
	if err != nil {
		return nil, err
	}
	for key, value := range options {
		body[key] = value
	}
	finalBytes, err := json.Marshal(body)
	if err != nil {
		return nil, localError(KindInvalidRequest)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoints.ChatURL, bytes.NewReader(finalBytes))
	if err != nil {
		return nil, localError(KindInvalidRequest)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("X-Auth-Token", credential.SecurityToken)
	trace := input.TraceID
	if trace == "" {
		trace, err = randomHex(16)
		if err != nil {
			return nil, err
		}
	}
	for _, value := range []string{trace, input.ChatID, input.SessionID} {
		if len(value) > 512 || strings.ContainsAny(value, "\r\n") {
			return nil, localError(KindInvalidRequest)
		}
	}
	req.Header.Set("X-Snap-Traceid", trace)
	req.Header.Set("X-Language", "zh-cn")
	req.Header.Set("App-Id", "CodeAgent3.0")
	req.Header.Set("Is_Confidential", "false")
	if input.Benefit {
		req.Header.Set("Maas_Type", "benefit")
	}
	if err := signRequest(req, finalBytes, credential, c.now()); err != nil {
		return nil, err
	}
	// CodeArts' SDK protocol sends these routing headers outside SignedHeaders.
	if input.ChatID != "" {
		req.Header.Set("Chat-Id", input.ChatID)
	}
	if input.SessionID != "" {
		req.Header.Set("Session-Id", input.SessionID)
	}
	return &PreparedChat{Request: req}, nil
}

func mustJSON(value string) json.RawMessage { encoded, _ := json.Marshal(value); return encoded }

// ChatStream sends one request and returns byte-for-byte SSE after a bounded
// preflight. It does not transform content, retry, rotate accounts or refresh.
// A caller that has returned bytes to its client must never replay the request.
func (c *Client) ChatStream(ctx context.Context, credential Credential, input ChatRequest) (io.ReadCloser, error) {
	prepared, err := c.PrepareChat(ctx, credential, input)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(prepared.Request)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		data, readErr := c.readResponseBounded(ctx, resp.Body, responseLimit)
		if readErr != nil {
			return nil, classifyResponse(resp.StatusCode, "", "")
		}
		return nil, responseError(resp.StatusCode, data)
	}
	media := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
	if media != "" && media != "text/event-stream" {
		defer resp.Body.Close()
		data, readErr := c.readResponseBounded(ctx, resp.Body, c.preflightLimit)
		if readErr != nil {
			return nil, readErr
		}
		if failure := responseError(resp.StatusCode, data); failure != nil {
			return nil, failure
		}
		return nil, localError(KindProtocol)
	}
	return c.preflight(ctx, resp.Body)
}

type replayBody struct {
	io.Reader
	original io.ReadCloser
}

func (b *replayBody) Close() error { return b.original.Close() }

func (c *Client) preflight(ctx context.Context, original io.ReadCloser) (io.ReadCloser, error) {
	type result struct {
		body io.ReadCloser
		err  error
	}
	completed := make(chan result, 1)
	go func() {
		reader := bufio.NewReaderSize(original, 4096)
		prefix := make([]byte, 0, 4096)
		var line []byte
		var dataLines []string
		finishEvent := func() (bool, error) {
			if len(dataLines) == 0 {
				return false, nil
			}
			data := []byte(strings.Join(dataLines, "\n"))
			dataLines = nil
			if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
				return true, nil
			}
			if !json.Valid(data) {
				return false, localError(KindProtocol)
			}
			if failure := responseError(http.StatusOK, data); failure != nil {
				return false, failure
			}
			return hasVisibleDelta(data), nil
		}
		for {
			fragment, readErr := reader.ReadSlice('\n')
			if len(prefix)+len(fragment) > c.preflightLimit {
				completed <- result{err: localError(KindProtocol)}
				return
			}
			prefix = append(prefix, fragment...)
			line = append(line, fragment...)
			if errors.Is(readErr, bufio.ErrBufferFull) {
				continue
			}
			text := strings.TrimRight(string(line), "\r\n")
			line = nil
			if strings.HasPrefix(text, "data:") {
				value := strings.TrimPrefix(text, "data:")
				value = strings.TrimPrefix(value, " ")
				dataLines = append(dataLines, value)
			}
			if text == "" || readErr != nil {
				ready, err := finishEvent()
				if err != nil {
					completed <- result{err: err}
					return
				}
				if ready {
					completed <- result{body: &replayBody{Reader: io.MultiReader(bytes.NewReader(prefix), reader), original: original}}
					return
				}
			}
			if readErr != nil {
				// Some rejected requests return a plain JSON body with HTTP 200
				// and omit their Content-Type. Classify it before any bytes escape.
				if failure := responseError(http.StatusOK, prefix); failure != nil {
					completed <- result{err: failure}
					return
				}
				completed <- result{err: localError(KindProtocol)}
				return
			}
		}
	}()
	timer := time.NewTimer(c.preflightTimeout)
	defer timer.Stop()
	select {
	case got := <-completed:
		if got.err != nil {
			_ = original.Close()
		}
		return got.body, got.err
	case <-ctx.Done():
		_ = original.Close()
		return nil, localError(KindCanceled)
	case <-timer.C:
		_ = original.Close()
		return nil, &Error{Kind: KindTimeout, Action: ActionWait, Scope: ScopeRequest}
	}
}

func hasVisibleDelta(data []byte) bool {
	var event struct {
		Choices []struct {
			Delta struct {
				Content   json.RawMessage `json:"content"`
				Reasoning json.RawMessage `json:"reasoning_content"`
				ToolCalls json.RawMessage `json:"tool_calls"`
			} `json:"delta"`
			FinishReason json.RawMessage `json:"finish_reason"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &event) != nil {
		return false
	}
	visible := func(raw json.RawMessage) bool {
		trimmed := bytes.TrimSpace(raw)
		return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte(`""`)) && !bytes.Equal(trimmed, []byte("[]"))
	}
	for _, choice := range event.Choices {
		if visible(choice.Delta.Content) || visible(choice.Delta.Reasoning) || visible(choice.Delta.ToolCalls) || visible(choice.FinishReason) {
			return true
		}
	}
	return false
}
