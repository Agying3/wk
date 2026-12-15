package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/providers/codearts"
)

const (
	codeArtsImageHTTPS = "https://images.example.invalid/first.png?sample=synthetic"
	codeArtsImageHTTP  = "http://images.example.invalid/second.gif"
	codeArtsImagePNG   = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+/l1sAAAAASUVORK5CYII="
	codeArtsImageGIF   = "data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7"
)

type codeArtsImageCall struct {
	method, path string
	header       http.Header
	body         []byte
}

type codeArtsImageCapture struct {
	mu    sync.Mutex
	calls []codeArtsImageCall
}

func (c *codeArtsImageCapture) record(r *http.Request) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, codeArtsImageCall{r.Method, r.URL.Path, r.Header.Clone(), raw})
}

func (c *codeArtsImageCapture) snapshot() []codeArtsImageCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]codeArtsImageCall(nil), c.calls...)
}

// Login and account management remain the synthetic fixture from codearts_test.
// Its chat method delegates to the real SDK client, so the actual public HTTP
// route, runtime lease, message normalization, signing and HTTP send all run.
// Every protocol endpoint and the transport are restricted to this local stub.
func codeArtsImageHarness(t *testing.T) (authedHandler, *codeArtsImageCapture, *codeArtsTestProtocol, *groups.Store) {
	t.Helper()
	capture := &codeArtsImageCapture{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capture.record(r)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.ReplaceAll(sseOK, "chatcmpl-1", fmt.Sprintf("image-chat-%d", len(capture.snapshot()))))
	}))
	t.Cleanup(up.Close)
	transport := &http.Transport{Proxy: nil}
	t.Cleanup(transport.CloseIdleConnections)
	client, err := codearts.New(codearts.Config{
		HTTPClient: &http.Client{Timeout: 5 * time.Second, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Scheme != "http" || r.URL.Host != strings.TrimPrefix(up.URL, "http://") {
				return nil, fmt.Errorf("test transport rejected a non-stub destination")
			}
			return transport.RoundTrip(r)
		})},
		Endpoints: codearts.Endpoints{
			AuthorizeURL: up.URL + "/authorize", TokenURL: up.URL + "/token",
			IdentityURL: up.URL + "/identity", ChatURL: up.URL + "/api/v2/chat/completions",
			AgentListURL: up.URL + "/agents", AgentDetailURL: up.URL + "/agent-detail",
			BuiltinModelsURL: up.URL + "/builtin", BenefitConfigURL: up.URL + "/benefit",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	h, _, protocol, _, gs := codeArtsHarness(t)
	protocol.chat = func(ctx context.Context, req codearts.ChatRequest) (io.ReadCloser, error) {
		return client.ChatStream(ctx, codearts.Credential{
			AccessKey: "SYNTHETIC_IMAGE_ACCESS", SecretKey: "SYNTHETIC_IMAGE_SECRET",
			SecurityToken: "SYNTHETIC_IMAGE_TOKEN", ExpiresAt: time.Now().Add(time.Hour),
		}, req)
	}
	return h, capture, protocol, gs
}

func codeArtsImageJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func codeArtsImagePart(path, image, detail string) map[string]any {
	switch path {
	case "/v1/responses":
		part := map[string]any{"type": "input_image", "image_url": image}
		if detail != "" {
			part["detail"] = detail
		}
		return part
	case "/v1/messages":
		source := map[string]any{"type": "url", "url": image}
		if strings.HasPrefix(image, "data:") {
			pieces := strings.SplitN(strings.TrimPrefix(image, "data:"), ";base64,", 2)
			source = map[string]any{"type": "base64", "media_type": pieces[0], "data": pieces[1]}
		}
		return map[string]any{"type": "image", "source": source}
	default:
		url := map[string]any{"url": image}
		if detail != "" {
			url["detail"] = detail
		}
		return map[string]any{"type": "image_url", "image_url": url}
	}
}

