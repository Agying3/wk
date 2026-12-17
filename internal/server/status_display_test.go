package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/coordination"
	"workbuddy2api/internal/pool"
)

func TestStatusDisplayRetainsHealthAndHidesAuthorityFailure(t *testing.T) {
	dsn := os.Getenv("WB2API_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("WB2API_TEST_POSTGRES_DSN is required")
	}
	store, err := coordination.OpenPostgres(context.Background(), dsn, fmt.Sprintf("display-server/%d", time.Now().UnixNano()))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	p := pool.New("")
	p.Add(&auth.Auth{UID: "synthetic", FilePath: "offline.json", AccessToken: "fixture-secret"})
	p.SetCredits("synthetic", 1000)
	p.SetMaxInFlight(1)
	if err = p.EnableShared(context.Background(), store, "alive", func(string) (bool, error) { return true, nil }, true); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{Pool: p})
	status := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.status(w, httptest.NewRequest(http.MethodGet, "/status", nil))
		return w
	}
	check := func(full int) int64 {
		t.Helper()
		w := status()
		var body struct {
			Revision  int64         `json:"pool_revision"`
			At        time.Time     `json:"pool_sampled_at"`
			Total     int           `json:"total"`
			Full      int           `json:"in_flight_full"`
			Accounts  []pool.Status `json:"accounts"`
			Providers struct {
				WB struct {
					Servable bool `json:"servable"`
				} `json:"workbuddy"`
			} `json:"providers"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.At.IsZero() || body.Total != 1 || body.Full != full || len(body.Accounts) != 1 || body.Providers.WB.Servable != (full == 0) || strings.Contains(w.Body.String(), "fixture-secret") {
			t.Fatalf("incorrect display, status %d", w.Code)
		}
		return body.Revision
	}
	before := check(0)
	if check(0) != before {
		t.Fatal("status mutated pool")
	}
	a, lease, err := p.AcquireShared("m", pool.RouteRequest{}, nil, nil, "synthetic", false)
	if err != nil || a == nil {
		t.Fatal("lease", err)
	}
	if check(1) <= before {
		t.Fatal("revision did not advance")
	}
	w := httptest.NewRecorder()
	h.healthz(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != 503 {
		t.Fatal("full pool incorrectly reported as servable")
	}
	if err = p.ReleaseLease(lease); err != nil {
		t.Fatal(err)
	}
	check(0)
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	w = status()
	if w.Code != 503 || strings.TrimSpace(w.Body.String()) != `{"error":"account_store_unavailable"}` {
		t.Fatal("display returned stale authority or internal error details")
	}
}
