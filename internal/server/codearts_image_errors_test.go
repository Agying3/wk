package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"workbuddy2api/internal/providers/codearts"
)

func TestCodeArtsImageModelErrorDoesNotBlockFollowingText(t *testing.T) {
	h, runtime, protocol, accountID, _ := codeArtsHarness(t)
	attempts := 0
	protocol.chat = func(context.Context, codearts.ChatRequest) (io.ReadCloser, error) {
		attempts++
		if attempts == 1 {
			return nil, &codearts.Error{Kind: codearts.KindInvalidRequest, Code: "codearts_model_not_multimodal", HTTPStatus: 406, Scope: codearts.ScopeRequest, Action: codearts.ActionFixRequest}
		}
		return io.NopCloser(strings.NewReader(sseOK)), nil
	}
	image := `{"model":"codearts/Native-Model","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.invalid/image.png"}}]}]}`
	w := codeArtsRequest(h, http.MethodPost, "/v1/chat/completions", testAPIKey, image)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "codearts_model_not_multimodal") {
		t.Fatalf("vision capability rejection=%d %s", w.Code, w.Body.String())
	}
	account, err := runtime.Get(context.Background(), accountID)
	if err != nil || !account.Enabled || account.State != "ready" {
		t.Fatalf("image failure disabled an otherwise valid account: %v", err)
	}
	w = codeArtsRequest(h, http.MethodPost, "/v1/chat/completions", testAPIKey, `{"model":"codearts/Native-Model","messages":[{"role":"user","content":"normal text still works"}]}`)
	if w.Code != 200 || attempts != 2 {
		t.Fatalf("image failure blocked subsequent text: %d %s", w.Code, w.Body.String())
	}
}

func TestCodeArtsNormalizedImagesStayOutOfDiagnosticCapture(t *testing.T) {
	input := json.RawMessage(`[{"role":"user","content":[{"type":"input_image","image_url":"https://example.invalid/image.png?signed=private-image-token","detail":"high"}]}]`)
	normalized, err := codearts.NormalizeMessages(input)
	if err != nil {
		t.Fatal(err)
	}
	var messages any
	if err := json.Unmarshal(normalized, &messages); err != nil {
		t.Fatal(err)
	}
	// Inline bodies are already omitted by the shared capture redactor. This
	// representation covers the normalized OpenAI image object used by CodeArts.
	inline := "data:" + "image/png;base64,SYNTHETIC_IMAGE_BYTES"
	data := map[string]any{
		"messages":          messages,
		"inline":            map[string]any{"type": "image_url", "image_url": map[string]any{"url": inline}},
		"upper_case_inline": "DATA:IMAGE/PNG;BASE64,SYNTHETIC_UPPER_IMAGE_BYTES",
		"anthropic":         map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "SYNTHETIC_ANTHROPIC_IMAGE_BYTES"}},
	}
	redacted, err := json.Marshal(captureRedact(data, nil, 0))
	if err != nil || strings.Contains(string(redacted), "private-image-token") || strings.Contains(string(redacted), "SYNTHETIC_") || strings.Count(string(redacted), "INLINE_DATA_OMITTED") != 3 {
		t.Fatalf("normalized image entered diagnostics without redaction: %v", err)
	}
}

func TestCodeArtsResponsesValidateContentBeforeLegacyConversion(t *testing.T) {
	h, capture, protocol, _ := codeArtsImageHarness(t)
	for _, part := range []map[string]any{
		{"type": "input_image", "image_url": codeArtsImageHTTPS, "detail": 123},
		{"type": "input_image", "image_url": codeArtsImageHTTPS, "detail": nil},
		{"type": "input_video", "video_url": "https://example.invalid/video.mp4"},
		{"type": "input_audio", "input_audio": nil},
		{"type": "input_text", "text": nil},
		{"type": "future_media", "data": "synthetic"},
	} {
		w := codeArtsRequest(h, http.MethodPost, "/v1/responses", testAPIKey, codeArtsImageJSON(t, codeArtsImageSingleBody("/v1/responses", false, part)))
		if w.Code != 400 || len(capture.snapshot()) != 0 || len(protocol.calls) != 0 {
			t.Fatalf("invalid Responses content was discarded before validation: status=%d", w.Code)
		}
	}
}