func codeArtsImageRichBody(path string, stream bool) map[string]any {
	textType := "text"
	if path == "/v1/responses" {
		textType = "input_text"
	}
	first := []any{
		map[string]any{"type": textType, "text": "first image"},
		codeArtsImagePart(path, codeArtsImageHTTPS, "high"),
		map[string]any{"type": textType, "text": "between images"},
		codeArtsImagePart(path, codeArtsImagePNG, "low"),
	}
	last := []any{
		map[string]any{"type": textType, "text": "compare again"},
		codeArtsImagePart(path, codeArtsImageHTTP, "auto"),
		codeArtsImagePart(path, codeArtsImageGIF, ""),
	}
	parameters := map[string]any{"type": "object", "properties": map[string]any{"image_url": map[string]any{"type": "string"}}}
	function := map[string]any{"name": "lookup", "parameters": parameters}
	call := map[string]any{"id": "image-call", "type": "function", "function": map[string]any{"name": "lookup", "arguments": `{"query":"keep"}`}}
	body := map[string]any{"model": "codearts/Native-Model", "stream": stream, "max_tokens": 100}
	switch path {
	case "/v1/messages":
		body["system"] = "image rules"
		body["messages"] = []any{
			map[string]any{"role": "user", "content": first},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "text", "text": "prior answer"},
				map[string]any{"type": "tool_use", "id": "image-call", "name": "lookup", "input": map[string]any{"query": "keep"}},
			}},
			map[string]any{"role": "user", "content": append([]any{map[string]any{"type": "tool_result", "tool_use_id": "image-call", "content": "tool result preserved"}}, last...)},
		}
		body["tools"] = []any{map[string]any{"name": "lookup", "input_schema": parameters}}
		body["tool_choice"] = map[string]any{"type": "tool", "name": "lookup"}
	case "/v1/responses":
		delete(body, "max_tokens")
		body["max_output_tokens"] = 100
		body["instructions"] = "image rules"
		body["input"] = []any{
			map[string]any{"type": "message", "role": "user", "content": first},
			map[string]any{"type": "message", "role": "assistant", "content": "prior answer"},
			map[string]any{"type": "function_call", "call_id": "image-call", "name": "lookup", "arguments": `{"query":"keep"}`},
			map[string]any{"type": "function_call_output", "call_id": "image-call", "output": "tool result preserved"},
			map[string]any{"type": "message", "role": "user", "content": last},
		}
		body["tools"] = []any{map[string]any{"type": "function", "name": "lookup", "parameters": parameters}}
		body["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}
	default:
		body["messages"] = []any{
			map[string]any{"role": "system", "content": "image rules"},
			map[string]any{"role": "user", "content": first},
			map[string]any{"role": "assistant", "content": "prior answer", "tool_calls": []any{call}},
			map[string]any{"role": "tool", "tool_call_id": "image-call", "content": "tool result preserved"},
			map[string]any{"role": "user", "content": last},
		}
		body["tools"] = []any{map[string]any{"type": "function", "function": function}}
		body["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}
	}
	return body
}

