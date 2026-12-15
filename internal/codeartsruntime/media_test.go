package codeartsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"workbuddy2api/internal/providers/codearts"
)

func TestChatTextImagesAndNativeToolsMediaBoundary(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantAllowed bool
	}{
		{
			name:        "tool schema media property names are ordinary schema",
			body:        `{"messages":[{"role":"user","content":"Find a document"}],"tools":[{"type":"function","function":{"name":"find","parameters":{"type":"object","properties":{"image_url":{"type":"string"},"input_audio":{"type":"string"},"input_file":{"type":"string"},"video_url":{"type":"string"}}}}}]}`,
			wantAllowed: true,
		},
		{
			name:        "tool argument and message JSON strings are text",
			body:        `{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"call-1","type":"function","function":{"name":"find","arguments":"{\"image_url\":\"an ordinary argument\"}"}}]},{"role":"tool","tool_call_id":"call-1","content":"{\"type\":\"input_audio\",\"input_file\":\"ordinary text\"}"}]}`,
			wantAllowed: true,
		},
		{
			name:        "typed text parts",
			body:        `{"messages":[{"role":"user","content":[{"type":"text","text":"image_url is a property name"},{"type":"input_text","text":"Read this text"}]}]}`,
			wantAllowed: true,
		},
		{name: "image part", body: `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.invalid/image"}}]}]}`, wantAllowed: true},
		{name: "input image part", body: `{"messages":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.invalid/image"}]}]}`, wantAllowed: true},
		{name: "audio part", body: `{"messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"fake","format":"wav"}}]}]}`},
		{name: "file part", body: `{"messages":[{"role":"user","content":[{"type":"input_file","file_id":"fake"}]}]}`},
		{name: "video part", body: `{"messages":[{"role":"user","content":[{"type":"video_url","video_url":"https://example.invalid/video"}]}]}`},
		{name: "unknown part type fails closed", body: `{"messages":[{"role":"user","content":[{"type":"future_media","data":"fake"}]}]}`},
		{name: "direct message media", body: `{"messages":[{"role":"user","content":"Text","input_audio":{"data":"fake"}}]}`},
		{name: "direct content media object", body: `{"messages":[{"role":"user","content":{"image_url":"https://example.invalid/image"}}]}`},
		{name: "media disguised as text part", body: `{"messages":[{"role":"user","content":[{"type":"text","text":"Text","input_file":{"file_id":"fake"}}]}]}`},
		{name: "text part requires string", body: `{"messages":[{"role":"user","content":[{"type":"text","text":null}]}]}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, secrets, p := fixtures()
			r := testRuntime(t, a, secrets, p)
			seedAccount(t, r, p, "ca_media", false)
			lease, err := r.PickLease(context.Background(), "shared-model", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Release(context.Background())
			var body map[string]any
			if err := json.Unmarshal([]byte(tc.body), &body); err != nil {
				t.Fatal(err)
			}
			stream, err := lease.ChatStream(context.Background(), body, "media-boundary")
			if tc.wantAllowed {
				if err != nil || stream == nil || p.chats.Load() != 1 {
					t.Fatalf("text/tool request was rejected: %v", err)
				}
				_ = stream.Close()
				return
			}
			if stream != nil || (!errors.Is(err, ErrModels) && codearts.Classify(err).Kind != codearts.KindInvalidRequest) || p.chats.Load() != 0 {
				t.Fatalf("unsupported media reached protocol: %v", err)
			}
		})
	}
}

func TestImageSupportAvailableToExistingAccountsWithoutStateWrite(t *testing.T) {
	a, secrets, p := fixtures()
	r := testRuntime(t, a, secrets, p)
	seedAccount(t, r, p, "ca_images", false)
	before, err := r.view(context.Background())
	if err != nil || before.Accounts["ca_images"].Capabilities.Images {
		t.Fatalf("unexpected pre-image account state: %v", err)
	}
	account, err := r.Get(context.Background(), "ca_images")
	if err != nil || !account.Capabilities.Images {
		t.Fatalf("existing account did not gain adapter image support: %v", err)
	}
	accounts, err := r.List(context.Background())
	if err != nil || len(accounts) != 1 || !accounts[0].Capabilities.Images {
		t.Fatalf("account listing hid adapter image support: %v", err)
	}
	after, err := r.view(context.Background())
	if err != nil || after.Accounts["ca_images"].Capabilities.Images || account.Generation != before.Accounts["ca_images"].Generation {
		t.Fatalf("read-only capability projection modified account state: %v", err)
	}
}
