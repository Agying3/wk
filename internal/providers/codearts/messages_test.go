package codearts

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func imageMessageJSON(t *testing.T, parts ...any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal([]any{map[string]any{"role": "user", "content": parts}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func testImageDataURL(t *testing.T, format string) string {
	t.Helper()
	var encoded bytes.Buffer
	img := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.NRGBA{R: 30, G: 60, B: 90, A: 255})
	var err error
	switch format {
	case "png":
		err = png.Encode(&encoded, img)
	case "jpeg":
		err = jpeg.Encode(&encoded, img, nil)
	case "gif":
		err = gif.Encode(&encoded, img, nil)
	case "webp":
		var decoded []byte
		decoded, err = base64.StdEncoding.DecodeString("UklGRiIAAABXRUJQVlA4IBYAAAAwAQCdASoBAAEADsD+JaQAA3AAAAAA")
		_, _ = encoded.Write(decoded)
	default:
		t.Fatal("unexpected test format")
	}
	if err != nil {
		t.Fatal(err)
	}
	return "data:" + "image/" + format + ";base64," + base64.StdEncoding.EncodeToString(encoded.Bytes())
}

func TestNormalizeMessagesImageFormatsAndDetails(t *testing.T) {
	urls := []string{"http://example.test/a.png?query=test%20value", "https://example.test/b.jpg"}
	for _, format := range []string{"png", "jpeg", "gif", "webp"} {
		urls = append(urls, testImageDataURL(t, format))
	}
	for i, imageURL := range urls {
		for _, detail := range []string{"", "auto", "low", "high", "original"} {
			for _, kind := range []string{"image_url_string", "image_url_object", "input_image"} {
				t.Run(kind+"/"+detail+"/"+strconv.Itoa(i), func(t *testing.T) {
					part := map[string]any{"type": "image_url", "image_url": imageURL}
					if kind == "input_image" {
						part["type"] = "input_image"
					}
					if kind == "image_url_object" {
						object := map[string]any{"url": imageURL}
						if detail != "" {
							object["detail"] = detail
						}
						part["image_url"] = object
					} else if detail != "" {
						part["detail"] = detail
					}
					raw, err := NormalizeMessages(imageMessageJSON(t, part))
					if err != nil {
						t.Fatal(err)
					}
					var messages []struct {
						Content []struct {
							Type     string            `json:"type"`
							ImageURL map[string]string `json:"image_url"`
						} `json:"content"`
					}
					if json.Unmarshal(raw, &messages) != nil || len(messages) != 1 || len(messages[0].Content) != 1 || messages[0].Content[0].Type != "image_url" {
						t.Fatal("image was not normalized")
					}
					image := messages[0].Content[0].ImageURL
					if image["url"] != imageURL || image["detail"] != detail {
						t.Fatal("image URL or detail changed")
					}
				})
			}
		}
	}
}

func TestNormalizeMessagesPreservesTextAndNativeToolHistory(t *testing.T) {
	const unchanged = ` [ {"role":"system","content":"keep <&>"}, {"role":"assistant","content":null,"tool_calls":[{"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{\"image_url\":\"not an image\",\"input_audio\":true}"}}]}, {"role":"tool","tool_call_id":"call-1","content":"{\"image_url\":\"tool result\",\"audio\":true}"} ] `
	got, err := NormalizeMessages(json.RawMessage(unchanged))
	if err != nil || string(got) != unchanged {
		t.Fatal("plain text/tool history representation changed or was scanned")
	}
	var messages []json.RawMessage
	_ = json.Unmarshal([]byte(unchanged), &messages)
	user := imageMessageJSON(t,
		map[string]any{"type": "input_text", "text": "before <&>", "annotations": []any{map[string]any{"type": "citation", "image_url": "metadata-only"}}, "cache_control": map[string]any{"type": "ephemeral"}},
		map[string]any{"type": "image_url", "image_url": "https://example.test/image.png"},
		map[string]any{"type": "text", "text": "between"},
		map[string]any{"type": "input_image", "image_url": testImageDataURL(t, "png"), "detail": "original"},
		map[string]any{"type": "text", "text": "after"},
	)
	var userMessages []json.RawMessage
	_ = json.Unmarshal(user, &userMessages)
	messages = append(messages, userMessages[0])
	raw, _ := json.Marshal(messages)
	got, err = NormalizeMessages(raw)
	if err != nil {
		t.Fatal(err)
	}
	var normalized []json.RawMessage
	if json.Unmarshal(got, &normalized) != nil || len(normalized) != 4 {
		t.Fatal("message order/count changed")
	}
	for i := 0; i < 3; i++ {
		var before, after any
		_ = json.Unmarshal(messages[i], &before)
		_ = json.Unmarshal(normalized[i], &after)
		if !reflect.DeepEqual(before, after) {
			t.Fatal("native tool history changed")
		}
	}
	var final struct {
		Content []map[string]json.RawMessage `json:"content"`
	}
	_ = json.Unmarshal(normalized[3], &final)
	if len(final.Content) != 5 || string(final.Content[0]["type"]) != `"text"` || string(final.Content[0]["text"]) != `"before \u003c\u0026\u003e"` || string(final.Content[2]["text"]) != `"between"` || string(final.Content[4]["text"]) != `"after"` || len(final.Content[0]["annotations"]) == 0 || len(final.Content[0]["cache_control"]) == 0 {
		t.Fatal("mixed content order, text or metadata changed")
	}
	for _, raw := range []string{"[]", `[{"role":"assistant","tool_calls":[]}]`} {
		if _, err := NormalizeMessages(json.RawMessage(raw)); err != nil {
			t.Fatal("empty messages/tool-only message compatibility changed")
		}
	}
}

func invalidImageRequests(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	imagePart := func(url any) json.RawMessage {
		return imageMessageJSON(t, map[string]any{"type": "image_url", "image_url": url})
	}
	dataPrefix := "data:" + "image/"
	validPNG := testImageDataURL(t, "png")
	cases := map[string]json.RawMessage{
		"empty-url": imagePart(""), "blank-url": imagePart(" "), "unsupported-scheme": imagePart("file:///private-image.png"),
		"relative-url": imagePart("/image.png"), "missing-host": imagePart("https:///image.png"), "bad-escape": imagePart("https://example.test/%zz"),
		"userinfo": imagePart("https://private:secret@example.test/image.png"), "fragment": imagePart("https://example.test/a.png#private"),
		"port": imagePart("https://example.test:99999/a.png"), "bad-port": imagePart("https://example.test:/a.png"), "backslash": imagePart("https://example.test/\\a.png"),
		"empty-data": imagePart(dataPrefix + "png;base64,"), "bad-base64": imagePart(dataPrefix + "png;base64,not-base64!"),
		"data-text":     imagePart(dataPrefix + "png;base64," + base64.StdEncoding.EncodeToString([]byte("private-not-an-image"))),
		"mime-mismatch": imagePart(strings.Replace(validPNG, "/png;", "/jpeg;", 1)), "svg": imagePart(dataPrefix + "svg+xml;base64,PHN2Zy8+"),
		"base64-whitespace": imagePart(validPNG + "\n"), "base64-trailing-invalid": imagePart(validPNG + "!"),
		"data-parameters":         imagePart(strings.Replace(validPNG, ";base64", ";charset=utf-8;base64", 1)),
		"truncated-image-header":  imagePart(dataPrefix + "png;base64," + base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\n"))),
		"truncated-webp":          imagePart(dataPrefix + "webp;base64," + base64.StdEncoding.EncodeToString([]byte("RIFF\x20\x00\x00\x00WEBP"))),
		"bad-detail":              imagePart(map[string]any{"url": "https://example.test/a.png", "detail": "private"}),
		"null-detail":             imagePart(map[string]any{"url": "https://example.test/a.png", "detail": nil}),
		"conflicting-detail":      imageMessageJSON(t, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.test/a.png", "detail": "low"}, "detail": "high"}),
		"file-id-only":            imageMessageJSON(t, map[string]any{"type": "input_image", "file_id": "file-private"}),
		"image-with-audio":        imageMessageJSON(t, map[string]any{"type": "image_url", "image_url": "https://example.test/a.png", "input_audio": map[string]any{"data": "private"}}),
		"image-with-text":         imageMessageJSON(t, map[string]any{"type": "image_url", "image_url": "https://example.test/a.png", "text": "private"}),
		"nested-image-with-media": imagePart(map[string]any{"url": "https://example.test/a.png", "audio": "private"}),
		"text-with-image":         imageMessageJSON(t, map[string]any{"type": "text", "text": "hi", "image_url": "https://example.test/a.png"}),
		"null-text":               imageMessageJSON(t, map[string]any{"type": "text", "text": nil}),
		"audio":                   imageMessageJSON(t, map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": "private", "format": "wav"}}),
		"video":                   imageMessageJSON(t, map[string]any{"type": "video_url", "video_url": "https://example.test/private.mp4"}),
		"file":                    imageMessageJSON(t, map[string]any{"type": "input_file", "file_id": "private"}),
		"unknown-type":            imageMessageJSON(t, map[string]any{"type": "private", "text": "hi"}), "no-type": imageMessageJSON(t, map[string]any{"image_url": "https://example.test/a.png"}),
		"string-part": imageMessageJSON(t, "private"), "non-object-message": json.RawMessage(`[null]`),
		"non-array-messages": json.RawMessage(`{"role":"user","content":"text"}`),
	}
	for _, key := range []string{"image_file", "images", "files", "attachments", "input_audio"} {
		raw, _ := json.Marshal([]any{map[string]any{"role": "user", "content": "text", key: "private"}})
		cases["direct-"+key] = raw
		cases["text-"+key] = imageMessageJSON(t, map[string]any{"type": "text", "text": "hi", key: "private"})
	}
	return cases
}

func TestChatRejectsInvalidImagesAndMediaBeforeHTTP(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	client := testClient(t, server, Config{})
	credential := testCredential(t)
	for name, raw := range invalidImageRequests(t) {
		t.Run(name, func(t *testing.T) {
			body, err := client.ChatStream(context.Background(), credential, ChatRequest{Model: "model", Messages: raw})
			if body != nil {
				_ = body.Close()
				t.Fatal("invalid content produced a stream")
			}
			var failure *Error
			if !errors.As(err, &failure) || failure.Kind != KindInvalidRequest || failure.Action != ActionFixRequest || failure.Scope != ScopeRequest || (failure.Code != "codearts_invalid_image" && failure.Code != "codearts_unsupported_content") {
				t.Fatalf("expected a safe content error, got %v", err)
			}
			if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "example.test") || strings.Contains(err.Error(), "base64") {
				t.Fatal("error exposed input content")
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatal("invalid content reached HTTP")
	}
}

func TestChatImagesReachHTTPAndSignNormalizedBytes(t *testing.T) {
	dataURL := testImageDataURL(t, "png")
	var calls atomic.Int64
	var imageURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/chat" {
			t.Error("gateway fetched an image URL")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			Messages []struct {
				Content []map[string]json.RawMessage `json:"content"`
			} `json:"messages"`
			Tools json.RawMessage `json:"tools"`
		}
		if json.Unmarshal(body, &payload) != nil || len(payload.Messages) != 1 || len(payload.Messages[0].Content) != 4 {
			t.Error("HTTP did not receive all mixed image/text parts")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		parts := payload.Messages[0].Content
		for i, expected := range map[int]string{1: imageURL, 3: dataURL} {
			var image map[string]string
			if string(parts[i]["type"]) != `"image_url"` || json.Unmarshal(parts[i]["image_url"], &image) != nil || image["url"] != expected {
				t.Error("image did not reach HTTP in canonical form")
			}
			if i == 3 && image["detail"] != "original" {
				t.Error("original detail was not preserved")
			}
		}
		if string(parts[0]["text"]) != `"before \u003c\u0026\u003e"` || string(parts[2]["text"]) != `"between"` || !bytes.Contains(payload.Tools, []byte(`"image_url"`)) {
			t.Error("text or native tool schema changed")
		}
		digest := sha256.Sum256(body)
		bodyHash := hex.EncodeToString(digest[:])
		if r.Header.Get("X-Sdk-Content-Sha256") != bodyHash {
			t.Error("hash does not cover transmitted normalized bytes")
		}
		const names = "accept;app-id;content-type;host;is_confidential;maas_type;x-auth-token;x-language;x-sdk-content-sha256;x-sdk-date;x-security-token;x-snap-traceid"
		headers := "accept:text/event-stream\napp-id:CodeAgent3.0\ncontent-type:application/json\nhost:" + r.Host +
			"\nis_confidential:false\nmaas_type:benefit\nx-auth-token:test-security\nx-language:zh-cn\nx-sdk-content-sha256:" + bodyHash +
			"\nx-sdk-date:20261208T010203Z\nx-security-token:test-security\nx-snap-traceid:image-trace\n"
		canonical := "POST\n/chat/\n\n" + headers + "\n" + names + "\n" + bodyHash
		digest = sha256.Sum256([]byte(canonical))
		mac := hmac.New(sha256.New, []byte("test-sk"))
		_, _ = io.WriteString(mac, "SDK-HMAC-SHA256\n20261208T010203Z\n"+hex.EncodeToString(digest[:]))
		expected := "SDK-HMAC-SHA256 Access=test-ak, SignedHeaders=" + names + ", Signature=" + hex.EncodeToString(mac.Sum(nil))
		if r.Header.Get("Authorization") != expected {
			t.Error("signature does not authenticate normalized image bytes")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	imageURL = server.URL + "/image-not-fetched.png"
	client := testClient(t, server, Config{})
	raw := imageMessageJSON(t,
		map[string]any{"type": "input_text", "text": "before <&>"},
		map[string]any{"type": "image_url", "image_url": imageURL},
		map[string]any{"type": "text", "text": "between"},
		map[string]any{"type": "input_image", "image_url": dataURL, "detail": "original"},
	)
	body, err := client.ChatStream(context.Background(), testCredential(t), ChatRequest{
		Model: "model", Messages: raw, TraceID: "image-trace", Benefit: true,
		Tools: json.RawMessage(`[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"image_url":{"type":"string"},"input_audio":{"type":"string"}}}}}]`),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if _, err := io.Copy(io.Discard, body); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("expected one chat request and no image downloads")
	}
}
