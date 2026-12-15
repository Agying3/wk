package codeartsruntime

import (
	"encoding/json"
	"workbuddy2api/internal/providers/codearts"
)

// ValidateChatRequest is pure and may run before admission or credential reads.
func ValidateChatRequest(body map[string]any) error {
	options := map[string]json.RawMessage{}
	for key, value := range body {
		switch key {
		case "model", "messages", "tools", "tool_choice", "stream", "stream_options", "metadata", "user", "conversation", "conversation_id", "session_id", "prompt_cache_key":
			continue
		case "n":
			if value == float64(1) || value == 1 {
				continue
			}
			return ErrModels
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return ErrModels
		}
		options[key] = raw
	}
	return codearts.ValidateChatOptions(options)
}
