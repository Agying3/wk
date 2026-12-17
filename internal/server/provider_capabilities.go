package server

import (
	"errors"

	"workbuddy2api/internal/provider"
)

func (m providerModule) unsupportedInputError() error {
	if m.inputError != nil {
		return m.inputError()
	}
	return errors.New("provider does not support this input capability")
}

// Inspect only protocol content positions. Tool schemas, arguments and textual
// tool outputs are opaque, even if they happen to contain media-looking keys.
func unsupportedProviderInput(c provider.Capabilities, doc map[string]any) bool {
	if c.Tools == provider.InputUnsupported {
		for _, key := range []string{"tools", "functions"} {
			if tools, ok := doc[key].([]any); ok && len(tools) > 0 {
				return true
			}
		}
		for _, key := range []string{"tool_choice", "function_call"} {
			if choice := doc[key]; choice != nil && choice != "none" {
				return true
			}
		}
	}
	content := func(value any) bool {
		parts, ok := value.([]any)
		if !ok {
			return false
		}
		for _, raw := range parts {
			part, _ := raw.(map[string]any)
			typ, _ := part["type"].(string)
			switch typ {
			case "tool_use", "tool_result":
				if c.Tools == provider.InputUnsupported {
					return true
				}
			case "image_url", "input_image", "image":
				if c.Images == provider.InputUnsupported {
					return true
				}
			case "input_audio", "audio":
				if c.Audio == provider.InputUnsupported {
					return true
				}
			case "input_file", "file":
				if c.Files == provider.InputUnsupported {
					return true
				}
			case "input_video", "video", "video_url":
				if c.Video == provider.InputUnsupported {
					return true
				}
			}
		}
		return false
	}
	if messages, ok := doc["messages"].([]any); ok {
		for _, raw := range messages {
			message, _ := raw.(map[string]any)
			if c.Tools == provider.InputUnsupported {
				role, _ := message["role"].(string)
				calls, _ := message["tool_calls"].([]any)
				if role == "tool" || role == "function" || len(calls) > 0 || message["function_call"] != nil {
					return true
				}
			}
			if content(message["content"]) {
				return true
			}
		}
	}
	var items []any
	switch input := doc["input"].(type) {
	case []any:
		items = input
	case map[string]any:
		items = []any{input}
	}
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		switch item["type"] {
		case "function_call":
			if c.Tools == provider.InputUnsupported {
				return true
			}
		case "function_call_output":
			if c.Tools == provider.InputUnsupported || content(item["output"]) {
				return true
			}
		case "reasoning":
			continue
		default:
			if content(item["content"]) {
				return true
			}
		}
	}
	return false
}
