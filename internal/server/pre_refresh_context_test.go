package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

func TestChatPreRefreshCancellationReleasesLeaseWithoutPenalty(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		name := "cancel"
		if deadline {
			name = "deadline"
		}
		t.Run(name, func(t *testing.T) {
			started, finished := make(chan struct{}), make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			var calls atomic.Int32
			up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseOK, true })
			up.HTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if calls.Add(1) != 1 || !strings.HasSuffix(r.URL.Path, "/token/refresh") {
					t.Errorf("unexpected upstream request: %s", r.URL.Path)
					return nil, context.Canceled
				}
				close(started)
				defer close(finished)
				select {
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-release:
					return nil, context.Canceled
				}
			})
			a := &auth.Auth{UID: "refreshing", AccessToken: "fake-access", RefreshToken: "fake-refresh", ExpiresAt: 1}
			p := testPoolWith(a)
			p.SetMaxInFlight(1)
			h := newTestHandler(t, Config{Pool: p, Upstream: up})
			ctx, cancel := context.WithCancel(context.Background())
			if deadline {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 500*time.Millisecond)
			}
			defer cancel()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
			done := make(chan struct{})
			go func() { defer close(done); h.ServeHTTP(rec, req) }()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("pre-refresh never started")
			}
			before, _ := p.Status(a.UID)
			if before.InFlight != 1 {
				t.Fatalf("pre-refresh does not hold lease: %+v", before)
			}
			if !deadline {
				cancel()
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("handler did not return after request context ended")
			}
			select {
			case <-finished:
			case <-time.After(3 * time.Second):
				t.Fatal("refresh did not inherit request cancellation")
			}
			st, _ := p.Status(a.UID)
			if st.InFlight != 0 || st.ErrTotal != 0 || st.Disabled || st.Cooling {
				t.Fatalf("cancelled refresh leaked a lease or penalized account: %+v", st)
			}
			if calls.Load() != 1 || rec.Code != http.StatusRequestTimeout || !strings.Contains(rec.Body.String(), "request_cancelled") {
				t.Fatalf("unexpected cancellation response: calls=%d status=%d body=%s", calls.Load(), rec.Code, rec.Body)
			}
			if got := a.Snapshot(); got.AccessToken != "fake-access" || got.RefreshToken != "fake-refresh" {
				t.Fatal("cancelled refresh changed credentials")
			}
		})
	}
}