func TestCodeArtsImagesAcrossPublicProtocols(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", path, stream), func(t *testing.T) {
				h, capture, _, _ := codeArtsImageHarness(t)
				w := codeArtsRequest(h, http.MethodPost, path, testAPIKey, codeArtsImageJSON(t, codeArtsImageRichBody(path, stream)))
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "你好") {
					t.Fatalf("response=%d %s", w.Code, w.Body.String())
				}
				if !stream && !json.Valid(w.Body.Bytes()) {
					t.Fatal("non-stream response is not JSON")
				}
				if stream {
					terminal := map[string]string{"/v1/chat/completions": "data: [DONE]", "/v1/responses": "event: response.completed", "/v1/messages": "event: message_stop"}[path]
					if !strings.Contains(w.Body.String(), terminal) || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
						t.Fatalf("stream did not complete in its public protocol: %s", w.Body.String())
					}
				}
				calls := capture.snapshot()
				if len(calls) != 1 || calls[0].method != http.MethodPost || calls[0].path != "/api/v2/chat/completions" {
					t.Fatalf("unexpected upstream sends: %+v", calls)
				}
				call := calls[0]
				sum := sha256.Sum256(call.body)
				if call.header.Get("X-Sdk-Content-Sha256") != hex.EncodeToString(sum[:]) || !strings.HasPrefix(call.header.Get("Authorization"), "SDK-HMAC-SHA256 ") || call.header.Get("X-Auth-Token") != "SYNTHETIC_IMAGE_TOKEN" {
					t.Fatal("final image body was not sent with CodeArts SDK authentication")
				}
				var doc struct {
					Model      string           `json:"model"`
					Stream     bool             `json:"stream"`
					Messages   []map[string]any `json:"messages"`
					Tools      []map[string]any `json:"tools"`
					ToolChoice map[string]any   `json:"tool_choice"`
				}
				if err := json.Unmarshal(call.body, &doc); err != nil {
					t.Fatal(err)
				}
				if doc.Model != "Native-Model" || !doc.Stream || len(doc.Messages) != 5 {
					t.Fatalf("native model/history changed: %s", call.body)
				}
				for i, role := range []string{"system", "user", "assistant", "tool", "user"} {
					if doc.Messages[i]["role"] != role {
						t.Fatalf("history role %d=%v", i, doc.Messages[i]["role"])
					}
				}
				first := []any{map[string]any{"type": "text", "text": "first image"}, codeArtsImagePart("", codeArtsImageHTTPS, "high"), map[string]any{"type": "text", "text": "between images"}, codeArtsImagePart("", codeArtsImagePNG, "low")}
				last := []any{map[string]any{"type": "text", "text": "compare again"}, codeArtsImagePart("", codeArtsImageHTTP, "auto"), codeArtsImagePart("", codeArtsImageGIF, "")}
				if path == "/v1/messages" {
					first[1], first[3] = codeArtsImagePart("", codeArtsImageHTTPS, ""), codeArtsImagePart("", codeArtsImagePNG, "")
					last[1] = codeArtsImagePart("", codeArtsImageHTTP, "")
				}
				if !reflect.DeepEqual(doc.Messages[1]["content"], first) || !reflect.DeepEqual(doc.Messages[4]["content"], last) {
					t.Fatalf("text/image ordering, URL/base64 or detail was lost: %s", call.body)
				}
				assistant := doc.Messages[2]
				if path == "/v1/messages" {
					if !reflect.DeepEqual(assistant["content"], []any{map[string]any{"type": "text", "text": "prior answer"}}) {
						t.Fatalf("assistant text lost: %v", assistant)
					}
				} else if assistant["content"] != "prior answer" {
					t.Fatalf("assistant text lost: %v", assistant)
				}
				toolCalls, _ := assistant["tool_calls"].([]any)
				if len(toolCalls) != 1 || doc.Messages[3]["content"] != "tool result preserved" || doc.Messages[3]["tool_call_id"] != "image-call" {
					t.Fatalf("paired tool history lost: %s", call.body)
				}
				toolCall, _ := toolCalls[0].(map[string]any)
				fn, _ := toolCall["function"].(map[string]any)
				if toolCall["id"] != "image-call" || fn["name"] != "lookup" || fn["arguments"] != `{"query":"keep"}` || len(doc.Tools) != 1 || !strings.Contains(string(call.body), `"image_url":{"type":"string"}`) || !strings.Contains(codeArtsImageJSON(t, doc.ToolChoice), "lookup") {
					t.Fatal("image normalization changed tool arguments, schema or choice")
				}
			})
		}
	}
}

