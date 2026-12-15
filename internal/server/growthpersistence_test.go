package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/growthlimit"
	"workbuddy2api/internal/lifecycle"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

// Only declared fake traffic is allowed: all tasks are already claimed, so no
// action, accept, claim, credential renewal or other upstream route is valid.
func growthPersistenceHandler(t *testing.T) (*Handler, *atomic.Int64) {
	t.Helper()
	calls := &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/v2/activity/growth/tasks" {
			t.Errorf("unexpected fake upstream request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "undeclared fixture route", http.StatusNotFound)
			return
		}
		fmt.Fprintf(w, `{"code":0,"data":{"tasks":%s}}`, runnerTasksStub)
	}))
	t.Cleanup(srv.Close)
	p := pool.New("")
	p.Add(&auth.Auth{UID: "fixture", AccessToken: "fixture-token"})
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL, WebBaseCN: srv.URL}
	h := newTestHandler(t, Config{Pool: p, Upstream: up, GrowthJobMarkPath: filepath.Join(t.TempDir(), "growth.json")}).Handler
	h.growthRunner.gate = &lifecycle.Gate{}
	t.Cleanup(h.StopGrowthRunner)
	return h, calls
}

func growthPersistenceRequest(t *testing.T, h *Handler, method, path string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("invalid handler JSON: %v", err)
	}
	return rec.Code, out
}

