package codearts

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
)

// ParameterRule describes wire handling, not model capability. "forwarded"
// preserves the existing documented adapter path without claiming that every
// model accepts it. Unsupported fields are rejected, never silently removed.
type ParameterRule struct {
	Parameter     string `json:"parameter"`
	WireParameter string `json:"wire_parameter,omitempty"`
	Handling      string `json:"handling"`
}

func ChatParameterCompatibility() []ParameterRule {
	return []ParameterRule{
		{"tools", "tools", "forwarded"}, {"tool_choice", "tool_choice", "forwarded"},
		{"reasoning_effort", "reasoning_effort", "forwarded"}, {"max_tokens", "max_tokens", "forwarded"},
		{"max_completion_tokens", "max_tokens", "alias"}, {"temperature", "temperature", "forwarded"},
		{"top_p", "top_p", "forwarded"}, {"parallel_tool_calls", "parallel_tool_calls", "forwarded"},
		{"stop", "stop", "forwarded"}, {"seed", "seed", "forwarded"},
		{"presence_penalty", "presence_penalty", "forwarded"}, {"frequency_penalty", "frequency_penalty", "forwarded"},
		{"response_format", "", "rejected"}, {"logprobs", "", "rejected"}, {"top_logprobs", "", "rejected"},
		{"audio", "", "rejected"}, {"modalities", "", "rejected"}, {"prediction", "", "rejected"},
		{"reasoning", "", "rejected"}, {"thinking", "", "rejected"},
	}
}

func unsupportedParameter() error {
	return &Error{Kind: KindInvalidRequest, Code: "codearts_unsupported_parameter", Action: ActionFixRequest, Scope: ScopeRequest}
}

func invalidParameter() error {
	return &Error{Kind: KindInvalidRequest, Code: "codearts_invalid_parameter", Action: ActionFixRequest, Scope: ScopeRequest}
}

// NormalizeChatOptions is pure and returns a detached copy. Call it before
// lease/affinity mutations as well as at the final protocol boundary. Input is
// the options map, NOT a whole public request body. Canonical max_tokens wins
// over its alias (including an explicitly null canonical value).
func NormalizeChatOptions(input map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage, len(input))
	for key, raw := range input {
		if key != "max_completion_tokens" && !allowedOptions[key] {
			return nil, unsupportedParameter()
		}
		if !json.Valid(raw) {
			return nil, invalidParameter()
		}
		if key == "max_completion_tokens" {
			continue
		}
		if err := validateOptionValue(key, raw); err != nil {
			return nil, err
		}
		out[key] = append(json.RawMessage(nil), raw...)
	}
	if _, canonical := input["max_tokens"]; !canonical {
		if raw, exists := input["max_completion_tokens"]; exists && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			if err := validateOptionValue("max_tokens", raw); err != nil {
				return nil, err
			}
			out["max_tokens"] = append(json.RawMessage(nil), raw...)
		}
	}
	return out, nil
}

func ValidateChatOptions(input map[string]json.RawMessage) error {
	_, err := NormalizeChatOptions(input)
	return err
}

func validateOptionValue(key string, raw json.RawMessage) error {
	raw = bytes.TrimSpace(raw)
	if bytes.Equal(raw, []byte("null")) {
		return nil
	}
	switch key {
	case "max_tokens", "seed":
		value, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil || key == "max_tokens" && value <= 0 {
			return invalidParameter()
		}
	case "temperature", "top_p", "presence_penalty", "frequency_penalty":
		value, err := strconv.ParseFloat(string(raw), 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			return invalidParameter()
		}
	case "parallel_tool_calls":
		var value bool
		if json.Unmarshal(raw, &value) != nil {
			return invalidParameter()
		}
	case "reasoning_effort":
		var value string
		if json.Unmarshal(raw, &value) != nil || len(value) == 0 || len(value) > 64 {
			return invalidParameter()
		}
	case "stop":
		var value string
		if json.Unmarshal(raw, &value) == nil {
			return nil
		}
		var values []string
		if json.Unmarshal(raw, &values) != nil || len(values) > 256 {
			return invalidParameter()
		}
	default:
		return unsupportedParameter()
	}
	return nil
}