func codeArtsImageSingleBody(path string, stream bool, part map[string]any) map[string]any {
	body := map[string]any{"model": "codearts/Native-Model", "stream": stream, "max_tokens": 100}
	message := map[string]any{"role": "user", "content": []any{part}}
	if path == "/v1/responses" {
		body["input"] = []any{message}
	} else {
		body["messages"] = []any{message}
	}
	return body
}

func TestCodeArtsInvalidImagesNeverSendUpstream(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		t.Run(path, func(t *testing.T) {
			h, capture, protocol, _ := codeArtsImageHarness(t)
			cases := []struct {
				name string
				part map[string]any
			}{
				{"missing-url", map[string]any{"type": "image_url", "image_url": map[string]any{}}},
				{"file-id-only", map[string]any{"type": "input_image", "file_id": "synthetic-file"}},
				{"file-scheme", codeArtsImagePart(path, "file:///synthetic.png", "")},
				{"invalid-base64", codeArtsImagePart(path, "data:image/png;base64,@@@", "")},
				{"unsupported-mime", codeArtsImagePart(path, "data:image/svg+xml;base64,PHN2Zy8+", "")},
				{"audio", map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": "AA==", "format": "wav"}}},
				{"file", map[string]any{"type": "input_file", "file_id": "synthetic-file"}},
			}
			if path == "/v1/messages" {
				cases[0].part = map[string]any{"type": "image", "source": map[string]any{"type": "url"}}
				cases[1].part = map[string]any{"type": "image", "source": map[string]any{"type": "url", "file_id": "synthetic-file"}}
			}
			for _, tc := range cases {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
						w := codeArtsRequest(h, http.MethodPost, path, testAPIKey, codeArtsImageJSON(t, codeArtsImageSingleBody(path, stream, tc.part)))
						if w.Code != http.StatusBadRequest {
							t.Fatalf("invalid content returned %d: %s", w.Code, w.Body.String())
						}
						if len(capture.snapshot()) != 0 {
							t.Fatal("invalid content reached HTTP upstream")
						}
						protocol.mu.Lock()
						count := len(protocol.calls)
						protocol.mu.Unlock()
						if count != 0 {
							t.Fatal("invalid content reached the protocol before validation")
						}
					})
				}
			}
		})
	}
}

func TestCodeArtsImagesKeepLegacyKeyAndWorkBuddyIsolation(t *testing.T) {
	h, capture, protocol, gs := codeArtsImageHarness(t)
	legacy, err := gs.CreateKey("legacy-images", "huawei")
	if err != nil {
		t.Fatal(err)
	}
	if err := gs.SetAccountGroups("wb-image-account", []string{"huawei"}); err != nil {
		t.Fatal(err)
	}
	var wbCapture codeArtsImageCapture
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseOK, true })
	up.HTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		wbCapture.record(r)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sseOK))}, nil
	})
	h.cfg.Pool = testPoolWith(&auth.Auth{UID: "wb-image-account", AccessToken: "SYNTHETIC_WB_IMAGE_TOKEN", ExpiresAt: 9999999999})
	h.cfg.Upstream = up
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		for _, stream := range []bool{false, true} {
			body := codeArtsImageRichBody(path, stream)
			w := codeArtsRequest(h, http.MethodPost, path, legacy.Key, codeArtsImageJSON(t, body))
			if w.Code != http.StatusForbidden {
				t.Fatalf("legacy WorkBuddy key reached CodeArts through %s: %d %s", path, w.Code, w.Body.String())
			}
			body["model"] = "glm-5v-turbo"
			w = codeArtsRequest(h, http.MethodPost, path, legacy.Key, codeArtsImageJSON(t, body))
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "你好") {
				t.Fatalf("legacy WorkBuddy image route %s failed: %d %s", path, w.Code, w.Body.String())
			}
		}
	}
	if len(capture.snapshot()) != 0 || len(protocol.calls) != 0 {
		t.Fatal("WorkBuddy image request crossed the CodeArts boundary")
	}
	calls := wbCapture.snapshot()
	if len(calls) != 6 {
		t.Fatalf("WorkBuddy image sends=%d, want 6", len(calls))
	}
	for _, call := range calls {
		if call.header.Get("Authorization") != "Bearer SYNTHETIC_WB_IMAGE_TOKEN" {
			t.Fatal("legacy WorkBuddy authentication changed")
		}
		for _, image := range []string{codeArtsImageHTTPS, codeArtsImageHTTP, codeArtsImagePNG, codeArtsImageGIF} {
			if !strings.Contains(string(call.body), image) {
				t.Fatalf("WorkBuddy image was lost: %s", call.body)
			}
		}
	}
}

