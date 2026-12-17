//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"workbuddy2api/internal/lifecycle"
)

type pendingSettings struct {
	owner            *overlapRuntime
	pending          bool
	failure          error
	attempts, writes int
}

func (p *pendingSettings) ConfigPersistenceError() error { return p.failure }
func (p *pendingSettings) HasPendingConfig() bool        { return p.pending }
func (p *pendingSettings) FlushPendingConfig() error {
	if !p.pending {
		return nil
	}
	p.attempts++
	return p.owner.withConfigWrite(func() error {
		p.writes++
		p.pending = false
		return nil
	})
}

func TestConfigTransitionReversibleBeforeStop(t *testing.T) {
	lifecycle.Default.Resume()
	defer lifecycle.Default.Resume()
	old, cfg, next := managementFixture(t, &managementMemoryStore{})
	if err := next.register(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	settings := &pendingSettings{owner: old, pending: true}
	c := configTransition{settings, old}
	var fg lifecycle.Gate
	var checks, stops int
	control := lifecycle.ControlWithOptions("a", &fg, func() bool { checks++; return !c.uncertain() }, c.check, func() { stops++ }, lifecycle.ControlOptions{
		BeforeQuiesce: c.prepare, AfterResume: c.resume,
		Status: func() map[string]any {
			return map[string]any{"mode": "overlap", "overlap_protocol": 1, "background_owner": true,
				"checks": checks, "config_write_pending": settings.HasPendingConfig()}
		},
	})
	post := func(action string, expect int) {
		t.Helper()
		w := httptest.NewRecorder()
		control.ServeHTTP(w, httptest.NewRequest("POST", "/"+action+"?release=a", nil))
		if w.Code != expect {
			t.Fatal(action, w.Code)
		}
	}
	status := httptest.NewRecorder()
	control.ServeHTTP(status, httptest.NewRequest("GET", "/status", nil))
	var observed struct {
		Checks  int
		Ready   bool
		Pending bool `json:"config_write_pending"`
	}
	if json.Unmarshal(status.Body.Bytes(), &observed) != nil || !observed.Pending || !observed.Ready || observed.Checks != 1 || settings.attempts != 0 {
		t.Fatal("status must observe the latest check without performing a write")
	}
	post("pause", 200)
	post("quiesce", 409)
	post("stop", 500)
	post("resume", 200)
	if paused, _ := fg.Status(); paused || !settings.pending || settings.writes != 0 || stops != 0 {
		t.Fatal("early resume must restore admission and defer the write")
	}
	if err := next.member.Close(); err != nil {
		t.Fatal(err)
	}
	post("resume", 200)
	post("resume", 200)
	if settings.pending || settings.writes != 1 {
		t.Fatal("one flush required when alone")
	}
	post("pause", 200)
	post("quiesce", 200)
	old.managementUncertain.Store(true)
	post("stop", 500)
	old.managementUncertain.Store(false)
	settings.failure = errors.New("sync outcome unknown")
	post("stop", 500)
	if stops != 0 {
		t.Fatal("stopped with uncertain commit")
	}
	settings.failure = nil
	post("stop", 200)
	if stops != 1 {
		t.Fatal("failed to stop after recovery")
	}
}

func TestConfigTransitionOfflineReconciliation(t *testing.T) {
	store := &managementMemoryStore{}
	old, cfg, next := managementFixture(t, store)
	ctx := context.Background()
	original, err := os.ReadFile(old.configPath)
	if err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(t.TempDir(), "verified.json")
	if err := os.WriteFile(copyPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := old.beginManagement(ctx); err != nil {
		t.Fatal(err)
	}
	if next.reconcileOrphan(ctx, cfg, copyPath) == nil {
		t.Fatal("cleared reservation with live member")
	}
	if err := old.member.Close(); err != nil {
		t.Fatal(err)
	}
	if next.reconcileOrphan(ctx, cfg, old.configPath) == nil {
		t.Fatal("self verification")
	}
	alias := filepath.Join(filepath.Dir(copyPath), "linked.json")
	if err := os.Link(old.configPath, alias); err != nil {
		t.Fatal(err)
	}
	if next.reconcileOrphan(ctx, cfg, alias) == nil {
		t.Fatal("hard-link verification")
	}
	if err := os.WriteFile(old.configPath, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if next.reconcileOrphan(ctx, cfg, copyPath) == nil {
		t.Fatal("accepted incomplete document")
	}
	if err := os.WriteFile(old.configPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	if next.reconcileVerified(ctx, cfg, copyPath, func(*os.File) error { return errors.New("sync still unavailable") }) == nil {
		t.Fatal("cleared reservation with unconfirmed durability")
	}
	if next.register(ctx, cfg) == nil {
		t.Fatal("sync failure did not retain pending marker")
	}
	if next.reconcileVerified(ctx, cfg, copyPath, func(f *os.File) error {
		temporary := f.Name() + ".replacement"
		if err := os.WriteFile(temporary, original, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(temporary, f.Name()); err != nil {
			t.Fatal(err)
		}
		return f.Sync()
	}) == nil {
		t.Fatal("accepted a replaced inode")
	}
	if err := next.reconcileOrphan(ctx, cfg, copyPath); err != nil {
		t.Fatal(err)
	}
	if next.reconcileOrphan(ctx, cfg, copyPath) == nil {
		t.Fatal("missing reservation")
	}
	if err := next.register(ctx, cfg); err != nil {
		t.Fatal(err)
	}
}

func TestOverlapManagementConfirmRequiresMembership(t *testing.T) {
	store := &managementMemoryStore{}
	old, cfg, next := managementFixture(t, store)
	ctx := context.Background()
	marker, err := old.beginManagement(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.finishManagement(ctx, marker); err != nil {
		t.Fatal(err)
	}
	if err := next.register(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if err := old.finishManagement(ctx, marker); err != nil {
		t.Fatal("lost reply after standby joined", err)
	}
	if old.finishManagement(ctx, "pending/foreign/1") == nil {
		t.Fatal("accepted foreign marker")
	}
	if err := old.member.Close(); err != nil {
		t.Fatal(err)
	}
	if old.finishManagement(ctx, marker) == nil {
		t.Fatal("confirmed commit without membership")
	}
}
