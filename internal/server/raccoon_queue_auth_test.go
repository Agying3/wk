package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/collection"
	"workbuddy2api/internal/collectionservice"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

func raccoonQueueAuthManager(t *testing.T, rt *rr.Runtime) *collection.Manager {
	t.Helper()
	manager, err := collectionservice.NewMaintenanceExecutor(rt, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	settings := manager.Settings()
	settings.RequestsPerSecond = 20
	if err := manager.Configure(settings); err != nil {
		t.Fatal(err)
	}
	return manager
}

func TestRaccoonQueuedRefreshUsesAccountJobsWithoutCollection(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	var calls atomic.Int32
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			if req.URL.Path != rc.BalancePath {
				t.Errorf("unexpected resource %s", req.URL.Path)
				return mockRaccoonResponse(500, `{}`)
			}
			return mockRaccoonResponse(200, `{"data":{"available_points":7}}`)
		})}, nil
	}
	manager := raccoonQueueAuthManager(t, rt)
	h := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: rt, RaccoonEnabled: true, AccountJobs: manager})
	if h.cfg.Collection != nil {
		t.Fatal("fixture unexpectedly installed the durable collection manager")
	}
	w := codeArtsRequest(h, http.MethodPost, "/admin/providers/raccoon/accounts/"+id+"/refresh", testAPIKey, `{"Resource":"balance"}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok":true`) || calls.Load() != 1 {
		t.Fatalf("fallback account executor refresh=%d %s calls=%d", w.Code, w.Body.String(), calls.Load())
	}
	account, err := rt.Get(t.Context(), id)
	if err != nil || account.BalanceAt == 0 || account.Balance == nil || *account.Balance != 7 {
		t.Fatalf("successful refresh was not published: account=%#v err=%v", account, err)
	}
}

func TestRaccoonQueuedRefreshRechecksRevokedSameOriginSession(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	var calls atomic.Int32
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		return &http.Client{Transport: raccoonStub(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return mockRaccoonResponse(200, `{"data":{"available_points":7}}`)
		})}, nil
	}
	manager := raccoonQueueAuthManager(t, rt)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	_, err := manager.EnqueueTask(t.Context(), collection.TaskRequest{UID: "raccoon/" + id, Kind: "auth-block", Run: func(ctx context.Context) error {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("blocking account task did not start")
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: rt, RaccoonEnabled: true, Collection: manager, AccountJobs: manager})
	const session = "synthetic-queued-refresh-session"
	h.sessionsMu.Lock()
	h.sessions[sessionDigest(session)] = time.Now().Add(time.Hour)
	h.sessionsMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r := httptest.NewRequest(http.MethodPost, "/admin/providers/raccoon/accounts/"+id+"/refresh", strings.NewReader(`{"Resource":"balance"}`)).WithContext(ctx)
	r.Header.Set("Origin", "http://example.com")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.AddCookie(&http.Cookie{Name: "wb2api_frontend", Value: session})
	w := httptest.NewRecorder()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		h.ServeHTTP(w, r)
	}()
	queued := false
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for !queued {
		jobs, storageError := manager.List()
		if storageError != "" {
			t.Fatal(storageError)
		}
		for _, job := range jobs {
			if job.Source == "manual" && job.Status == "queued" {
				queued = true
			}
		}
		if queued {
			break
		}
		select {
		case <-finished:
			t.Fatalf("refresh did not wait for account exclusion: %d %s", w.Code, w.Body.String())
		case <-ctx.Done():
			t.Fatal("refresh never registered its queued task")
		case <-ticker.C:
		}
	}
	h.sessionsMu.Lock()
	delete(h.sessions, sessionDigest(session))
	h.sessionsMu.Unlock()
	once.Do(func() { close(release) })
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("revoked queued refresh did not finish")
	}
	if w.Code != 403 || calls.Load() != 0 {
		t.Fatalf("revoked session reached upstream: status=%d body=%s calls=%d", w.Code, w.Body.String(), calls.Load())
	}
}
