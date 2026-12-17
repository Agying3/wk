package collection

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/lifecycle"
)

func taskManager(t *testing.T, run Runner) *Manager {
	t.Helper()
	if run == nil {
		run = func(context.Context, Target, Snapshot) (json.RawMessage, error) { return json.RawMessage(`{}`), nil }
	}
	m, err := New(Options{Store: &memoryStore{}, Run: run})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

func receiveTask(t *testing.T, ch <-chan string, want string) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("missing %s", want)
	}
}

func TestTaskCancelMixedResourcesKeepsRunningSubscribers(t *testing.T) {
	started, release := make(chan Target, 2), make(chan struct{})
	var calls atomic.Int32
	m := taskManager(t, func(ctx context.Context, target Target, _ Snapshot) (json.RawMessage, error) {
		calls.Add(1)
		started <- target
		select {
		case <-release:
		case <-ctx.Done():
		}
		return json.RawMessage("1"), nil
	})
	cfg := m.Settings()
	cfg.Concurrency = 1
	if err := m.Configure(cfg); err != nil {
		t.Fatal(err)
	}
	req := Request{UIDs: []string{"same"}, Resources: []string{"balance", "models"}}
	first := submit(t, m, req)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("worker not started")
	}
	other := submit(t, m, req)
	if _, err := m.Cancel(first.ID); err != nil {
		t.Fatal(err)
	}
	close(release)
	if got := waitJob(t, m, first.ID); got.Success != 1 || got.Cancelled != 1 || got.Done != 2 {
		t.Fatalf("cancelled receipt %+v", got)
	}
	if got := waitJob(t, m, other.ID); got.Success != 2 || calls.Load() != 2 {
		t.Fatalf("shared receipt %+v, calls=%d", got, calls.Load())
	}
}

func TestTaskAndResourcesShareConcurrencyAndAccountFIFO(t *testing.T) {
	events := make(chan string, 10)
	release := make(chan struct{})
	m := taskManager(t, func(ctx context.Context, target Target, _ Snapshot) (json.RawMessage, error) {
		events <- "resource-" + target.UID
		select {
		case <-release:
		case <-ctx.Done():
		}
		return json.RawMessage(`{}`), nil
	})
	cfg := m.Settings()
	cfg.Concurrency = 2
	if err := m.Configure(cfg); err != nil {
		t.Fatal(err)
	}
	first := submit(t, m, Request{UIDs: []string{"raccoon/rc_a"}, Resources: []string{"balance"}})
	receiveTask(t, events, "resource-raccoon/rc_a")
	second, err := m.EnqueueTask(t.Context(), TaskRequest{UID: "raccoon/rc_a", Kind: "manual", Manual: true, Run: func(context.Context) error { events <- "same-account"; return nil }})
	if err != nil {
		t.Fatal(err)
	}
	other, err := m.EnqueueTask(t.Context(), TaskRequest{UID: "codearts/a", Kind: "models", Run: func(context.Context) error { events <- "other-account"; return nil }})
	if err != nil {
		t.Fatal(err)
	}
	receiveTask(t, events, "other-account")
	waitJob(t, m, other.ID)
	select {
	case got := <-events:
		t.Fatalf("same account ran concurrently: %s", got)
	default:
	}
	close(release)
	receiveTask(t, events, "same-account")
	waitJob(t, m, first.ID)
	waitJob(t, m, second.ID)
}

