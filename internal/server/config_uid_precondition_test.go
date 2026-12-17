package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSMSUIDPreconditionRejectsDraftAfterCompletedDrainBeforeAnyValidationOrSave(t *testing.T) {
	var requests, commits atomic.Int32
	validation := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Write([]byte(`{"code":"0","msg":"ok","money":"58.20","num":2}`))
	}))
	defer validation.Close()
	oldBase := haozhumaBase
	haozhumaBase = validation.URL + "/"
	t.Cleanup(func() { haozhumaBase = oldBase })
	drainEntered, releaseDrain := make(chan struct{}), make(chan struct{})
	h, path := newBodyLimitEnv(t, Config{MaxRequestBodyBytes: 4_000_000, WithConfigWrite: func(commit func() error) error {
		if commits.Add(1) == 1 {
			close(drainEntered)
			<-releaseDrain
		}
		return commit()
	}})
	const seed = `{"max_request_body_mb":4,"sms":{"haozhuma":{"sid":"52283","token":"saved-fixture","uids":["52283-DROP","52283-KEEP"]}},"request_log_retention_days":1}`
	if err := os.WriteFile(path, []byte(seed), 0600); err != nil {
		t.Fatal(err)
	}
	drainDone := make(chan error, 1)
	go func() { drainDone <- h.persistDrainedUIDs([]string{"52283-DROP"}) }()
	<-drainEntered
	postDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/admin/config", strings.NewReader(`{"sms":{"haozhuma":{"expected_uids":["52283-DROP","52283-KEEP"],"uids":["52283-DROP","52283-KEEP"],"token":"draft-fixture"}},"max_request_body":{"mb":16},"request_log_retention":{"days":5}}`)))
		postDone <- rec
	}()
	close(releaseDrain)
	if err := <-drainDone; err != nil {
		t.Fatal(err)
	}
	if h.HasPendingConfig() {
		t.Fatal("test must cover a successful drain whose pending tombstone was already cleared")
	}
	before, _ := os.ReadFile(path)
	select {
	case rec := <-postDone:
		if rec.Code != 409 || !strings.Contains(rec.Body.String(), `"code":"sms_uids_conflict"`) {
			t.Fatalf("stale draft: %d %s", rec.Code, rec.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stale UID draft did not finish")
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(before) || h.currentMaxRequestBody() != 4_000_000 || requests.Load() != 0 || commits.Load() != 1 {
		t.Fatal("UID precondition failure validated externally, changed another group or rewrote consumed UID")
	}
	// A fresh client can deliberately re-add the UID against its new baseline.
	if code := postBodyLimit(h, `{"sms":{"haozhuma":{"expected_uids":["52283-KEEP"],"uids":["52283-DROP","52283-KEEP"]}}}`); code != 200 {
		t.Fatalf("explicit re-add HTTP %d", code)
	}
	if got := h.currentSMSSettings().UIDs; !reflect.DeepEqual(got, []string{"52283-DROP", "52283-KEEP"}) {
		t.Fatal("fresh explicit UID re-add was rejected or lost")
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "expected_uids") {
		t.Fatal("request-only UID precondition leaked into persisted configuration")
	}
}

func TestSMSUIDPreconditionEmptyAndLegacyClients(t *testing.T) {
	h, path := newBodyLimitEnv(t, Config{})
	if err := os.WriteFile(path, []byte(`{"sms":{"haozhuma":{"sid":"52283","token":"fixture","uids":[]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if code := postBodyLimit(h, `{"sms":{"haozhuma":{"expected_uids":[],"uids":["52283-NEW"]}}}`); code != 200 {
		t.Fatalf("empty baseline HTTP %d", code)
	}
	before, _ := os.ReadFile(path)
	if code := postBodyLimit(h, `{"sms":{"haozhuma":{"expected_uids":[],"uids":[]}},"max_request_body":{"mb":16}}`); code != 409 {
		t.Fatal("nonempty latest pool matched empty expected array")
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("empty-baseline conflict changed disk")
	}
	// Omitting the optional precondition retains the old unconditional API.
	if code := postBodyLimit(h, `{"sms":{"haozhuma":{"uids":[]}}}`); code != 200 {
		t.Fatal("legacy client without precondition was rejected")
	}
	var saved map[string]any
	raw, _ := os.ReadFile(path)
	if json.Unmarshal(raw, &saved) != nil {
		t.Fatal("saved document invalid")
	}
	if got := h.currentSMSSettings().UIDs; len(got) != 0 {
		t.Fatal("legacy explicit empty array no longer clears the pool")
	}
}

func TestSMSUIDPreconditionUsesPendingFilteredList(t *testing.T) {
	h, path := newBodyLimitEnv(t, Config{})
	if err := os.WriteFile(path, []byte(`{"sms":{"haozhuma":{"sid":"52283","token":"fixture","uids":["52283-DROP","52283-KEEP"]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	h.configDrainedUIDs.add([]string{"52283-DROP"})
	if code := postBodyLimit(h, `{"sms":{"haozhuma":{"expected_uids":["52283-DROP","52283-KEEP"],"uids":["52283-DROP","52283-KEEP"]}}}`); code != 409 {
		t.Fatal("precondition compared against unfiltered disk instead of latest available pool")
	}
	if code := postBodyLimit(h, `{"sms":{"haozhuma":{"expected_uids":["52283-KEEP"],"uids":["52283-KEEP"]}}}`); code != 200 || h.HasPendingConfig() {
		t.Fatal("fresh filtered baseline could not commit pending removal")
	}
}
