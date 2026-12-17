package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"workbuddy2api/internal/haozhuma"
	"workbuddy2api/internal/settings"
)

type configFaultFile struct {
	*os.File
	fault string
}

func (f *configFaultFile) Write(raw []byte) (int, error) {
	if f.fault == "write" {
		n, _ := f.File.Write(raw[:len(raw)/2])
		return n, errors.New("injected mounted write")
	}
	return f.File.Write(raw)
}
func (f *configFaultFile) Sync() error {
	if f.fault == "sync" {
		return errors.New("injected mounted sync")
	}
	return f.File.Sync()
}
func (f *configFaultFile) Close() error {
	err := f.File.Close()
	if f.fault == "close" {
		return errors.New("injected mounted close")
	}
	return err
}

func TestConfigMountedFailureFencesAllWriters(t *testing.T) {
	for _, fault := range []string{"write", "sync", "close"} {
		t.Run(fault, func(t *testing.T) {
			var notified atomic.Bool
			h, path := newBodyLimitEnv(t, Config{Region: "cn", MaxRequestBodyBytes: 4_000_000,
				OnConfigPersistenceUncertain: func(error) { notified.Store(true) },
				WithConfigWrite: func(commit func() error) error {
					err := commit()
					if err != nil && !notified.Load() {
						t.Error("uncertainty notification happened after reservation returned")
					}
					return err
				},
			})
			ops := settings.DefaultFileOps()
			ops.Rename = func(string, string) error { return errors.New("synthetic mounted file") }
			ops.OpenFile = func(path string, flags int, mode os.FileMode) (settings.File, error) {
				f, err := os.OpenFile(path, flags, mode)
				if err != nil {
					return nil, err
				}
				return &configFaultFile{f, fault}, nil
			}
			h.configMu.SetFileOps(ops)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", "/admin/config", strings.NewReader(`{"max_request_body":{"mb":16}}`)))
			if rec.Code != 500 || !strings.Contains(rec.Body.String(), `"persistence_state":"uncertain"`) || h.currentMaxRequestBody() != 4_000_000 || h.ConfigPersistenceError() == nil {
				t.Fatalf("uncertain write was published: status=%d body=%s", rec.Code, rec.Body.String())
			}
			before, _ := os.ReadFile(path)
			for _, err := range []error{h.persistWatchConfig(WatchConfig{IntervalSeconds: 307}), h.promoteMixedRegion(), h.persistDrainedUIDs([]string{"52283-DROP"}), h.FlushPendingConfig()} {
				if err == nil {
					t.Fatal("later writer bypassed persistence fence")
				}
			}
			after, _ := os.ReadFile(path)
			if string(after) != string(before) || h.cfg.Region != "cn" || !h.HasPendingConfig() {
				t.Fatal("fenced writer changed disk/runtime or lost pending removals")
			}
			h.configMu.SetFileOps(settings.DefaultFileOps())
			if code := postBodyLimit(h, `{"max_request_body":{"mb":8}}`); code != 500 {
				t.Fatal("filesystem recovery alone cleared uncertainty")
			}
		})
	}
}

