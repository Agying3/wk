package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
)

func postBodyLimit(h authedHandler, patch string) int {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/config", strings.NewReader(patch))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestAdminBodyLimitAliasAndConcurrentWriters(t *testing.T) {
	h, path := newBodyLimitEnv(t, Config{Region: "cn", MaxRequestBodyBytes: 12_000_000})
	const seed = `{"max_request_body_mib":7,"region":"cn","unknown":{"keep":true},"schedule":{"checkin_hours":[9]}}`
	if err := os.WriteFile(path, []byte(seed), 0600); err != nil {
		t.Fatal(err)
	}
	// An effective startup override can differ from the file. An omitted
	// field leaves both values in place, even for a legacy document.
	doAdminConfig(t, h, http.MethodPost, map[string]any{"max_request_body": map[string]any{}})
	raw, err := os.ReadFile(path)
	var before map[string]any
	if err != nil || json.Unmarshal(raw, &before) != nil || before["max_request_body_mib"] != float64(7) ||
		before["max_request_body_mb"] != nil || h.currentMaxRequestBody() != 12_000_000 {
		t.Fatal("empty patch changed the saved or effective limit")
	}
	if code := postBodyLimit(h, `{"max_request_body":{"mb":0,"mib":3}}`); code != 400 || h.currentMaxRequestBody() != 12_000_000 {
		t.Fatalf("invalid current key fell back to legacy key: %d", code)
	}
	if code := postBodyLimit(h, `{"max_request_body":{"mib":3}}`); code != 200 || h.currentMaxRequestBody() != 3_000_000 {
		t.Fatalf("legacy patch failed: %d", code)
	}
	start := make(chan struct{})
	done := make(chan error, 3)
	go func() { <-start; done <- h.promoteMixedRegionIfNeeded("global") }()
	go func() { <-start; done <- h.persistWatchConfig(WatchConfig{IntervalSeconds: 307}) }()
	go func() {
		<-start
		if code := postBodyLimit(h, `{"max_request_body":{"mb":16,"mib":3}}`); code != 200 {
			done <- fmt.Errorf("body limit patch: HTTP %d", code)
			return
		}
		done <- nil
	}()
	close(start)
	for range 3 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	var saved struct {
		MB       int                 `json:"max_request_body_mb"`
		Legacy   json.RawMessage     `json:"max_request_body_mib"`
		Region   string              `json:"region"`
		Unknown  struct{ Keep bool } `json:"unknown"`
		Schedule struct {
			Hours []int `json:"checkin_hours"`
		} `json:"schedule"`
		AutoEnroll struct{ Watch WatchConfig } `json:"autoenroll"`
	}
	raw, err = os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &saved) != nil {
		t.Fatal("saved config not readable")
	}
	if saved.MB != 16 || saved.Legacy != nil || saved.Region != "all" || !saved.Unknown.Keep ||
		len(saved.Schedule.Hours) != 1 || saved.Schedule.Hours[0] != 9 || saved.AutoEnroll.Watch.IntervalSeconds != 307 ||
		h.currentMaxRequestBody() != 16_000_000 {
		t.Fatal("concurrent patch lost a field or published a stale limit")
	}
}

func TestAdminBodyLimitFailedWritePreservesRuntime(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses read-only proc fd directory")
	}
	f, err := os.CreateTemp(t.TempDir(), "config")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const seed = `{"max_request_body_mb":4}`
	if _, err = f.WriteString(seed); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{ConfigPath: fmt.Sprintf("/proc/self/fd/%d", f.Fd()), MaxRequestBodyBytes: 4_000_000})
	code := postBodyLimit(h, `{"max_request_body":{"mb":9}}`)
	raw, err := os.ReadFile(f.Name())
	if code != 500 || h.currentMaxRequestBody() != 4_000_000 || err != nil || string(raw) != seed {
		t.Fatalf("unexpected config state after failed save: HTTP %d", code)
	}
}
