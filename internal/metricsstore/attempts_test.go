package metricsstore

import "testing"

func TestRequestAttemptsAndQueueLatencySurviveSQLiteReopen(t *testing.T) {
	path := t.TempDir() + "/metrics.db"
	store, e := Open(path)
	if e != nil {
		t.Fatal(e)
	}
	record := RequestRecord{ID: "codearts-attempts", Model: "codearts/native", Status: 200, UpstreamAttempts: 2, QueueWaitMillis: 1234}
	if e = store.RecordCompletion(Snapshot{Requests: 1, Successes: 1}, record); e != nil {
		t.Fatal(e)
	}
	_ = store.Close()
	store, e = Open(path)
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	rows, e := store.RecentRequests(10)
	if e != nil || len(rows) != 1 {
		t.Fatalf("rows=%v err=%v", rows, e)
	}
	if rows[0].UpstreamAttempts != 2 || rows[0].QueueWaitMillis != 1234 {
		t.Fatal("attempt metadata lost across database round trip")
	}
	snapshot, e := store.Snapshot()
	if e != nil || snapshot.Requests != 1 || snapshot.Successes != 1 {
		t.Fatal("retries counted as client completions")
	}
}
