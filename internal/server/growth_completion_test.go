package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

type growthCompletionResponse struct {
	status int
	body   map[string]any
}

func growthCompletionPost(ctx context.Context, h *Handler, suffix, body string) <-chan growthCompletionResponse {
	result := make(chan growthCompletionResponse, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/admin/account/u1"+suffix, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		w := httptest.NewRecorder()
		h.mux.ServeHTTP(w, req)
		var decoded map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &decoded)
		result <- growthCompletionResponse{status: w.Code, body: decoded}
	}()
	return result
}

func awaitGrowthCompletion(t *testing.T, result <-chan growthCompletionResponse) growthCompletionResponse {
	t.Helper()
	select {
	case response := <-result:
		return response
	case <-time.After(3 * time.Second):
		t.Fatal("synchronous growth request did not finish")
		return growthCompletionResponse{}
	}
}

// Freeze the first route's Release after the upstream action has returned.
// This tests the completion boundary directly instead of relying on a lucky
// accept/claim scheduling race. Later route releases complete normally.
func blockGrowthCompletionRelease(t *testing.T, h *Handler) (<-chan struct{}, func()) {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	var routes atomic.Int32
	h.cfg.Upstream.GrowthRouteLease = func(context.Context, string, string) (*url.URL, []string, func(), error) {
		if routes.Add(1) != 1 {
			return nil, nil, nil, nil
		}
		return nil, nil, func() { close(entered); <-release }, nil
	}
	return entered, unblock
}

func TestGrowthSynchronousResultsWaitForRouteCompletion(t *testing.T) {
	for _, tc := range []struct {
		name            string
		suffix          string
		body            string
		upstreamFailure bool
		wantStatus      int
		wantError       bool
	}{
		{name: "accept success", suffix: "/tasks/accept", body: `{"task_codes":["skill_share"]}`, wantStatus: http.StatusOK},
		{name: "accept error", suffix: "/tasks/accept", body: `{"task_codes":["skill_share"]}`, upstreamFailure: true, wantStatus: http.StatusBadGateway, wantError: true},
		{name: "claim success", suffix: "/tasks/claim", body: `{"task_code":"skill_share"}`, wantStatus: http.StatusOK},
		{name: "claim error", suffix: "/tasks/claim", body: `{"task_code":"skill_share"}`, upstreamFailure: true, wantStatus: http.StatusBadGateway, wantError: true},
		{name: "auto success", suffix: "/tasks/auto", body: `{"task_code":"first_buddy"}`, wantStatus: http.StatusOK},
		{name: "auto error", suffix: "/tasks/auto", body: `{"task_code":"first_buddy"}`, upstreamFailure: true, wantStatus: http.StatusOK, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &growthStub{tasks: growthTasksSample}
			h, _ := newGrowthHandler(t, stub, &auth.Auth{UID: "u1", AccessToken: "fake"})
			if tc.upstreamFailure {
				failure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = w.Write([]byte(`{"code":1,"msg":"fixture failure"}`))
				}))
				t.Cleanup(failure.Close)
				h.cfg.Upstream.ChatBaseCN = failure.URL
				h.cfg.Upstream.BillingBaseCN = failure.URL
				h.cfg.Upstream.WebBaseCN = failure.URL
			}
			entered, unblock := blockGrowthCompletionRelease(t, h)
			result := growthCompletionPost(context.Background(), h, tc.suffix, tc.body)
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("growth route did not reach controlled Release")
			}
			select {
			case early := <-result:
				t.Fatalf("HTTP returned before route Release: status=%d body=%v", early.status, early.body)
			case <-time.After(30 * time.Millisecond):
			}
			unblock()
			response := awaitGrowthCompletion(t, result)
			if response.status != tc.wantStatus || (response.body["error"] != nil) != tc.wantError {
				t.Fatalf("status=%d body=%v", response.status, response.body)
			}
			// The same account is immediately reusable when HTTP returns. This
			// request must not lose to the preceding task's inFlight cleanup.
			next := awaitGrowthCompletion(t, growthCompletionPost(context.Background(), h, tc.suffix, tc.body))
			if next.status != tc.wantStatus {
				t.Fatalf("following same-account request status=%d body=%v", next.status, next.body)
			}
		})
	}
}

