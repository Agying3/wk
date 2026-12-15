package server

import (
	"net/http"
	"testing"
)

func TestRequestCaptureRedactsDeviceTokens(t *testing.T) {
	for _, key := range []string{"X-Device-Token", "device_token", "deviceToken"} {
		out := captureRedact(map[string]any{key: []any{"dummy-device-value"}}, nil, 0).(map[string]any)
		if out[key] != "[REDACTED]" {
			t.Fatalf("device credential field %q was not redacted", key)
		}
	}
}

func TestRequestCaptureRedactsOpaqueDeviceTokenEcho(t *testing.T) {
	s := &captureSession{}
	s.addSecrets(http.Header{"X-Device-Token": {"dummy-opaque-device-credential"}})
	if got := safeCaptureText("upstream echoed dummy-opaque-device-credential here", s.secrets); got != "upstream echoed [REDACTED] here" {
		t.Fatal("opaque device credential escaped capture redaction")
	}
}
