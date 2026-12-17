//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func saveTestConfig(t *testing.T, path string, cfg *Config) {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestConfigWriteRejectsStandbyAndMultipleMembers(t *testing.T) {
	old, cfg, next := managementFixture(t, &managementMemoryStore{})
	writes := 0
	write := func() error { writes++; return nil }
	if err := next.withConfigWrite(write); err == nil {
		t.Fatal("standby write allowed")
	}
	if err := next.register(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if err := old.withConfigWrite(write); err == nil {
		t.Fatal("dual-member write allowed")
	}
	if writes != 0 || old.managementUncertain.Load() {
		t.Fatal("rejection mutated state")
	}
	if err := next.member.Close(); err != nil {
		t.Fatal(err)
	}
	if err := old.withConfigWrite(write); err != nil || writes != 1 {
		t.Fatal("sole owner not restored", err)
	}
}

func TestConfigWriteBackgroundUpdatesFingerprintOnce(t *testing.T) {
	for _, lost := range []bool{false, true} {
		store := &managementMemoryStore{lost: map[int]bool{}}
		old, cfg, next := managementFixture(t, store)
		initial := old.fingerprint.Load()
		if lost {
			store.lost[store.calls+2] = true
		}
		writes := 0
		err := old.withConfigWrite(func() error {
			if next.register(context.Background(), cfg) == nil {
				t.Fatal("registered inside background save")
			}
			writes++
			cfg.MaxRequestBodyMB = 19
			saveTestConfig(t, old.configPath, cfg)
			return nil
		})
		if err != nil || writes != 1 || old.managementUncertain.Load() || old.fingerprint.Load() == initial {
			t.Fatal("incorrect publication", err)
		}
		loaded, err := Load(old.configPath)
		if err != nil {
			t.Fatal(err)
		}
		if err = next.register(context.Background(), loaded); err != nil {
			t.Fatal("new config not eligible", err)
		}
	}
}

func TestConfigWriteDamagedMountRemainsFenced(t *testing.T) {
	store := &managementMemoryStore{}
	old, cfg, next := managementFixture(t, store)
	partial := errors.New("synthetic sync failure after truncate")
	writes := 0
	handler := old.manage(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := old.withConfigWrite(func() error {
			writes++
			// Valid JSON is not sufficient proof of durability or completeness.
			cfg.MaxRequestBodyMB = 18
			saveTestConfig(t, old.configPath, cfg)
			old.notePersistenceFailure(partial)
			return partial
		})
		if !errors.Is(err, partial) {
			t.Fatal(err)
		}
		w.WriteHeader(500)
	}))
	for i, want := range []string{"unknown", "not_started"} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("POST", "/admin/config", nil))
		if w.Code != 503 || w.Header().Get(managementCommitHeader) != want {
			t.Fatalf("request %d state %d %q", i, w.Code, w.Header().Get(managementCommitHeader))
		}
	}
	if writes != 1 || !old.managementUncertain.Load() || old.checkConfiguration() == nil {
		t.Fatal("unresolved durable state cleared")
	}
	if old.withConfigWrite(func() error { t.Fatal("overwrote uncertain file"); return nil }) == nil {
		t.Fatal("write accepted")
	}
	if next.register(context.Background(), cfg) == nil {
		t.Fatal("registration during disk uncertainty")
	}
	if err := old.member.Close(); err != nil {
		t.Fatal(err)
	}
	if next.register(context.Background(), cfg) == nil {
		t.Fatal("owner exit erased durable fence")
	}
}

func TestConfigWriteJoinHandlerAndDrainBeforeCommit(t *testing.T) {
	store := &managementMemoryStore{}
	old, cfg, next := managementFixture(t, store)
	gate := make(chan struct{})
	entered := make(chan struct{})
	var writeErr error
	var wg sync.WaitGroup
	var finished atomic.Bool
	handler := old.manage(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := old.withConfigWrite(func() error { return nil }); err != nil {
			t.Error(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			writeErr = old.withConfigWrite(func() error {
				close(entered)
				<-gate
				finished.Store(true)
				return nil
			})
		}()
		<-entered
		w.WriteHeader(204)
	}))
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { handler.ServeHTTP(w, httptest.NewRequest("POST", "/admin/config", nil)); close(done) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("reentrant write deadlocked")
	}
	if err := next.register(context.Background(), cfg); err == nil {
		t.Error("registration admitted before nested save drained")
	}
	select {
	case <-done:
		t.Error("replied before nested write")
	default:
	}
	close(gate)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("commit deadlocked")
	}
	wg.Wait()
	if writeErr != nil || !finished.Load() || w.Code != 204 || w.Header().Get(managementCommitHeader) != "committed" {
		t.Fatal("nested save failed", writeErr)
	}
	if err := next.register(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
}

func TestConfigWriteStartupEnvironmentAndSerial(t *testing.T) {
	var serial *overlapRuntime
	injected := errors.New("before publish")
	if !errors.Is(serial.withConfigWrite(func() error { return injected }), injected) {
		t.Fatal("serial mode lost write error")
	}
	serial.notePersistenceFailure(injected)
	state := &overlapRuntime{configPath: filepath.Join(t.TempDir(), "absent.json"), configFromEnvironment: true}
	if _, err := state.loadCurrentConfiguration(); err != nil {
		t.Fatal("wrapped missing file must allow environment-only startup", err)
	}
	if err := os.WriteFile(state.configPath, []byte("not-json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := state.loadCurrentConfiguration(); err == nil {
		t.Fatal("invalid configuration ignored")
	}
}