func TestGrowthSynchronousCompletionWaitRetainsCancellation(t *testing.T) {
	for _, tc := range []struct{ name, suffix, body string }{
		{name: "manual", suffix: "/tasks/accept", body: `{"task_codes":["skill_share"]}`},
		{name: "auto", suffix: "/tasks/auto", body: `{"task_code":"first_buddy"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newGrowthHandler(t, &growthStub{tasks: growthTasksSample}, &auth.Auth{UID: "u1", AccessToken: "fake"})
			entered, unblock := blockGrowthCompletionRelease(t, h)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := growthCompletionPost(ctx, h, tc.suffix, tc.body)
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("growth route did not reach controlled Release")
			}
			cancel()
			response := awaitGrowthCompletion(t, result)
			if response.status != http.StatusRequestTimeout {
				t.Fatalf("cancelled completion wait status=%d body=%v", response.status, response.body)
			}
			unblock()
		})
	}
}

func TestGrowthSynchronousPreparationFailureCompletes(t *testing.T) {
	for _, tc := range []struct{ name, suffix, body string }{
		{name: "manual", suffix: "/tasks/accept", body: `{"task_codes":["skill_share"]}`},
		{name: "auto", suffix: "/tasks/auto", body: `{"task_code":"first_buddy"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newGrowthHandler(t, &growthStub{tasks: growthTasksSample}, &auth.Auth{UID: "u1", AccessToken: "fake"})
			h.cfg.Upstream.GrowthRouteLease = func(context.Context, string, string) (*url.URL, []string, func(), error) {
				return nil, nil, nil, errors.New("fixture route unavailable")
			}
			response := awaitGrowthCompletion(t, growthCompletionPost(context.Background(), h, tc.suffix, tc.body))
			if response.status != http.StatusBadGateway || response.body["error"] == nil {
				t.Fatalf("preparation failure status=%d body=%v", response.status, response.body)
			}
		})
	}
}

func TestGrowthSynchronousCompletionDoesNotWaitForOtherAccount(t *testing.T) {
	first, blocker := &auth.Auth{UID: "u1", AccessToken: "fake"}, &auth.Auth{UID: "u2", AccessToken: "fake"}
	h, _ := newGrowthHandler(t, &growthStub{tasks: growthTasksSample}, first, blocker)
	h.setGrowthConcurrency(2)
	// These are only reserved test resources; all actual I/O stays on the
	// local stub. Separate resources allow the two accounts to execute together.
	h.cfg.Upstream.GrowthRoutePlan = func(_ context.Context, uid, _ string) ([]string, bool, func(context.Context) (*url.URL, func(), error), error) {
		ip := "192.0.2.1"
		if uid == "u2" {
			ip = "192.0.2.2"
		}
		return []string{ip}, false, func(context.Context) (*url.URL, func(), error) { return nil, nil, nil }, nil
	}
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	job := h.growthJobs.newJob("u2", "task")
	if !h.growthSubmitTask(context.Background(), job, blocker, func(*auth.Auth) { close(started); <-release }) {
		t.Fatal("could not submit the independent blocking account")
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("independent blocking account did not start")
	}
	response := awaitGrowthCompletion(t, growthCompletionPost(context.Background(), h, "/tasks/accept", `{"task_codes":["skill_share"]}`))
	if response.status != http.StatusOK {
		t.Fatalf("own completed task status=%d body=%v", response.status, response.body)
	}
	h.growthRunner.mu.Lock()
	otherStillActive := h.growthRunner.active["u2"] != nil
	h.growthRunner.mu.Unlock()
	if !otherStillActive {
		t.Fatal("response waited for an unrelated account to finish")
	}
}

func TestWaitGrowthTaskCompletionPrioritizesReadyCancellation(t *testing.T) {
	completed := make(chan struct{})
	close(completed)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitGrowthTaskCompletion(ctx, completed); !errors.Is(err, context.Canceled) {
		t.Fatalf("already completed and cancelled wait returned %v", err)
	}
	expired, stop := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer stop()
	if err := waitGrowthTaskCompletion(expired, completed); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("already completed and expired wait returned %v", err)
	}
	if err := waitGrowthTaskCompletion(context.Background(), completed); err != nil {
		t.Fatalf("uncancelled completion returned %v", err)
	}
}

func TestGrowthQueuedCancellationCompletionRetainsCancellation(t *testing.T) {
	a, blocker := &auth.Auth{UID: "u1", AccessToken: "fake"}, &auth.Auth{UID: "u2", AccessToken: "fake"}
	stub := &growthStub{tasks: growthTasksSample}
	h, _ := newGrowthHandler(t, stub, a, blocker)
	h.setGrowthConcurrency(1)
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	blockingJob := h.growthJobs.newJob("u2", "task")
	if !h.growthSubmitTask(context.Background(), blockingJob, blocker, func(*auth.Auth) { close(started); <-release }) {
		t.Fatal("blocking task was not admitted")
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("blocking task did not start")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	completed := make(chan struct{})
	job := h.growthJobs.newJob("u1", "task")
	var calls atomic.Int32
	if !h.growthSubmitTaskWithCompletion(ctx, job, a, func(*auth.Auth) { calls.Add(1) }, completed) {
		t.Fatal("target task was not queued")
	}
	cancel()
	// Observe runner completion first, making both channels ready without any
	// scheduler assumptions or retries when the HTTP wait helper is exercised.
	select {
	case <-completed:
	case <-time.After(3 * time.Second):
		t.Fatal("queued cancellation did not complete while the other account was active")
	}
	if err := waitGrowthTaskCompletion(ctx, completed); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled queued completion returned %v", err)
	}
	h.growthRunner.mu.Lock()
	queuedStillReserved := h.growthRunner.inFlight["u1"]
	blockerStillActive := h.growthRunner.active["u2"] != nil
	h.growthRunner.mu.Unlock()
	if calls.Load() != 0 || queuedStillReserved || !blockerStillActive {
		t.Fatalf("queued cancellation calls=%d reserved=%v blocker_active=%v", calls.Load(), queuedStillReserved, blockerStillActive)
	}
}