func TestTaskCancellationBeforeDispatchDoesNotRun(t *testing.T) {
	m := taskManager(t, nil)
	started, release := make(chan struct{}), make(chan struct{})
	_, err := m.EnqueueTask(t.Context(), TaskRequest{UID: "a", Kind: "block", Run: func(ctx context.Context) error {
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
	<-started
	ctx, cancel := context.WithCancel(t.Context())
	var calls atomic.Int32
	result := make(chan error, 1)
	go func() {
		result <- m.RunTask(ctx, TaskRequest{UID: "a", Kind: "queued", Run: func(context.Context) error { calls.Add(1); return nil }})
	}()
	deadline := time.Now().Add(time.Second)
	for {
		jobs, _ := m.List()
		if len(jobs) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not queued")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled waiter blocked")
	}
	close(release)
	if calls.Load() != 0 {
		t.Fatal("cancelled callback ran")
	}
}

func TestTaskCancellationWaitsForStartedCommitAndPreservesSuccess(t *testing.T) {
	m := taskManager(t, nil)
	started, commit := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() {
		result <- m.RunTask(ctx, TaskRequest{UID: "a", Kind: "renew", Run: func(c context.Context) error { close(started); <-c.Done(); <-commit; return nil }})
	}()
	<-started
	cancel()
	select {
	case <-result:
		t.Fatal("returned before durable commit")
	case <-time.After(20 * time.Millisecond):
	}
	close(commit)
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("commit did not finish")
	}
	jobs, _ := m.List()
	if len(jobs) != 1 || jobs[0].Success != 1 {
		t.Fatalf("receipts: %+v", jobs)
	}
}

func TestTaskFailureReturnsOriginalWithoutRetryOrRawPersistence(t *testing.T) {
	m := taskManager(t, nil)
	original := errors.New("synthetic secret upstream body")
	var calls atomic.Int32
	err := m.RunTask(t.Context(), TaskRequest{UID: "a", Kind: "renew", Run: func(context.Context) error { calls.Add(1); return original }})
	if err != original || calls.Load() != 1 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
	jobs, _ := m.List()
	job, _ := m.Job(jobs[0].ID)
	if job.Failed != 1 || job.Items[0].Status != "failed" || job.Items[0].Error == original.Error() {
		t.Fatalf("receipt %+v", job)
	}
	if _, err := m.Retry(job.ID); err == nil {
		t.Fatal("auxiliary task accepted by resource retry")
	}
	if _, err := m.Submit(Request{Targets: []Target{{UID: "a", Resource: "task:renew"}}}); err == nil {
		t.Fatal("invented resource accepted")
	}
}

func TestPausedAdmittedTaskCanRegisterResourcesAndDrain(t *testing.T) {
	defer lifecycle.Default.Resume()
	m := taskManager(t, nil)
	started, proceed := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- m.RunTask(t.Context(), TaskRequest{UID: "a", Kind: "plan", Run: func(ctx context.Context) error {
			close(started)
			<-proceed
			_, err := m.SubmitContext(ctx, Request{UIDs: []string{"a"}, Resources: []string{"models"}, Source: "scheduled"})
			return err
		}})
	}()
	<-started
	lifecycle.Default.Pause()
	if _, err := m.EnqueueTask(t.Context(), TaskRequest{UID: "b", Kind: "new", Run: func(context.Context) error { return nil }}); err == nil {
		t.Fatal("new work admitted while paused")
	}
	close(proceed)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := lifecycle.Default.Wait(ctx); err != nil {
		t.Fatal("admitted children could not drain", err)
	}
	jobs, _ := m.List()
	if len(jobs) != 2 {
		t.Fatalf("jobs=%d", len(jobs))
	}
	for _, j := range jobs {
		if j.Success != 1 {
			t.Fatalf("unfinished child %+v", j)
		}
	}
}