func growthBlockedMarker(t *testing.T) string {
	t.Helper()
	blocker := filepath.Join(t.TempDir(), "ordinary-file")
	if err := os.WriteFile(blocker, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	// ENOTDIR is stable even when the tests run as root.
	return filepath.Join(blocker, "growth.json")
}

func growthPersistenceWaitEmpty(t *testing.T, h *Handler) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for len(h.growthRunner.pending()) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("runner did not finish persistence")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestGrowthPersistenceHandlerRejectsUndurableAdmission(t *testing.T) {
	h, calls := growthPersistenceHandler(t)
	good := h.cfg.GrowthJobMarkPath
	h.cfg.GrowthJobMarkPath = growthBlockedMarker(t)
	h.growthRunner.gate.Pause()
	for _, path := range []string{"/admin/tasks/auto_all", "/admin/account/fixture/tasks/auto_all"} {
		status, out := growthPersistenceRequest(t, h, http.MethodPost, path)
		if status != http.StatusServiceUnavailable || out["error_code"] != "growth_marker_unavailable" {
			t.Fatalf("undurable admission %d: %v", status, out)
		}
		job := h.growthJobs.get(out["job_id"].(string))
		if job.snapshot()["phase"] != "failed" || len(h.growthRunner.pending()) != 0 {
			t.Fatalf("failed admission left work queued: %v", job.snapshot())
		}
		_, detail := growthPersistenceRequest(t, h, http.MethodGet, "/admin/growth/jobs/"+job.ID)
		if detail["recovery_error_code"] != "growth_marker_write_failed" {
			t.Fatalf("missing persistence diagnosis: %v", detail)
		}
		if strings.Contains(detail["recovery_error"].(string), h.cfg.GrowthJobMarkPath) {
			t.Fatal("filesystem path leaked")
		}
	}
	if calls.Load() != 0 {
		t.Fatal("failed persistence caused upstream traffic")
	}
	h.cfg.GrowthJobMarkPath = good
	status, out := growthPersistenceRequest(t, h, http.MethodPost, "/admin/account/fixture/tasks/auto_all")
	if status != http.StatusAccepted {
		t.Fatalf("retry remained deduplicated after rollback: %d %v", status, out)
	}
	if status, _ := growthPersistenceRequest(t, h, http.MethodPost, "/admin/account/fixture/tasks/auto_all"); status != http.StatusConflict {
		t.Fatalf("queued account not deduplicated: %d", status)
	}
	if mark := h.readGrowthJobMark(); mark == nil || len(mark.Pending) != 1 {
		t.Fatalf("retry not persisted: %+v", mark)
	}
	h.growthRunner.gate.Resume()
	growthWaitJob(t, h, out["job_id"].(string), 3*time.Second)
	growthPersistenceWaitEmpty(t, h)
	if h.growthRecoveryError() != "" {
		t.Fatal("successful persistence did not clear diagnosis")
	}
}

func TestGrowthPersistenceUpdateFailureDoesNotLoseActiveOrAdmitNewWork(t *testing.T) {
	h, _ := growthPersistenceHandler(t)
	good := h.cfg.GrowthJobMarkPath
	h.initGrowthRunner()
	started, finished := make(chan string, 1), make(chan string, 1)
	release := make(chan struct{})
	defer close(release)
	aj := accountJobType{uid: "active", recoverable: true, run: func() { started <- "active"; <-release }, done: func(bool) { finished <- "active" }}
	if !h.growthRunner.enqueue(aj) {
		t.Fatal("initial admission failed")
	}
	runnerReceive(t, started)
	h.cfg.GrowthJobMarkPath = growthBlockedMarker(t)
	n, err := h.growthRunner.enqueueBatchChecked([]accountJobType{{uid: "new", recoverable: true, run: func() { t.Error("rejected work ran") }}}, nil)
	if n != 0 || err == nil {
		t.Fatalf("update admitted work without persistence: %d %v", n, err)
	}
	if pending := h.growthRunner.pending(); len(pending) != 1 || pending[0] != "active" {
		t.Fatalf("rollback damaged active work: %v", pending)
	}
	release <- struct{}{}
	runnerReceive(t, finished)
	_, out := growthPersistenceRequest(t, h, http.MethodGet, "/admin/growth/jobs")
	if out["recovery_error_code"] != "growth_marker_write_failed" {
		t.Fatalf("completion fault invisible: %v", out)
	}
	h.cfg.GrowthJobMarkPath = good
	if mark := h.readGrowthJobMark(); mark == nil || len(mark.Pending) != 1 || mark.Pending[0] != "active" {
		t.Fatalf("old intent was lost: %+v", mark)
	}
	if err := h.syncGrowthMark(); err != nil {
		t.Fatal(err)
	}
	if mark := h.readGrowthJobMark(); mark != nil || h.growthRecoveryError() != "" {
		t.Fatalf("repaired completion not persisted: %+v", mark)
	}
}

func TestGrowthPersistenceQueuedCancellationKeepsOtherAccount(t *testing.T) {
	h := &Handler{}
	h.cfg.GrowthJobMarkPath = filepath.Join(t.TempDir(), "growth.json")
	h.initGrowthRunner()
	h.growthRunner.budget = growthlimit.New(1)
	started, finished := make(chan string, 1), make(chan string, 2)
	release := make(chan struct{})
	defer close(release)
	h.growthRunner.enqueue(accountJobType{uid: "active", recoverable: true, run: func() { started <- "active"; <-release }, done: func(bool) { finished <- "active" }})
	runnerReceive(t, started)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if !h.growthRunner.enqueue(accountJobType{uid: "cancelled", recoverable: true, ctx: ctx, run: func() { t.Error("cancelled work ran") }, done: func(cancelled bool) {
		if !cancelled {
			t.Error("cancellation lost")
		}
		finished <- "cancelled"
	}}) {
		t.Fatal("queued admission failed")
	}
	cancel()
	if runnerReceive(t, finished) != "cancelled" {
		t.Fatal("cancellation waited for active account")
	}
	if mark := h.readGrowthJobMark(); mark == nil || len(mark.Pending) != 1 || mark.Pending[0] != "active" {
		t.Fatalf("cancellation corrupted recovery: %+v", mark)
	}
	release <- struct{}{}
	runnerReceive(t, finished)
	if mark := h.readGrowthJobMark(); mark != nil {
		t.Fatalf("drained intent remains: %+v", mark)
	}
}

func TestGrowthPersistenceFailedUnlinkLeavesNonReplayingTombstone(t *testing.T) {
	h := &Handler{}
	h.cfg.GrowthJobMarkPath = filepath.Join(t.TempDir(), "growth.json")
	h.initGrowthRunner()
	h.growthRunner.onChange = func(pending []string) error {
		if len(pending) != 0 {
			return h.writeGrowthJobMark(pending)
		}
		return h.clearGrowthJobMarkWith(func(string) error { return errors.New("fixture unlink failure") })
	}
	finished := make(chan string, 1)
	if !h.growthRunner.enqueue(accountJobType{uid: "completed", recoverable: true, run: func() {}, done: func(bool) { finished <- "completed" }}) {
		t.Fatal("admission failed")
	}
	runnerReceive(t, finished)
	if h.growthRecoveryError() == "" {
		t.Fatal("unlink error hidden")
	}
	if _, err := os.Stat(h.cfg.GrowthJobMarkPath); err != nil {
		t.Fatalf("unlink fixture did not leave tombstone: %v", err)
	}
	restarted := &Handler{}
	restarted.cfg.GrowthJobMarkPath = h.cfg.GrowthJobMarkPath
	mark, err := restarted.readGrowthJobMarkChecked()
	if err != nil || mark != nil {
		t.Fatalf("failed unlink replays completed work: %+v %v", mark, err)
	}
}

func TestGrowthPersistenceReadFaultPreservesIntentAndIsVisible(t *testing.T) {
	for _, fixture := range []string{"{broken", `{"mode":"all"}`, `{"mode":"task","pending":["fixture"]}`, `{"mode":"all","pending":[""]}`, "directory"} {
		t.Run(fixture, func(t *testing.T) {
			h, calls := growthPersistenceHandler(t)
			path := h.cfg.GrowthJobMarkPath
			if mark, err := h.readGrowthJobMarkChecked(); mark != nil || err != nil {
				t.Fatalf("missing intent is not normal: %+v %v", mark, err)
			}
			if fixture == "directory" {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
				t.Fatal(err)
			}
			h.ResumeGrowthJobsAfterRestart()
			_, out := growthPersistenceRequest(t, h, http.MethodGet, "/admin/growth/jobs")
			if out["recovery_error_code"] != "growth_marker_read_failed" {
				t.Fatalf("read fault hidden: %v", out)
			}
			status, out := growthPersistenceRequest(t, h, http.MethodPost, "/admin/tasks/auto_all")
			if status != http.StatusServiceUnavailable || out["error_code"] != "growth_marker_unavailable" {
				t.Fatalf("bad marker overwritten: %d %v", status, out)
			}
			if fixture != "directory" {
				raw, err := os.ReadFile(path)
				if err != nil || string(raw) != fixture {
					t.Fatalf("old intent changed: %q %v", raw, err)
				}
			}
			if calls.Load() != 0 || len(h.growthRunner.pending()) != 0 {
				t.Fatal("read fault started work")
			}
		})
	}
}

func TestGrowthPersistenceManualRetryTransfersFailedRestoreIntent(t *testing.T) {
	h, _ := growthPersistenceHandler(t)
	h.growthRunner.gate.Pause()
	h.initGrowthRunner()
	h.growthRunner.restoring = []string{"fixture"}
	if err := h.syncGrowthMark(); err != nil {
		t.Fatal(err)
	}
	good := h.cfg.GrowthJobMarkPath
	h.cfg.GrowthJobMarkPath = growthBlockedMarker(t)
	a := h.cfg.Pool.AuthByUID("fixture")
	failed := h.growthJobs.newJob("", "all")
	h.submitRestoredGrowthJobs(failed, []*auth.Auth{a})
	if failed.admissionFailure() == "" || len(h.growthRunner.restoring) != 1 {
		t.Fatal("failed restore lost durable intent")
	}
	h.cfg.GrowthJobMarkPath = good
	status, out := growthPersistenceRequest(t, h, http.MethodPost, "/admin/account/fixture/tasks/auto_all")
	if status != http.StatusAccepted || len(h.growthRunner.restoring) != 0 {
		t.Fatalf("manual retry did not take over recovery: %d %v", status, out)
	}
	h.growthRunner.gate.Resume()
	growthWaitJob(t, h, out["job_id"].(string), 3*time.Second)
	growthPersistenceWaitEmpty(t, h)
	if mark := h.readGrowthJobMark(); mark != nil {
		t.Fatalf("completed manual retry would restore again: %+v", mark)
	}
}

func TestGrowthPersistenceRestoredAdmissionDeduplicates(t *testing.T) {
	h, calls := growthPersistenceHandler(t)
	h.growthRunner.gate.Pause()
	if err := h.writeGrowthJobMark([]string{"fixture", "fixture"}); err != nil {
		t.Fatal(err)
	}
	mark, err := h.readGrowthJobMarkChecked()
	if err != nil || mark == nil || len(mark.Pending) != 1 {
		t.Fatalf("read did not deduplicate: %+v %v", mark, err)
	}
	h.initGrowthRunner()
	h.growthRunner.restoring = mark.Pending
	a := h.cfg.Pool.AuthByUID("fixture")
	job := h.growthJobs.newJob("", "all")
	h.submitRestoredGrowthJobs(job, []*auth.Auth{a, a})
	if job.snapshot()["total"] != 1 || len(h.growthRunner.pending()) != 1 {
		t.Fatalf("restored duplicate admitted: %v", job.snapshot())
	}
	if h.growthSubmitAccount(h.growthJobs.newJob("fixture", "account"), a) {
		t.Fatal("restored account admitted twice")
	}
	h.growthRunner.gate.Resume()
	growthWaitJob(t, h, job.ID, 3*time.Second)
	growthPersistenceWaitEmpty(t, h)
	if calls.Load() != 1 {
		t.Fatalf("restored claimed tasks made %d requests, want one list", calls.Load())
	}
	if mark := h.readGrowthJobMark(); mark != nil {
		t.Fatalf("restored completion remains: %+v", mark)
	}
}