func TestConfigPendingUIDRemovalsFilterReadsAndStalePatch(t *testing.T) {
	var deny atomic.Bool
	deny.Store(true)
	h, path := newBodyLimitEnv(t, Config{WithConfigWrite: func(commit func() error) error {
		if deny.Load() {
			return errors.New("owner temporarily unavailable")
		}
		return commit()
	}})
	const seed = `{"sms":{"haozhuma":{"token":"fixture-private-token","sid":"52283","uids":["52283-DROP","52283-KEEP"]}},"unknown":9007199254740993}`
	if err := os.WriteFile(path, []byte(seed), 0600); err != nil {
		t.Fatal(err)
	}
	if err := h.persistDrainedUIDs([]string{"52283-DROP"}); err == nil || !h.HasPendingConfig() {
		t.Fatal("rejected drain was silently lost")
	}
	if h.ConfigPersistenceError() != nil {
		t.Fatal("reservation denial was incorrectly classified as filesystem uncertainty")
	}
	out := doAdminConfig(t, h, http.MethodGet, nil)
	uids := out["sms"].(map[string]any)["haozhuma"].(map[string]any)["uids"].([]any)
	if !reflect.DeepEqual(uids, []any{"52283-KEEP"}) {
		t.Fatal("GET presented consumed UID as reusable")
	}
	encoded, _ := json.Marshal(out)
	if strings.Contains(string(encoded), "fixture-private-token") {
		t.Fatal("configuration view leaked a credential")
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != seed {
		t.Fatal("rejected write still changed disk")
	}
	deny.Store(false)
	// The next panel request was drafted before the removal. The pending
	// tombstone must win over its stale explicit UID array at commit time.
	doAdminConfig(t, h, http.MethodPost, map[string]any{"sms": map[string]any{"haozhuma": map[string]any{"uids": []string{"52283-DROP", "52283-KEEP"}}}, "max_request_body": map[string]int{"mb": 16}})
	raw, _ = os.ReadFile(path)
	if strings.Contains(string(raw), "52283-DROP") || !strings.Contains(string(raw), "9007199254740993") || !strings.Contains(string(raw), "fixture-private-token") || h.HasPendingConfig() {
		t.Fatal("pending removal, exact unknown number or credential was lost")
	}
	deny.Store(true)
	if err := h.FlushPendingConfig(); err != nil {
		t.Fatal("no-op flush unnecessarily reserved authority")
	}
}

func TestHasPendingConfigDoesNotWaitForWriteLock(t *testing.T) {
	h := newTestHandler(t, Config{})
	h.configDrainedUIDs.add([]string{"52283-DROP"})
	h.configMu.Lock()
	defer h.configMu.Unlock()
	done := make(chan bool, 1)
	go func() { done <- h.HasPendingConfig() }()
	select {
	case pending := <-done:
		if !pending {
			t.Fatal("pending state missing")
		}
	case <-time.After(time.Second):
		t.Fatal("status read waited for configuration transaction")
	}
}

func TestConfigFourWritersPreserveEachOthersFields(t *testing.T) {
	var guards atomic.Int32
	h, path := newBodyLimitEnv(t, Config{Region: "cn", WithConfigWrite: func(commit func() error) error { guards.Add(1); return commit() }})
	if err := os.WriteFile(path, []byte(`{"region":"cn","sms":{"haozhuma":{"token":"synthetic-token","sid":"52283","uids":["52283-DROP","52283-KEEP"]}},"schedule":{"checkin_hours":[9]},"unknown":9007199254740993}`), 0600); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	done := make(chan error, 4)
	go func() { <-start; done <- h.promoteMixedRegion() }()
	go func() { <-start; done <- h.persistWatchConfig(WatchConfig{IntervalSeconds: 307}) }()
	go func() { <-start; done <- h.persistDrainedUIDs([]string{"52283-DROP"}) }()
	go func() {
		<-start
		if code := postBodyLimit(h, `{"max_request_body":{"mb":16}}`); code != 200 {
			done <- fmt.Errorf("panel HTTP %d", code)
		} else {
			done <- nil
		}
	}()
	close(start)
	for range 4 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := os.ReadFile(path)
	var saved struct {
		Region string
		MB     int                         `json:"max_request_body_mb"`
		Auto   struct{ Watch WatchConfig } `json:"autoenroll"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Region != "all" || saved.MB != 16 || saved.Auto.Watch.IntervalSeconds != 307 || guards.Load() != 4 || strings.Contains(string(raw), "52283-DROP") || !strings.Contains(string(raw), "52283-KEEP") || !strings.Contains(string(raw), "9007199254740993") {
		t.Fatal("concurrent configuration writer lost or reverted another field")
	}
}

func TestSchedulePatchUsesMergedSectionAndUnrelatedPatchDoesNotReconfigure(t *testing.T) {
	var calls int
	var got settings.Schedule
	h, path := newBodyLimitEnv(t, Config{ReconfigureSchedule: func(ch, tr, ac, ke, bl []int, cd, td, ad, kd, bd bool) {
		calls++
		got = settings.Schedule{CheckinHours: ch, TravelHours: tr, ActivityHours: ac, KeepaliveHours: ke, BlackcatHours: bl, CheckinEnabled: !cd, TravelEnabled: !td, ActivityEnabled: !ad, KeepaliveEnabled: !kd, BlackcatEnabled: !bd}
	}})
	const seed = `{"schedule":{"checkin_hours":[9],"keepalive_hours":[22],"travel_hours":[99],"activity_hours":[13],"blackcat_hours":[1],"checkin_enabled":false,"travel_enabled":false,"blackcat_enabled":false}}`
	if err := os.WriteFile(path, []byte(seed), 0600); err != nil {
		t.Fatal(err)
	}
	doAdminConfig(t, h, "POST", map[string]any{"max_request_body": map[string]int{"mb": 16}})
	if calls != 0 {
		t.Fatal("unrelated patch reconfigured schedule")
	}
	doAdminConfig(t, h, "POST", map[string]any{"checkin_hours": []int{11, 8, 11}})
	if calls != 1 || !reflect.DeepEqual(got.CheckinHours, []int{8, 11}) || !reflect.DeepEqual(got.TravelHours, []int{99}) || !reflect.DeepEqual(got.ActivityHours, []int{13}) || got.CheckinEnabled || got.TravelEnabled || got.BlackcatEnabled {
		t.Fatal("schedule hot update lost merged hours, deduplication or explicit false")
	}
	before, _ := os.ReadFile(path)
	if code := postBodyLimit(h, `{"travel_enabled":true}`); code != 400 {
		t.Fatal("reenabling invalid legacy hours was accepted")
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) || calls != 1 {
		t.Fatal("invalid schedule published or persisted")
	}
}

func TestCombinedSMSModeFetchPatchIsAtomicAndBusyProtected(t *testing.T) {
	c := haozhuma.New("synthetic-token")
	a := &AutoEnroller{hzm: c, sid: "52283"}
	h, path := newBodyLimitEnv(t, Config{AutoEnroll: a})
	if err := os.WriteFile(path, []byte(`{"sms":{"haozhuma":{"token":"synthetic-token","sid":"52283","uids":["52283-OLD"]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if code := postBodyLimit(h, `{"sms":{"haozhuma":{"mode":"haozhuma","sid":"52284","uids":["52284-NEW"]}}}`); code != 200 {
		t.Fatalf("combined patch HTTP %d", code)
	}
	if a.sid != "52284" || c.Mode() != "haozhuma" || !reflect.DeepEqual(c.UIDs(), []string{"52284-NEW"}) {
		t.Fatal("combined patch did not publish all SMS fields")
	}
	before, _ := os.ReadFile(path)
	a.fetchLease = true
	if code := postBodyLimit(h, `{"sms":{"haozhuma":{"mode":"auto","sid":"52285"}}}`); code != 409 {
		t.Fatal("combined patch bypassed monitor fetch lease")
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) || a.sid != "52284" || c.Mode() != "haozhuma" {
		t.Fatal("busy patch partially published")
	}
}

func TestConfigViewSeparatesSavedAndEffectiveBodyLimit(t *testing.T) {
	t.Setenv("WB2A_MAX_REQUEST_BODY_MB", "12")
	h, path := newBodyLimitEnv(t, Config{MaxRequestBodyBytes: 12_000_000})
	if err := os.WriteFile(path, []byte(`{"max_request_body_mib":7}`), 0600); err != nil {
		t.Fatal(err)
	}
	out := doAdminConfig(t, h, "GET", nil)
	saved := out["saved"].(map[string]any)["max_request_body"].(map[string]any)["mb"]
	effective := out["effective"].(map[string]any)["max_request_body"].(map[string]any)["mb"]
	meta := out["metadata"].(map[string]any)["max_request_body"].(map[string]any)
	if saved != float64(7) || effective != float64(12) || meta["environment_override_present"] != true {
		t.Fatal("saved config was confused with startup override")
	}
	doAdminConfig(t, h, "POST", map[string]any{"max_request_body": map[string]int{"mb": 16}})
	out = doAdminConfig(t, h, "GET", nil)
	if out["effective"].(map[string]any)["max_request_body"].(map[string]any)["mb"] != float64(16) {
		t.Fatal("environment incorrectly reapplied during hot save")
	}
}