func TestCodeArtsImagesSurviveResponsesPreviousResponseID(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("continuation-stream=%t", stream), func(t *testing.T) {
			h, capture, _, _ := codeArtsImageHarness(t)
			first := codeArtsImageRichBody("/v1/responses", false)
			w := codeArtsRequest(h, http.MethodPost, "/v1/responses", testAPIKey, codeArtsImageJSON(t, first))
			var response struct {
				ID string `json:"id"`
			}
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.ID == "" {
				t.Fatalf("first response=%d %s", w.Code, w.Body.String())
			}
			followup := map[string]any{
				"model": "codearts/Native-Model", "stream": stream, "max_output_tokens": 100,
				"previous_response_id": response.ID, "instructions": "current image rules", "tools": first["tools"],
				"input": []any{map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "input_text", "text": "followup image"},
					codeArtsImagePart("/v1/responses", codeArtsImageGIF, "high"),
				}}},
			}
			w = codeArtsRequest(h, http.MethodPost, "/v1/responses", testAPIKey, codeArtsImageJSON(t, followup))
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "你好") || stream && !strings.Contains(w.Body.String(), "response.completed") {
				t.Fatalf("continuation=%d %s", w.Code, w.Body.String())
			}
			calls := capture.snapshot()
			if len(calls) != 2 {
				t.Fatalf("upstream sends=%d, want exactly one per turn", len(calls))
			}
			var original, continued struct {
				Messages []map[string]any `json:"messages"`
			}
			if json.Unmarshal(calls[0].body, &original) != nil || json.Unmarshal(calls[1].body, &continued) != nil || len(original.Messages) != 5 || len(continued.Messages) != 7 {
				t.Fatalf("history did not restore the complete image/tool transcript: %s", calls[1].body)
			}
			if continued.Messages[0]["content"] != "current image rules" || !reflect.DeepEqual(continued.Messages[1:5], original.Messages[1:]) || continued.Messages[5]["role"] != "assistant" || continued.Messages[5]["content"] != "你好" {
				t.Fatalf("stored image history or assistant was changed: %s", calls[1].body)
			}
			want := []any{map[string]any{"type": "text", "text": "followup image"}, codeArtsImagePart("", codeArtsImageGIF, "high")}
			if !reflect.DeepEqual(continued.Messages[6]["content"], want) {
				t.Fatalf("new image was lost after restoring history: %s", calls[1].body)
			}
		})
	}
}

func TestCodeArtsImagesRespectExistingRequestBodyLimit(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		t.Run(path, func(t *testing.T) {
			h, capture, protocol, _ := codeArtsImageHarness(t)
			// This is the same live byte limit used by max_request_body_mb=1.
			h.featuresMu.Lock()
			h.maxRequestBody = 1_000_000
			h.featuresMu.Unlock()
			image := "data:" + "image/png;base64," + strings.Repeat("A", 1_000_004)
			body := codeArtsImageSingleBody(path, false, codeArtsImagePart(path, image, ""))
			w := codeArtsRequest(h, http.MethodPost, path, testAPIKey, codeArtsImageJSON(t, body))
			if w.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("oversize image returned %d: %s", w.Code, w.Body.String())
			}
			if len(capture.snapshot()) != 0 || len(protocol.calls) != 0 {
				t.Fatal("oversize image was dispatched before the request body limit")
			}
		})
	}
}