func TestTaskFinalReceiptStorageFailureIsReported(t *testing.T) {
	store := &memoryStore{}
	m, err := New(Options{Store: store, Run: func(context.Context, Target, Snapshot) (json.RawMessage, error) { return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	err = m.RunTask(t.Context(), TaskRequest{UID: "a", Kind: "commit", Run: func(context.Context) error { store.mu.Lock(); store.fail = true; store.mu.Unlock(); return nil }})
	if err == nil {
		t.Fatal("lost final receipt was hidden")
	}
	jobs, storageErr := m.List()
	if storageErr == "" || jobs[0].Failed != 1 {
		t.Fatalf("receipt=%+v storage=%s", jobs, storageErr)
	}
}

func TestLegacyAndAuxiliaryInterruptedRecordsNeverReplay(t *testing.T) {
	store := &memoryStore{rows: map[string][]byte{}}
	for _, resource := range []string{"models", "task:renew"} {
		id := resource
		if resource == "task:renew" {
			id = "aux"
		}
		j := &Job{ID: id, Status: "running", Total: 1}
		i := &Item{Target: Target{UID: "a", Resource: resource}, Status: "running", Attempts: 1}
		store.rows["job/"+id] = jobJSON(j)
		store.rows[itemKey(id, i.Target)] = encode(i)
	}
	var calls atomic.Int32
	m, err := New(Options{Store: store, Run: func(context.Context, Target, Snapshot) (json.RawMessage, error) { calls.Add(1); return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	for _, id := range []string{"models", "aux"} {
		j, _ := m.Job(id)
		if j.Status != "interrupted" || len(j.Items) != 1 || j.Items[0].Status != "interrupted" {
			t.Fatalf("recovery %+v", j)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("interrupted action replayed")
	}
}

func TestTaskQueueFullAndInvalidInputDoNotExecute(t *testing.T) {
	m := taskManager(t, nil)
	started := make(chan struct{})
	_, err := m.EnqueueTask(t.Context(), TaskRequest{UID: "a", Kind: "block", Run: func(ctx context.Context) error { close(started); <-ctx.Done(); return ctx.Err() }})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	var calls atomic.Int32
	m.mu.Lock()
	for len(m.queue) < 10000 {
		m.queue = append(m.queue, &work{target: Target{UID: "a"}})
	}
	m.mu.Unlock()
	if _, err := m.EnqueueTask(t.Context(), TaskRequest{UID: "b", Kind: "full", Run: func(context.Context) error { calls.Add(1); return nil }}); err == nil {
		t.Fatal("full queue accepted task")
	}
	for _, req := range []TaskRequest{{UID: "../a", Kind: "models"}, {UID: "a", Kind: "../models"}, {UID: "a", Kind: "models", Timeout: -time.Second}} {
		req.Run = func(context.Context) error { calls.Add(1); return nil }
		if _, err := m.EnqueueTask(t.Context(), req); err == nil {
			t.Fatal("invalid task accepted")
		}
	}
	if calls.Load() != 0 {
		t.Fatal("rejected task ran")
	}
}

func TestTaskInitialPersistenceFailureDoesNotRun(t *testing.T) {
	store := &memoryStore{fail: true}
	m, err := New(Options{Store: store, Run: func(context.Context, Target, Snapshot) (json.RawMessage, error) { return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	var calls atomic.Int32
	if _, err := m.EnqueueTask(t.Context(), TaskRequest{UID: "a", Kind: "renew", Run: func(context.Context) error { calls.Add(1); return nil }}); err == nil {
		t.Fatal("persistence failure ignored")
	}
	if calls.Load() != 0 {
		t.Fatal("unrecorded task ran")
	}
}

func TestResourceRequestsWithDifferentPermissionsDoNotCoalesce(t *testing.T) {
	values := make(chan bool, 2)
	m := taskManager(t, func(ctx context.Context, _ Target, _ Snapshot) (json.RawMessage, error) {
		values <- IncludesDisabled(ctx)
		return json.RawMessage(`{}`), nil
	})
	started, release := make(chan struct{}), make(chan struct{})
	_, err := m.EnqueueTask(t.Context(), TaskRequest{UID: "a", Kind: "block", Run: func(ctx context.Context) error {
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
	<-started
	first := submit(t, m, Request{UIDs: []string{"a"}, Resources: []string{"models"}})
	second := submit(t, m, Request{UIDs: []string{"a"}, Resources: []string{"models"}, IncludeDisabled: true})
	close(release)
	waitJob(t, m, first.ID)
	waitJob(t, m, second.ID)
	if first, second := <-values, <-values; first || !second {
		t.Fatalf("permissions merged or reordered: %t %t", first, second)
	}
}

func TestTaskRequestPacingChargesOnlyActualCalls(t *testing.T) {
	m := taskManager(t, nil)
	cfg := m.Settings()
	cfg.RequestsPerSecond = 1
	cfg.Concurrency = 2
	if err := m.Configure(cfg); err != nil {
		t.Fatal(err)
	}
	times := make(chan time.Time, 2)
	for _, uid := range []string{"a", "b"} {
		_, err := m.EnqueueTask(t.Context(), TaskRequest{UID: uid, Kind: "read", Run: func(ctx context.Context) error {
			if err := m.WaitRequest(ctx); err != nil {
				return err
			}
			times <- time.Now()
			return nil
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	var first, second time.Time
	select {
	case first = <-times:
	case <-time.After(time.Second):
		t.Fatal("executor charged an extra request admission")
	}
	select {
	case second = <-times:
	case <-time.After(3 * time.Second):
		t.Fatal("request limiter stalled")
	}
	if second.Sub(first) < 900*time.Millisecond {
		t.Fatalf("request interval=%s", second.Sub(first))
	}
}

func TestResourceGenerationChangesFenceQueuedAndLateResults(t *testing.T) {
	var generation atomic.Int32
	generation.Store(1)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	m, err := New(Options{Store: &memoryStore{}, Generation: func(string) string {
		if generation.Load() == 1 {
			return "old"
		}
		return "new"
	}, Run: func(ctx context.Context, _ Target, _ Snapshot) (json.RawMessage, error) {
		calls.Add(1)
		if Generation(ctx) != "old" || Attempt(ctx) != 1 {
			t.Error("missing process-local execution identity")
		}
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return json.RawMessage(`{"retired":true}`), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	j := submit(t, m, Request{UIDs: []string{"a"}, Resources: []string{"models"}})
	<-started
	generation.Store(2)
	close(release)
	job := waitJob(t, m, j.ID)
	if job.Skipped != 1 || calls.Load() != 1 {
		t.Fatalf("job=%+v calls=%d", job, calls.Load())
	}
	snap := m.Snapshot("a", "models")
	if len(snap.Data) != 0 || !snap.CanSchedule() || snap.LastSuccess != 0 {
		t.Fatalf("retired result published or stranded: %+v", snap)
	}
}

func TestResourceRetrySeesSameGenerationAndIncreasingAttempt(t *testing.T) {
	var calls atomic.Int32
	m := taskManager(t, func(ctx context.Context, _ Target, _ Snapshot) (json.RawMessage, error) {
		attempt := calls.Add(1)
		if Attempt(ctx) != int(attempt) {
			t.Errorf("attempt=%d want=%d", Attempt(ctx), attempt)
		}
		if attempt < 3 {
			return nil, &Failure{Kind: "network", Message: "synthetic", Retryable: true, After: time.Millisecond}
		}
		return json.RawMessage(`{}`), nil
	})
	j := submit(t, m, Request{UIDs: []string{"a"}, Resources: []string{"models"}, Source: "scheduled"})
	job := waitJob(t, m, j.ID)
	if job.Success != 1 || calls.Load() != 3 {
		t.Fatalf("job=%+v calls=%d", job, calls.Load())
	}
}
