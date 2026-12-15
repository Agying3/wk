package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestApplicationHealthUsesActualPortAndRelease(t *testing.T) {
	for _, tc := range []struct {
		name, reported string
		status         int
		ready          bool
		wantError      bool
		healthStatus   int
	}{
		{"actual", "candidate-b", 200, true, false, 200},
		{"other-release", "active-a", 200, true, true, 200},
		{"not-ready", "candidate-b", 503, false, true, 200},
		{"account-unhealthy", "candidate-b", 200, true, true, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/readyz" && r.URL.Path != "/healthz" {
					t.Error("wrong health endpoint")
				}
				w.Header().Set("X-WorkBuddy-Release", tc.reported)
				status := tc.status
				if r.URL.Path == "/healthz" {
					status = tc.healthStatus
				}
				w.WriteHeader(status)
				fmt.Fprintf(w, `{"ready":%t,"release":%q}`, tc.ready, tc.reported)
			}))
			defer server.Close()
			err := probeApplicationHealth(strings.TrimPrefix(server.URL, "http://"), "candidate-b")
			if (err != nil) != tc.wantError {
				t.Fatalf("health error = %v", err)
			}
		})
	}
}

func TestHealthProcessFlags(t *testing.T) {
	args := []string{"/app/wb2api", "-config", "/app/first.json", "-control", "/run/control.sock", "--config=/app/shared.json", "-release", "a", "--release=candidate-b"}
	if processFlag(args, "config", "config.json") != "/app/shared.json" || processFlag(args, "release", "") != "candidate-b" || processFlag(args, "missing", "default") != "default" {
		t.Fatal("process identity flags lost")
	}
	for _, stop := range []string{"--", "positional"} {
		if processFlag([]string{"wb2api", "-release=first", stop, "-release=ignored"}, "release", "") != "first" {
			t.Fatal("flags after parser stop were accepted")
		}
	}
}
