package server

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
	"workbuddy2api/internal/haozhumah5"
)

func configWatcherFixture(t *testing.T, seed string) (authedHandler, *UIDWatcher, string) {
	t.Helper()
	h, _, path := newWebuiTestHandler(t, seed)
	w := NewUIDWatcher(WatchConfig{}, haozhumah5.New("synthetic-h5-session"), h.cfg.AutoEnroll, "")
	h.SetUIDWatcher(w) // Keep the real callback to currentSMSSettings.
	t.Cleanup(w.Stop)
	return h, w, path
}

func TestWatchPutWithRealBindingReturnsWithoutConfigLockReentry(t *testing.T) {
	h, _, _ := configWatcherFixture(t, `{"sms":{"haozhuma":{"sid":"52283","token":"fixture-token"}}}`)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("PUT", "/admin/account/sms/haozhuma/watch", strings.NewReader(`{"enabled":false,"interval_seconds":307,"projects":[{"sid":"52283","hex_sid":"a1b2c3d4e5f60718","max_price":1,"min_stock":1,"enabled":true}]}`)))
		done <- rec
	}()
	select {
	case rec := <-done:
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"available":true`) {
			t.Fatalf("watch PUT: %d %s", rec.Code, rec.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch PUT reentered configMu through the real Status configured callback")
	}
}

func TestWatcherStatusDoesNotHoldWatcherLockWhileReadingConfig(t *testing.T) {
	h, w, _ := configWatcherFixture(t, `{"sms":{"haozhuma":{"sid":"52283","token":"fixture-token"}}}`)
	configured := w.configured
	entered := make(chan struct{})
	w.configured = func() bool { close(entered); return configured() }
	h.configMu.Lock()
	statusDone := make(chan struct{})
	go func() { w.Status(); close(statusDone) }()
	<-entered // The real callback is waiting for configMu now.
	publishDone := make(chan struct{})
	go func() { w.Reconfigure(WatchConfig{IntervalSeconds: 307}); close(publishDone) }()
	var blocked bool
	select {
	case <-publishDone:
	case <-time.After(time.Second):
		blocked = true
	}
	h.configMu.Unlock()
	if blocked {
		t.Fatal("Status held watcher.mu while waiting for configMu")
	}
	select {
	case <-statusDone:
	case <-time.After(time.Second):
		t.Fatal("watcher Status did not resume after config read was released")
	}
}

func TestMonitorEnabledUsesLatestPersistedWatchAndChangesOnlyEnabled(t *testing.T) {
	const seed = `{"sms":{"haozhuma":{"sid":"52283","token":"fixture-token"}},"autoenroll":{"watch":{"enabled":true,"interval_seconds":419,"workers":3,"want_per_trigger":4,"future_watch":{"keep":true},"projects":[{"sid":"61903","hex_sid":"b1b2c3d4e5f60718","name":"new-project","min_price":0.5,"max_price":1,"min_stock":2,"enabled":true}]}}}`
	h, w, path := configWatcherFixture(t, seed)
	// Simulate an older runtime snapshot. The toggle must use the file's
	// latest project/interval and leave unknown watch fields untouched.
	w.Reconfigure(WatchConfig{IntervalSeconds: 307, Projects: []WatchProject{{Sid: "52283", HexSID: "a1b2c3d4e5f60718", MaxPrice: 2, MinStock: 1}}})
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := json.Unmarshal(before, &want); err != nil {
		t.Fatal(err)
	}
	want["autoenroll"].(map[string]any)["watch"].(map[string]any)["enabled"] = false
	if err := h.setMonitorEnabled(false); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(after, &got); err != nil {
		t.Fatal(err)
	}
	wantJSON, _ := json.Marshal(want)
	gotJSON, _ := json.Marshal(got)
	if string(gotJSON) != string(wantJSON) {
		t.Fatal("monitor toggle overwrote fields other than enabled")
	}
	status := w.Status()
	if status.Enabled || status.IntervalSeconds != 419 || status.Workers != 3 || status.WantPerTrigger != 4 || len(status.Projects) != 1 || status.Projects[0].Sid != "61903" {
		t.Fatal("monitor toggle published a stale watch snapshot")
	}
}

func TestMonitorToggleAndFullWatchPutSharePublicationLock(t *testing.T) {
	h, w, _ := configWatcherFixture(t, `{"sms":{"haozhuma":{"sid":"52283","token":"fixture-token"}}}`)
	latest := WatchConfig{IntervalSeconds: 419, Workers: 3, Projects: []WatchProject{{Sid: "61903", HexSID: "b1b2c3d4e5f60718", MaxPrice: 1, MinStock: 1}}}
	h.configMu.Lock()
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() { close(started); done <- h.setMonitorEnabled(false) }()
	<-started
	if err := h.persistWatchConfigLocked(latest); err != nil {
		h.configMu.Unlock()
		t.Fatal(err)
	}
	w.Reconfigure(latest)
	h.configMu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("monitor toggle did not finish")
	}
	status := w.Status()
	if status.IntervalSeconds != 419 || status.Workers != 3 || len(status.Projects) != 1 || status.Projects[0].Sid != "61903" {
		t.Fatal("toggle reverted a newer full watch publication")
	}
}
