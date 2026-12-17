package upstream

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// Bound map overhead as well as string payloads, including empty indexed frames.
const maxChatSemanticIndexes = 4096

var errConflictingToolSnapshot = errors.New("sse: conflicting tool call snapshot")

// chatDecoder owns the common wire boundary. Each data line remains one frame,
// including a final unterminated line. Reading never runs ahead in a goroutine.
type chatDecoder struct{ reader *bufio.Reader }
type chatLine struct {
	event          ChatEvent
	valid, data    bool
	payload, other string
	err            error
}

func newChatDecoder(r io.Reader) *chatDecoder { return &chatDecoder{reader: bufio.NewReader(r)} }
func (d *chatDecoder) next() chatLine {
	line, err := readBoundedLine(d.reader, maxSSELineBytes)
	out := chatLine{err: err}
	trimmed := strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(trimmed, "data:") {
		if trimmed != "" {
			out.other = line
		}
		return out
	}
	out.data = true
	out.payload = strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
	if out.payload == "[DONE]" {
		out.valid, out.event.Kind = true, ChatEnd
		return out
	}
	var frame map[string]any
	if json.Unmarshal([]byte(out.payload), &frame) != nil {
		return out
	}
	out.valid = true
	out.event = ChatEvent{Kind: ChatFrame, Frame: frame}
	if rawErr, failed := sseError(frame, []byte(out.payload)); failed {
		out.event.Kind = ChatFailure
		if frame["error"] == nil {
			frame = map[string]any{"error": rawErr}
		}
		out.event.Frame = frame
	}
	return out
}

// chatSemantic is shared by streaming and aggregation. Protocol encoders choose
// their own item order and EOF policy, but cannot reinterpret snapshots, tool
// fragments, refusal fallback, usage merging or the common content budget.
type chatSemantic struct {
	id, streamID, model, streamModel, role, finish string
	created                                        int64
	content, reasoning, refusal                    strings.Builder
	usage, identifiers                             map[string]any
	toolCalls                                      map[int]map[string]any
	toolArgs                                       map[int]*strings.Builder
	collectUsage                                   bool
	toolOrder                                      []int
	validEvents, accumulated                       int
	metadataBytes, indexSlots                      int
	finished, frameFinished                        bool
	seen                                           map[int]map[string]*strings.Builder
}

