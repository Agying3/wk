package raccoon

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
)

// CheckChat never replays user traffic. A catalog, balance or session lookup
// can succeed while model access is still blocked. Require a complete stream
// with real assistant text, and let NewStream validate model echoes and errors.
func (c Client) CheckChat(ctx context.Context, model string) error {
	body, err := c.Chat(ctx, map[string]any{
		"messages":   []any{map[string]any{"role": "user", "content": "Reply with OK."}},
		"max_tokens": 8,
	}, model)
	if err != nil {
		return err
	}
	defer body.Close()
	stream, err := NewStream(body, model)
	if err != nil {
		return err
	}
	const limit = 128 << 10
	data, err := io.ReadAll(io.LimitReader(stream, limit+1))
	if stream.Failure != nil {
		return stream.Failure
	}
	if err != nil || len(data) > limit || !bytes.HasSuffix(data, []byte("data: [DONE]\n\n")) {
		return Fail(502, "incomplete_upstream_stream")
	}
	for _, frame := range bytes.Split(data, []byte("\n\n")) {
		var chunk struct {
			Choices []struct {
				Delta, Message struct{ Content string }
			}
		}
		if json.Unmarshal(bytes.TrimPrefix(frame, []byte("data: ")), &chunk) == nil {
			for _, choice := range chunk.Choices {
				if strings.TrimSpace(choice.Delta.Content) != "" || strings.TrimSpace(choice.Message.Content) != "" {
					return nil
				}
			}
		}
	}
	return Fail(502, "empty_upstream_response")
}
