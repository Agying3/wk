package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/inference"
)

func TestInferenceRechecksAfterProxySelection(t *testing.T) {
	for _, mode := range []string{"disable", "redirect307", "redirect308", "success", "no_proxy"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			p := testPoolWith(&auth.Auth{UID: "admission", AccessToken: "synthetic", ExpiresAt: 9999999999})
			up := newFakeUpstream(t, func(string) (int, string, bool) { calls++; return 200, sseOK, true })
			up.DialProxy = func(uid, _ string) (*url.URL, error) {
				if mode == "disable" {
					p.Disable(uid, "manual disabled")
				}
				if mode == "no_proxy" {
					return nil, fmt.Errorf("synthetic proxy unavailable")
				}
				return nil, nil
			}
			if strings.HasPrefix(mode, "redirect") {
				up.HTTP.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					status := 307
					if mode == "redirect308" {
						status = 308
					}
					if calls > 1 {
						status = 200
					}
					return &http.Response{Request: req, StatusCode: status, Header: http.Header{"Location": []string{"/second"}}, Body: io.NopCloser(strings.NewReader(sseOK))}, nil
				})
			}
			logs := new(captureRequestLogStore)
			h := newTestHandler(t, Config{Pool: p, Upstream: up, MaxRotate: 3, RequestLogStore: logs})
			w := httptest.NewRecorder()
			r := refactorProtocolRequest("chat", false)
			o := new(inference.Observation)
			h.ServeHTTP(w, r.WithContext(inference.WithObservation(r.Context(), o)))
			wantCalls, wantStatus, wantUnknown := 1, 503, 1
			switch mode {
			case "disable":
				wantCalls, wantStatus, wantUnknown = 0, 403, 0
			case "no_proxy":
				wantCalls, wantUnknown = 0, 0
			case "success":
				wantStatus = 200
			}
			if calls != wantCalls || len(logs.records) != 1 || logs.records[0].UpstreamAttempts != wantCalls || w.Code != wantStatus {
				t.Fatalf("calls=%d logs=%d status=%d wanted calls=%d status=%d", calls, len(logs.records), w.Code, wantCalls, wantStatus)
			}
			status, ok := p.Status("admission")
			if !ok || status.InFlight != 0 || (mode != "success" && status.UnknownCharges != wantUnknown) || o.Snapshot().Release != inference.Confirmed {
				t.Fatalf("in flight=%d unknown=%d receipt=%+v", status.InFlight, status.UnknownCharges, o.Snapshot())
			}
		})
	}
}
