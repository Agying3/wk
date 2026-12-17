package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"workbuddy2api/internal/session"
	"workbuddy2api/internal/upstream"
)

// responsesToChat 把 Responses API 请求转成 chat 请求体。返回值额外带出
// 已解码的 in（调用方本来就要再解码一次读 previous_response_id 等字段，
// 共享这份 map 省掉一次全量解码）。
func responsesToChat(raw []byte) ([]byte, bool, error, map[string]any) {
	return (&Handler{}).responsesToChat(raw)
}

func (h *Handler) responsesToChat(raw []byte) ([]byte, bool, error, map[string]any) {
	var in map[string]any
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, false, err, nil
	}
	chat := make(map[string]any, len(in))
	for k, v := range in {
		switch k {
		case "input", "instructions", "stream", "max_output_tokens", "conversation", "previous_response_id":
			continue
		case "include", "store":
			// Responses 专属协议字段：include（reasoning.encrypted_content 等）
			// 与 store 只对原生 Responses 后端有意义，透传进 chat body 属于
			// 非预期负载。prompt_cache_key/conversation_id 保留——它们驱动本地
			// 粘性路由（session.ExtractKey 在进入上游前已完成提取，上游 payload
			// 层负责剥离）。
			continue
		}
		chat[k] = v
	}
	delete(chat, "reasoning")
	delete(chat, "text")
	if reasoning, ok := in["reasoning"].(map[string]any); ok {
		if effort, ok := reasoning["effort"].(string); ok && strings.TrimSpace(effort) != "" {
			chat["reasoning_effort"] = effort
		}
	}
	if text, ok := in["text"].(map[string]any); ok {
		if format, ok := text["format"].(map[string]any); ok {
			if responseFormat := responsesFormatToChat(format); responseFormat != nil {
				chat["response_format"] = responseFormat
			}
		}
	}
	// Responses tools are flat ({type,name,parameters}); Chat Completions
	// expects function metadata nested under `function`.
	if rawTools, ok := in["tools"].([]any); ok {
		tools := make([]any, 0, len(rawTools))
		for _, raw := range rawTools {
			tool, ok := raw.(map[string]any)
			if !ok || tool["type"] != "function" {
				tools = append(tools, raw)
				continue
			}
			if _, nested := tool["function"].(map[string]any); nested {
				tools = append(tools, tool)
				continue
			}
			fn := make(map[string]any, len(tool))
			for k, v := range tool {
				if k != "type" {
					fn[k] = v
				}
			}
			tools = append(tools, map[string]any{"type": "function", "function": fn})
		}
		chat["tools"] = tools
	}
	if model, ok := in["model"].(string); !ok || strings.TrimSpace(model) == "" {
		return nil, false, fmt.Errorf("model is required"), in
	}
	if err := h.validateProviderResponseInput(in); err != nil {
		return nil, false, err, in
	}
	msgs := make([]map[string]any, 0, 4)
	if s, ok := in["instructions"].(string); ok && strings.TrimSpace(s) != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": s})
	}
	if input, ok := in["input"]; ok {
		if err := appendResponseInput(&msgs, input); err != nil {
			return nil, false, err, in
		}
	}
	if len(msgs) == 0 {
		return nil, false, fmt.Errorf("input is required"), in
	}
	chat["messages"] = msgs
	// Carry a stable Responses conversation/cache key into the existing chat
	// routing path without sending Responses-only conversation fields upstream.
	if key := session.ExtractKeyFromValue(in); key != "" {
		meta, _ := chat["metadata"].(map[string]any)
		if meta == nil {
			meta = make(map[string]any)
			chat["metadata"] = meta
		}
		if _, exists := meta["conversation_id"]; !exists {
			meta["conversation_id"] = key
		}
	}
	stream, _ := in["stream"].(bool)
	chat["stream"] = stream
	if n, ok := in["max_output_tokens"]; ok {
		chat["max_tokens"] = n
	}
	out, err := json.Marshal(chat)
	return out, stream, err, in
}

