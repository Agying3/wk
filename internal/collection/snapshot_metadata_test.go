package collection

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

type metadataRelayStore struct {
	memoryStore
	loads int
}

func (s *metadataRelayStore) CollectionLoad() (map[string][]byte, error) {
	s.loads++
	return s.memoryStore.CollectionLoad()
}

func TestCollectionSnapshotMetadataBatchesRelayReads(t *testing.T) {
	store := &metadataRelayStore{}
	store.rows = map[string][]byte{}
	for _, uid := range []string{"one", "two"} {
		raw, err := json.Marshal(Snapshot{Target: Target{uid, "balance"}, LastSuccess: time.Now().Unix(), State: "ok", Invalidated: uid == "two", Data: json.RawMessage(`{"secret":1}`)})
		if err != nil {
			t.Fatal(err)
		}
		store.rows["snapshot/"+uid+"/balance"] = raw
	}
	m, err := New(Options{Store: store, StartPaused: true, Run: func(context.Context, Target, Snapshot) (json.RawMessage, error) { panic("unexpected collection") }})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	before := store.loads
	got := m.SnapshotMetadata([]string{"one", "two", "missing"}, "balance")
	if store.loads != before+1 || len(got) != 3 || got["one"].Stale || !got["two"].Stale || got["missing"].State != "unknown" || !got["missing"].Stale {
		t.Fatal("relay reads or metadata changed")
	}
	for uid, s := range got {
		if s.Data != nil || s.UID != uid || s.Resource != "balance" {
			t.Fatal("metadata payload or target")
		}
	}
	if len(m.snapshots["one/balance"].Data) == 0 {
		t.Fatal("cleared source data")
	}
}
