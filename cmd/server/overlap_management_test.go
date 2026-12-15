//go:build linux

package main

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
	"sync"
	"testing"
	"time"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/coordination"
	"workbuddy2api/internal/lifecycle"
)

type managementMemoryStore struct {
	mu    sync.Mutex
	raw   json.RawMessage
	calls int
	fail  map[int]bool
	lost  map[int]bool
}

func (s *managementMemoryStore) Update(ctx context.Context, _ string, fn func(json.RawMessage) (json.RawMessage, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	s.calls++
	raw := s.raw
	if raw == nil {
		raw = json.RawMessage("null")
	}
	next, err := fn(append(json.RawMessage(nil), raw...))
	if err != nil {
		return err
	}
	if s.fail[s.calls] {
		return errors.New("injected precommit failure")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.raw = append(json.RawMessage(nil), next...)
	if s.lost[s.calls] {
		return errors.New("injected lost commit reply")
	}
	return nil
}

func managementFixture(t *testing.T, store deploymentStore) (*overlapRuntime, *Config, *overlapRuntime) {
	t.Helper()
	dir := t.TempDir()
	cfg := Default()
	cfg.AuthDir, cfg.StateFile = filepath.Join(dir, "auths"), filepath.Join(dir, "data", "state.json")
	for _, path := range []string{cfg.AuthDir, filepath.Dir(cfg.StateFile)} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	configPath := filepath.Join(dir, "config.json")
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(configPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	a, err := lifecycle.JoinOverlap(filepath.Join(dir, "writer.lock"), filepath.Join(dir, "members"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	b, err := lifecycle.JoinOverlap(filepath.Join(dir, "writer.lock"), filepath.Join(dir, "members"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	old := &overlapRuntime{member: a, store: store, configPath: configPath}
	old.owner.Store(true)
	if err := old.register(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	return old, cfg, &overlapRuntime{member: b, store: store, configPath: configPath}
}

func testManagementCanceledAfterFileWrite(t *testing.T, store deploymentStore) {
	old, cfg, next := managementFixture(t, store)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	handler := old.manage(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if err := next.register(context.Background(), cfg); err == nil {
			t.Error("candidate joined during reserved mutation")
		}
		cfg.GrowthConcurrency = 2
		raw, _ := json.Marshal(cfg)
		if err := os.WriteFile(old.configPath, raw, 0600); err != nil {
			t.Fatal(err)
		}
		cancel() // exact old failure window: file committed, deployment commit not yet attempted
		w.WriteHeader(http.StatusNoContent)
	}))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("POST", "/admin/config", nil).WithContext(ctx))
	if calls != 1 || w.Code != http.StatusNoContent || w.Header().Get(managementCommitHeader) != "committed" || old.managementUncertain.Load() {
		t.Fatalf("canceled management outcome: %d %s", w.Code, w.Header().Get(managementCommitHeader))
	}
	loaded, err := Load(old.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = next.register(context.Background(), loaded); err != nil {
		t.Fatal("cancellation left deployment fenced", err)
	}
}

func TestOverlapManagementCancellationAfterFileCommit(t *testing.T) {
	testManagementCanceledAfterFileWrite(t, &managementMemoryStore{})
}

func TestOverlapManagementHandoffRecoveryScope(t *testing.T) {
	old, _, _ := managementFixture(t, &managementMemoryStore{})
	var retained context.Context
	called := 0
	handler := old.manage(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		if r.Method == http.MethodPost {
			if !codeartsruntime.HasHandoffQuiescence(r.Context()) {
				t.Error("reserved management write lacks recovery proof")
			}
			retained = context.WithoutCancel(r.Context())
		} else if codeartsruntime.HasHandoffQuiescence(r.Context()) {
			t.Error("ordinary GET granted recovery authority")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/admin/providers/codearts/handoffs/synthetic/reclaim", nil)
		r.Header.Set("X-Handoff-Quiescent", "true")
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusNoContent {
			t.Fatal("management request rejected", w.Code)
		}
	}
	if retained == nil || codeartsruntime.HasHandoffQuiescence(retained) {
		t.Fatal("request proof remained valid after handler returned")
	}
	old.owner.Store(false)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/admin/config", nil))
	if called != 2 || w.Code != http.StatusServiceUnavailable {
		t.Fatal("non-owner reached recovery handler")
	}
}

func TestOverlapManagementCancellationAfterFileCommitPostgres(t *testing.T) {
	dsn := os.Getenv("WB2API_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	s, err := coordination.OpenPostgres(context.Background(), dsn, fmt.Sprintf("management-cancel-%d", time.Now().UnixNano()))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	testManagementCanceledAfterFileWrite(t, s)
}

func TestOverlapManagementCommitFailureAndReconciliation(t *testing.T) {
	for _, lostReply := range []bool{false, true} {
		t.Run(fmt.Sprint(lostReply), func(t *testing.T) {
			store := &managementMemoryStore{fail: map[int]bool{}, lost: map[int]bool{}}
			old, cfg, next := managementFixture(t, store)
			store.calls = 0
			if lostReply {
				store.lost[2] = true
			} else {
				store.fail[2], store.fail[3] = true, true
			}
			calls := 0
			handler := old.manage(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				cfg.GrowthConcurrency = 2
				raw, _ := json.Marshal(cfg)
				if err := os.WriteFile(old.configPath, raw, 0600); err != nil {
					t.Fatal(err)
				}
				fmt.Fprint(w, "saved")
			}))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest("POST", "/admin/config", nil))
			if calls != 1 {
				t.Fatal("handler replayed")
			}
			if lostReply {
				if w.Code != 200 || w.Header().Get(managementCommitHeader) != "reconciled" || old.managementUncertain.Load() {
					t.Fatal("lost reply was not reconciled")
				}
			} else {
				if w.Code != 503 || w.Header().Get(managementCommitHeader) != "unknown" || !old.managementUncertain.Load() || strings.Contains(w.Body.String(), "saved") {
					t.Fatal("unknown commit reported success")
				}
				if err := next.register(context.Background(), cfg); err == nil {
					t.Fatal("candidate joined unresolved mutation")
				}
				// A subsequent management operation safely reconciles the current
				// authoritative file, rather than replaying the previous action.
				w = httptest.NewRecorder()
				old.manage(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(400) })).ServeHTTP(w, httptest.NewRequest("POST", "/admin/config", nil))
				if w.Code != 400 || old.managementUncertain.Load() {
					t.Fatal("subsequent management failed to recover")
				}
			}
			if err := next.register(context.Background(), cfg); err != nil {
				t.Fatal("confirmed commit still fenced", err)
			}
		})
	}
}

func TestManagementResponseBoundsBufferAndReportsStreamingOutcome(t *testing.T) {
	w := httptest.NewRecorder()
	r := newManagementResponse(w)
	_, _ = r.Write([]byte("data: first\n\n"))
	r.Flush()
	if !strings.Contains(w.Body.String(), "first") {
		t.Fatal("stream was buffered")
	}
	r.finish("unknown")
	if w.Result().Trailer.Get(managementCommitHeader) != "unknown" {
		t.Fatal("stream outcome trailer missing")
	}
	w = httptest.NewRecorder()
	r = newManagementResponse(w)
	_, _ = r.Write([]byte(strings.Repeat("a", (1<<20)+1)))
	if !r.streamed || r.body.Len() != 0 {
		t.Fatal("large response buffered without bound")
	}
}

func TestOverlapManagementUnreadableConfigKeepsFence(t *testing.T) {
	store := &managementMemoryStore{}
	old, cfg, next := managementFixture(t, store)
	var expected string
	h := old.manage(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var state overlapMembers
		_ = json.Unmarshal(store.raw, &state)
		expected = state.Fingerprint
		if err := os.WriteFile(old.configPath, []byte("invalid JSON"), 0600); err != nil {
			t.Fatal(err)
		}
		w.WriteHeader(204)
	}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/admin/config", nil))
	var state overlapMembers
	_ = json.Unmarshal(store.raw, &state)
	if w.Code != 503 || !old.managementUncertain.Load() || !strings.HasPrefix(expected, "pending/") || state.Fingerprint != expected {
		t.Fatal("unreadable config cleared the deployment fence")
	}
	if err := next.register(context.Background(), cfg); err == nil {
		t.Fatal("candidate admitted despite unresolved config")
	}
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(old.configPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := old.finishManagement(context.Background(), "pending/some-other-request"); err == nil {
		t.Fatal("foreign token cleared the fence")
	}
	_ = json.Unmarshal(store.raw, &state)
	if state.Fingerprint != expected {
		t.Fatal("foreign token changed the fence")
	}
}

func TestOverlapManagementCanceledBeforeAdmissionDoesNotRun(t *testing.T) {
	old, _, _ := managementFixture(t, &managementMemoryStore{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w := httptest.NewRecorder()
	old.manage(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("canceled action ran") })).ServeHTTP(w, httptest.NewRequest("POST", "/admin/config", nil).WithContext(ctx))
	if w.Code != 408 || w.Header().Get(managementCommitHeader) != "not_started" {
		t.Fatal("canceled admission outcome missing")
	}
}
