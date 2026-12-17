package server

import (
	"encoding/json"
	"fmt"
	"time"
)

// reasoningOutputItem 构造 Responses API 的思考 output item（type=reasoning）。
// 内容放 content[].text（OpenAI 原生形状），summary 保持空数组占位——
// WorkBuddy 上游没有摘要概念，多数客户端（含 pi-ai）对 content 优先兜底 summary。
func reasoningOutputItem(id, text string) map[string]any {
	return map[string]any{
		"id": id, "type": "reasoning", "status": "completed",
		"summary": []any{},
		"content": []any{map[string]any{"type": "reasoning_text", "text": text, "annotations": []any{}}},
	}
}

func chatToResponse(chat map[string]any, id string) map[string]any {
	if id == "" {
		id = newResponseID()
	}
	model, _ := chat["model"].(string)
	text := ""
	finishReason := ""
	var message map[string]any
	if choices, ok := chat["choices"].([]any); ok && len(choices) > 0 {
		if choice, ok := choices[0].(map[string]any); ok {
			message, _ = choice["message"].(map[string]any)
			text, _ = message["content"].(string)
			finishReason, _ = choice["finish_reason"].(string)
		}
	}

	calls := normalizedAssistantToolCalls(message, id)
	output := make([]any, 0, len(calls)+2)
	if reasoning, _ := message["reasoning_content"].(string); reasoning != "" {
		// 思考 item 排在所有输出之前，与流式路径的顺序（思考先于正文）一致。
		output = append(output, reasoningOutputItem(id+"-reasoning", reasoning))
	}
	if text != "" || len(calls) == 0 {
		output = append(output, map[string]any{
			"id": id + "-item", "type": "message", "status": "completed", "role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}},
		})
	}
	for i, raw := range calls {
		call, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		fn, _ := call["function"].(map[string]any)
		name, _ := fn["name"].(string)
		args, _ := fn["arguments"].(string)
		callID, _ := call["id"].(string)
		if callID == "" {
			callID = fmt.Sprintf("call-%s-%d", id, i)
		}
		output = append(output, map[string]any{
			"id": callID, "type": "function_call", "status": "completed", "call_id": callID,
			"name": name, "arguments": args,
		})
	}

	status := "completed"
	out := map[string]any{
		"id": id, "object": "response", "created_at": time.Now().Unix(), "status": status,
		"model": model, "output": output, "output_text": text,
	}
	if finishReason == "length" {
		out["status"] = "incomplete"
		out["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
	}
	if usage, ok := chat["usage"]; ok {
		out["usage"] = responseUsage(usage)
	}
	return out
}

func chatAssistantMessage(chat map[string]any, responseID string) map[string]any {
	choices, ok := chat["choices"].([]any)
	if !ok || len(choices) == 0 {
		return nil
	}
	choice, ok := choices[0].(map[string]any)
	if !ok {
		return nil
	}
	message, ok := choice["message"].(map[string]any)
	if !ok {
		return nil
	}
	assistant := map[string]any{"role": "assistant"}
	if content, exists := message["content"]; exists {
		assistant["content"] = content
	}
	// 思考内容随历史一起存：previous_response_id 恢复上下文时它能回到
	// 上游（chat 层接受 assistant.reasoning_content），与直发 chat 的
	// 多轮会话行为对齐。上游若无此字段则原样没有，零影响。
	if reasoning, ok := message["reasoning_content"].(string); ok && reasoning != "" {
		assistant["reasoning_content"] = reasoning
	}
	if calls := normalizedAssistantToolCalls(message, responseID); len(calls) > 0 {
		assistant["tool_calls"] = calls
	}
	if _, hasContent := assistant["content"]; !hasContent {
		if _, hasCalls := assistant["tool_calls"]; !hasCalls {
			return nil
		}
	}
	return assistant
}

func normalizedAssistantToolCalls(message map[string]any, responseID string) []any {
	raw := aggregateToolCalls(message)
	out := make([]any, 0, len(raw))
	for i, value := range raw {
		call, ok := value.(map[string]any)
		if !ok {
			continue
		}
		copy := make(map[string]any, len(call)+1)
		for k, v := range call {
			copy[k] = v
		}
		if id, _ := copy["id"].(string); id == "" {
			copy["id"] = fmt.Sprintf("call-%s-%d", responseID, i)
		}
		out = append(out, copy)
	}
	return out
}

// responseUsage normalizes the upstream Chat Completions usage shape into the
// field names used by the Responses API while retaining provider-specific data.
func responseUsage(raw any) any {
	u, ok := raw.(map[string]any)
	if !ok {
		return raw
	}
	out := make(map[string]any, len(u)+2)
	for k, v := range u {
		out[k] = v
	}
	copyNumber := func(dst string, keys ...string) {
		if _, exists := out[dst]; exists {
			return
		}
		for _, key := range keys {
			if v, exists := u[key]; exists {
				out[dst] = v
				return
			}
		}
	}
	copyNumber("input_tokens", "prompt_tokens")
	copyNumber("output_tokens", "completion_tokens")
	details, _ := out["input_tokens_details"].(map[string]any)
	if _, exists := details["cached_tokens"]; !exists {
		cached, known := 0, false
		for _, key := range []string{"prompt_cache_hit_tokens", "cache_read_input_tokens"} {
			if n, ok := numberInt(u[key]); ok {
				cached = maxInts(cached, n)
				known = true
			}
		}
		if promptDetails, ok := u["prompt_tokens_details"].(map[string]any); ok {
			if n, ok := numberInt(promptDetails["cached_tokens"]); ok {
				cached = maxInts(cached, n)
				known = true
			}
		}
		if known {
			copyDetails := make(map[string]any, len(details)+1)
			for k, v := range details {
				copyDetails[k] = v
			}
			copyDetails["cached_tokens"] = cached
			out["input_tokens_details"] = copyDetails
		}
	}
	if _, exists := out["total_tokens"]; !exists {
		input, hasInput := numberInt(out["input_tokens"])
		output, hasOutput := numberInt(out["output_tokens"])
		if hasInput || hasOutput {
			out["total_tokens"] = input + output
		}
	}

	return out
}

func numberInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case float32:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	default:
		return 0, false
	}
}