func appendResponseInput(msgs *[]map[string]any, input any) error {
	// Commit only after all items have been checked. A rejected reasoning item
	// must not leave a partially converted history in a caller's slice.
	destination := msgs
	pending := append([]map[string]any(nil), (*msgs)...)
	msgs = &pending
	appendOne := func(role string, content any) {
		if content != nil && content != "" {
			*msgs = append(*msgs, map[string]any{"role": role, "content": content})
		}
	}
	appendMessage := func(role string, content any, source map[string]any) {
		message := map[string]any{"role": role}
		if content != nil {
			message["content"] = content
		}
		for _, key := range []string{"name", "refusal"} {
			if value, exists := source[key]; exists {
				message[key] = value
			}
		}
		if role == "assistant" {
			// phase participates in tool-turn compatibility checks and is removed
			// by upstream normalization before sending the Chat request.
			for _, key := range []string{"phase", "reasoning_content", "reasoning"} {
				if value, exists := source[key]; exists {
					message[key] = value
				}
			}
		}
		if content != nil && content != "" || message["reasoning_content"] != nil || message["reasoning"] != nil || message["refusal"] != nil {
			*msgs = append(*msgs, message)
		}
	}
	switch v := input.(type) {
	case string:
		appendOne("user", v)
	case []any:
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				if s, ok := item.(string); ok {
					appendOne("user", s)
				}
				continue
			}
			typ, _ := m["type"].(string)
			switch typ {
			case "function_call":
				callID, _ := m["call_id"].(string)
				name, _ := m["name"].(string)
				args, _ := m["arguments"].(string)
				if callID != "" && name != "" {
					call := map[string]any{"id": callID, "type": "function", "function": map[string]any{"name": name, "arguments": args}}
					if n := len(*msgs); n > 0 && (*msgs)[n-1]["role"] == "assistant" && (*msgs)[n-1]["phase"] != "final_answer" {
						last := (*msgs)[n-1]
						calls, _ := last["tool_calls"].([]any)
						updated := make(map[string]any, len(last)+1)
						for key, value := range last {
							updated[key] = value
						}
						updated["tool_calls"] = append(append(make([]any, 0, len(calls)+1), calls...), call)
						(*msgs)[n-1] = updated
					} else {
						*msgs = append(*msgs, map[string]any{"role": "assistant", "content": "", "tool_calls": []any{call}})
					}
				}
				continue
			case "function_call_output":
				callID, _ := m["call_id"].(string)
				var output any = m["output"]
				if parts, ok := output.([]any); ok {
					output = responseContentToChat(parts)
				}
				if output == nil {
					output = ""
				}
				if callID != "" {
					*msgs = append(*msgs, map[string]any{"role": "tool", "tool_call_id": callID, "content": output})
				} else if output != "" {
					// 无 call_id 的输出无法配对到任何 tool_call；静默丢弃会让前一条
					// assistant 的 tool_calls 变成孤立序列，触发上游 11148。降级为
					// user 消息（对齐参考实现），信息不丢、序列完整。
					*msgs = append(*msgs, map[string]any{"role": "user", "content": output})
				}
				continue
			case "reasoning":
				// 客户端回放上一轮的思考 item（DSH/pi-ai 把 thinking 块存成
				// type=reasoning 的 input item 全量重发）。映射为 assistant 的
				// reasoning_content，与 chat 多轮回放的形状对齐；无文本时跳过，
				// 不产生空消息。注意不能走默认分支——那会把它当 user 文本
				// 混进上下文，污染角色序列。
				source := make(map[string]any, len(m)+1)
				for key, value := range m {
					source[key] = value
				}
				if text := responseReasoningText(m); text != "" {
					explicit, ok := source["reasoning_content"].(string)
					if raw := source["reasoning_content"]; raw != nil && !ok {
						return fmt.Errorf("%w: unsupported_reasoning_shape", upstream.ErrInvalidToolHistory)
					}
					if explicit != "" && explicit != text {
						return fmt.Errorf("%w: conflicting_reasoning_sources", upstream.ErrInvalidToolHistory)
					}
					if explicit == "" {
						source["reasoning_content"] = text
					}
				}
				appendMessage("assistant", nil, source)
				continue
			}
			role, _ := m["role"].(string)
			if role == "" {
				role = "user"
			}
			if content, ok := m["content"].(string); ok {
				appendMessage(role, content, m)
				continue
			}
			if content, ok := m["content"].([]any); ok {
				appendMessage(role, responseContentToChat(content), m)
				continue
			}
			if text, ok := m["text"].(string); ok {
				appendMessage(role, text, m)
			} else if role == "assistant" {
				appendMessage(role, nil, m)
			}
		}
	case map[string]any:
		if err := appendResponseInput(msgs, []any{v}); err != nil {
			return err
		}
	}
	*destination = *msgs
	return nil
}

