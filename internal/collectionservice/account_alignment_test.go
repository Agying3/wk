package collectionservice

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/collection"
	rr "workbuddy2api/internal/raccoonruntime"
)

func TestManualCollectionSkipsDeletionPending(t *testing.T) {
	var calls atomic.Int32
	s, a := fixture(t, func(http.ResponseWriter, *http.Request) { calls.Add(1) })
	s.Pool.Disable(a.UID, "manual disabled")
	if !s.Pool.CollectionEligible(a.UID, true) {
		t.Fatal("ordinary disabled account cannot be inspected")
	}
	if original, busy, err := s.Pool.BeginDelete(a.UID); original == nil || busy || err != nil {
		t.Fatal(err)
	}
	j, err := s.Manager.Submit(collection.Request{UIDs: []string{a.UID}, Resources: []string{"models", "balance", "tasks", "usage", "credential"}, IncludeDisabled: true, Source: "manual"})
	if err != nil || j.Skipped != 5 || calls.Load() != 0 {
		t.Fatalf("skipped=%d calls=%d err=%v", j.Skipped, calls.Load(), err)
	}
	if err := s.readAccount(t.Context(), a, a.Snapshot(), func() error { t.Fatal("read after delete"); return nil }); err == nil {
		t.Fatal("late read succeeded")
	}
}

func TestRaccoonAutomaticModesAndResourcePeriods(t *testing.T) {
	s, _ := fixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream request") })
	now := time.Now()
	rt := &rr.Runtime{AutoInterval: time.Minute}
	a := &rr.Account{ID: "rc_test", Enabled: true, Expires: now.Add(time.Hour).Unix(), ResourceAttempts: map[string]int64{"balance": now.Add(-2 * time.Minute).Unix(), "models": now.Add(-2 * time.Minute).Unix()}}
	cfg := s.Manager.Settings()
	tick := func(want int) {
		t.Helper()
		if err := s.Manager.Configure(cfg); err != nil {
			t.Fatal(err)
		}
		if err := ScheduleRaccoon(t.Context(), rt, s.Manager, a, now); err != nil {
			t.Fatal(err)
		}
		jobs, _ := s.Manager.List()
		if len(jobs) != want {
			t.Fatalf("mode %s automatic=%t jobs=%d", cfg.RaccoonMode, cfg.Automatic, len(jobs))
		}
		if want > 0 && jobs[0].Total != 1 {
			t.Fatal("expected only the due balance resource")
		}
	}
	tick(0)
	cfg.Automatic = true
	cfg.RaccoonMode = "off"
	tick(0)
	cfg.RaccoonMode = "config"
	rt.AutoInterval = 0
	tick(0)
	cfg.RaccoonMode = "shared"
	cfg.Intervals["balance"] = 60
	tick(1)
	cfg.RaccoonMode = "invalid"
	if err := s.Manager.Configure(cfg); err == nil {
		t.Fatal("invalid mode accepted")
	}
}