func newChatSemantic() *chatSemantic {
	return &chatSemantic{collectUsage: true, toolArgs: map[int]*strings.Builder{}, role: "assistant", finish: "stop", identifiers: map[string]any{}, toolCalls: map[int]map[string]any{}, seen: map[int]map[string]*strings.Builder{}}
}
func (s *chatSemantic) reserveIndex() error {
	if s.indexSlots >= maxChatSemanticIndexes {
		return errAccumulatedTooLarge
	}
	s.indexSlots++
	return nil
}
func (s *chatSemantic) reserveMetadata(delta int) error {
	if s.metadataBytes+delta > maxAccumulatedBytes {
		return errAccumulatedTooLarge
	}
	s.metadataBytes += delta
	return nil
}
func chatIndex(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

// A complete message is a snapshot of earlier deltas. Only its unseen suffix
// becomes a delta. Conflicting snapshots cannot retract already delivered text.
func snapshotSuffix(previous, snapshot string) string {
	if strings.HasPrefix(snapshot, previous) {
		return snapshot[len(previous):]
	}
	return ""
}
func (s *chatSemantic) normalize(obj map[string]any, fallbackID string) (map[string]any, error) {
	copyResponseIDFields(s.identifiers, obj)
	if s.id == "" {
		s.id = ResponseID(obj)
	}
	if s.created == 0 {
		s.created = int64(chatIndex(obj["created"]))
	}
	copyObj := make(map[string]any, len(obj))
	for k, v := range obj {
		copyObj[k] = v
	}
	rawChoices, _ := obj["choices"].([]any)
	choices := make([]any, 0, len(rawChoices))
	for _, raw := range rawChoices {
		c, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		copy := make(map[string]any, len(c))
		for k, v := range c {
			if k != "message" {
				copy[k] = v
			}
		}
		choices = append(choices, copy)
	}
	if rawChoices != nil {
		copyObj["choices"] = choices
	}
	if s.streamID != "" {
		fallbackID = s.streamID
	}
	out := normalizeFrameWithID(copyObj, fallbackID)
	normalized, _ := out["choices"].([]any)
	position := 0
	for _, raw := range rawChoices {
		original, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		c := normalized[position].(map[string]any)
		position++
		idx := chatIndex(c["index"])
		cursor := s.seen[idx]
		if cursor == nil {
			if err := s.reserveIndex(); err != nil {
				return nil, err
			}
			cursor = map[string]*strings.Builder{}
			s.seen[idx] = cursor
		}
		get := func(key string) *strings.Builder {
			if cursor[key] == nil {
				cursor[key] = &strings.Builder{}
			}
			return cursor[key]
		}
		delta := c["delta"].(map[string]any)
		message, _ := original["message"].(map[string]any)
		for _, field := range []string{"content", "reasoning_content", "refusal"} {
			text := contentText(delta[field])
			if snapshot := contentText(message[field]); snapshot != "" {
				text += snapshotSuffix(get(field).String()+text, snapshot)
			}
			if text != "" {
				delta[field] = text
				get(field).WriteString(text)
			}
		}
		if _, exists := delta["role"]; !exists {
			if role, _ := message["role"].(string); role != "" {
				delta["role"] = role
			}
		}
		calls, _ := delta["tool_calls"].([]any)
		// Own each call/function map before deriving snapshot suffixes.
		owned := make([]any, 0, len(calls))
		for _, rawCall := range calls {
			call, ok := rawCall.(map[string]any)
			if !ok {
				continue
			}
			fn, _ := call["function"].(map[string]any)
			key := fmt.Sprintf("tool:%d", chatIndex(call["index"]))
			if cursor[key] == nil {
				if err := s.reserveIndex(); err != nil {
					return nil, err
				}
				get(key)
			}
			args, _ := fn["arguments"].(string)
			get(key).WriteString(args)
			if name, _ := fn["name"].(string); name != "" {
				if err := s.reserveMetadata(2*len(name) - get(key+":last_name").Len()); err != nil {
					return nil, err
				}
				get(key + ":name").WriteString(name)
				get(key + ":last_name").Reset()
				get(key + ":last_name").WriteString(name)
			}
			if id, _ := call["id"].(string); id != "" {
				if err := s.reserveMetadata(len(id) - get(key+":id").Len()); err != nil {
					return nil, err
				}
				get(key + ":id").Reset()
				get(key + ":id").WriteString(id)
			}
			owned = append(owned, call)
		}
		for _, rawCall := range normalizedToolCalls(message) {
			call := rawCall.(map[string]any)
			fn, _ := call["function"].(map[string]any)
			key := fmt.Sprintf("tool:%d", chatIndex(call["index"]))
			if cursor[key] == nil {
				if err := s.reserveIndex(); err != nil {
					return nil, err
				}
				get(key)
			}
			copyFn := make(map[string]any, len(fn))
			for k, v := range fn {
				copyFn[k] = v
			}
			if args, exists := fn["arguments"].(string); exists {
				if !strings.HasPrefix(args, get(key).String()) {
					return nil, errConflictingToolSnapshot
				}
				part := snapshotSuffix(get(key).String(), args)
				copyFn["arguments"] = part
				get(key).WriteString(part)
			}
			if name, _ := fn["name"].(string); name != "" {
				if previous := get(key + ":name").String(); previous != "" {
					if name != previous && name != get(key+":last_name").String() {
						return nil, errConflictingToolSnapshot
					}
					delete(copyFn, "name")
				} else {
					if err := s.reserveMetadata(2 * len(name)); err != nil {
						return nil, err
					}
					get(key + ":name").WriteString(name)
					get(key + ":last_name").WriteString(name)
				}
			}
			if id, _ := call["id"].(string); id != "" {
				if previous := get(key + ":id").String(); previous != "" {
					if id != previous {
						return nil, errConflictingToolSnapshot
					}
					delete(call, "id")
				} else {
					if err := s.reserveMetadata(len(id)); err != nil {
						return nil, err
					}
					get(key + ":id").WriteString(id)
				}
			}
			call["function"] = copyFn
			owned = append(owned, call)
		}
		if len(owned) > 0 {
			delta["tool_calls"] = owned
		}
	}
	return out, nil
}
func (s *chatSemantic) add(sb *strings.Builder, text string) error {
	if s.accumulated+len(text) > maxAccumulatedBytes {
		return errAccumulatedTooLarge
	}
	sb.WriteString(text)
	s.accumulated += len(text)
	return nil
}
func (s *chatSemantic) observe(frame map[string]any) error {
	s.validEvents++
	s.frameFinished = false
	if id := ResponseID(frame); id != "" {
		s.streamID = id
	}
	if model, _ := frame["model"].(string); model != "" {
		s.streamModel = model
		if s.model == "" {
			s.model = model
		}
	}
	if usage, ok := frame["usage"].(map[string]any); ok && s.collectUsage {
		s.usage = MergeUsage(s.usage, usage)
	}
	choices, _ := frame["choices"].([]any)
	for _, raw := range choices {
		choice, _ := raw.(map[string]any)
		if reason, _ := choice["finish_reason"].(string); reason != "" {
			s.finish, s.finished, s.frameFinished = reason, true, true
		}
		delta, _ := choice["delta"].(map[string]any)
		if role, _ := delta["role"].(string); role != "" {
			s.role = role
		}
		for _, field := range []struct {
			name string
			dst  *strings.Builder
		}{
			{"content", &s.content}, {"reasoning_content", &s.reasoning}, {"refusal", &s.refusal},
		} {
			if err := s.add(field.dst, contentText(delta[field.name])); err != nil {
				return err
			}
		}
		calls, _ := delta["tool_calls"].([]any)
		for _, rawCall := range calls {
			call, ok := rawCall.(map[string]any)
			if !ok {
				continue
			}
			idx := chatIndex(call["index"])
			merged := s.toolCalls[idx]
			if merged == nil {
				merged = map[string]any{"index": idx}
				s.toolCalls[idx] = merged
				s.toolArgs[idx] = &strings.Builder{}
				s.toolOrder = append(s.toolOrder, idx)
			}
			fn, _ := call["function"].(map[string]any)
			args, _ := fn["arguments"].(string)
			if s.accumulated+len(args) > maxAccumulatedBytes {
				return errAccumulatedTooLarge
			}
			s.accumulated += len(args)
			mergeToolCallDelta(merged, call, s.toolArgs[idx])
		}
	}
	return nil
}
func (s *chatSemantic) toolsValid() bool {
	for _, call := range s.toolCalls {
		fn, _ := call["function"].(map[string]any)
		args, _ := fn["arguments"].(string)
		if !json.Valid([]byte(args)) {
			return false
		}
	}
	return len(s.toolCalls) > 0
}
func (s *chatSemantic) fallbackText() string {
	if s.content.Len() > 0 || len(s.toolCalls) > 0 {
		return ""
	}
	text := strings.TrimSpace(s.refusal.String())
	if text == "" {
		text = strings.TrimSpace(s.reasoning.String())
	}
	return text
}
func (s *chatSemantic) aggregate(fallbackID string, gotDone bool) (map[string]any, error) {
	if s.validEvents == 0 {
		return nil, fmt.Errorf("upstream stream contained no valid data events")
	}
	if len(s.toolCalls) > 0 && (!s.finished || !s.toolsValid()) {
		return nil, fmt.Errorf("upstream stream contained a truncated tool call")
	}
	if !s.finished && !gotDone {
		return nil, fmt.Errorf("upstream stream ended before completion")
	}
	text := s.content.String()
	if text == "" && len(s.toolCalls) == 0 {
		text = s.fallbackText()
		if text == "" {
			return nil, fmt.Errorf("upstream completed response contained no content")
		}
	}
	id := s.id
	if id == "" {
		id = fallbackID
	}
	if id == "" {
		id = fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}
	created := s.created
	if created == 0 {
		created = time.Now().Unix()
	}
	message := map[string]any{"role": s.role, "content": text}
	if s.reasoning.Len() > 0 {
		message["reasoning_content"] = s.reasoning.String()
	}
	if s.refusal.Len() > 0 {
		message["refusal"] = s.refusal.String()
	}
	if len(s.toolCalls) > 0 {
		sortInts(s.toolOrder)
		calls := make([]map[string]any, 0, len(s.toolOrder))
		for _, idx := range s.toolOrder {
			calls = append(calls, s.toolCalls[idx])
		}
		message["tool_calls"] = calls
	}
	response := map[string]any{
		"id": id, "object": "chat.completion", "created": created, "model": s.model,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": s.finish}},
	}
	copyResponseIDFields(response, s.identifiers)
	response["id"] = id
	if s.usage != nil {
		response["usage"] = s.usage
	}
	return response, nil
}