// responseReasoningText 提取思考 item 的文本：兼容 content[].text
// （reasoning_text part，本网关产出形状）与 summary[].text（OpenAI 原生
// 摘要形状）两种来源，content 优先。
func responseReasoningText(item map[string]any) string {
	if parts, ok := item["content"].([]any); ok {
		var sb strings.Builder
		for _, raw := range parts {
			part, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if text, _ := part["text"].(string); text != "" {
				if sb.Len() > 0 {
					sb.WriteString("\n\n")
				}
				sb.WriteString(text)
			}
		}
		if sb.Len() > 0 {
			return sb.String()
		}
	}
	if parts, ok := item["summary"].([]any); ok {
		var sb strings.Builder
		for _, raw := range parts {
			part, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if text, _ := part["text"].(string); text != "" {
				if sb.Len() > 0 {
					sb.WriteString("\n\n")
				}
				sb.WriteString(text)
			}
		}
		return sb.String()
	}
	return ""
}

func responseContentToChat(content []any) []any {
	out := make([]any, 0, len(content))
	copyPart := func(part map[string]any, typ string) map[string]any {
		converted := make(map[string]any, len(part))
		for key, value := range part {
			converted[key] = value
		}
		converted["type"] = typ
		return converted
	}
	for _, raw := range content {
		part, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := part["type"].(string)
		switch typ {
		case "input_text", "output_text", "text":
			if _, ok := part["text"].(string); ok {
				out = append(out, copyPart(part, "text"))
			}
		case "input_image", "image_url":
			converted := copyPart(part, "image_url")
			if imageURL, ok := part["image_url"].(string); ok && imageURL != "" {
				image := map[string]any{"url": imageURL}
				if detail, _ := part["detail"].(string); detail != "" {
					image["detail"] = detail
				}
				converted["image_url"] = image
				delete(converted, "detail")
			} else if imageURL, ok := part["image_url"].(map[string]any); ok {
				converted["image_url"] = imageURL
			} else if fileID, _ := part["file_id"].(string); fileID != "" {
				// Some compatible providers accept uploaded image IDs in the
				// image_url object even though the field name is historical.
				converted["image_url"] = map[string]any{"file_id": fileID}
				delete(converted, "file_id")
			} else {
				// Preserve malformed image parts so the chat-path validator can
				// return a deterministic invalid_image error instead of silently
				// dropping the content.
				converted["image_url"] = map[string]any{}
			}
			out = append(out, converted)
		case "input_audio", "audio":
			audio, _ := part["input_audio"].(map[string]any)
			if typ == "input_audio" && len(audio) > 0 {
				out = append(out, copyPart(part, "input_audio"))
				continue
			}
			if audio == nil {
				audio, _ = part["audio"].(map[string]any)
			}
			if audio == nil {
				audio = selectFields(part, "data", "format")
			}
			if len(audio) > 0 {
				converted := copyPart(part, "input_audio")
				converted["input_audio"] = audio
				delete(converted, "audio")
				delete(converted, "data")
				delete(converted, "format")
				out = append(out, converted)
			}
		case "input_file", "file":
			file, _ := part["file"].(map[string]any)
			if typ == "file" && len(file) > 0 {
				out = append(out, copyPart(part, "file"))
				continue
			}
			if file == nil {
				file = selectFields(part, "file_id", "file_data", "filename")
			}
			if len(file) > 0 {
				converted := copyPart(part, "file")
				converted["file"] = file
				delete(converted, "file_id")
				delete(converted, "file_data")
				delete(converted, "filename")
				out = append(out, converted)
			}
		}
	}
	return out
}

func selectFields(source map[string]any, keys ...string) map[string]any {
	out := make(map[string]any, len(keys))
	for _, key := range keys {
		if value, ok := source[key]; ok && value != nil && value != "" {
			out[key] = value
		}
	}
	return out
}

func responsesFormatToChat(format map[string]any) map[string]any {
	typ, _ := format["type"].(string)
	switch typ {
	case "text":
		return map[string]any{"type": "text"}
	case "json_object":
		return map[string]any{"type": "json_object"}
	case "json_schema":
		name, _ := format["name"].(string)
		schema := format["schema"]
		if name == "" || schema == nil {
			return nil
		}
		jsonSchema := map[string]any{"name": name, "schema": schema}
		if strict, ok := format["strict"].(bool); ok {
			jsonSchema["strict"] = strict
		}
		return map[string]any{"type": "json_schema", "json_schema": jsonSchema}
	default:
		return nil
	}
}
