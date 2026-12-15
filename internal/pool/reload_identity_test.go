package pool

import (
	"path/filepath"
	"testing"
	"workbuddy2api/internal/auth"
)

func TestSyncToDirPreservesUnchangedDispatchIdentity(t *testing.T) {
	p := New(filepath.Join(t.TempDir(), "state.json"))
	a := &auth.Auth{UID: "existing", AccessToken: "original"}
	p.Add(a)
	if !p.DispatchAllowed(a, "") {
		t.Fatal("initial dispatch blocked")
	}
	p.SyncToDir([]*auth.Auth{
		{UID: "existing", AccessToken: "original"},
		{UID: "new-login", AccessToken: "another"},
	})
	if p.AuthByUID(a.UID) != a || !p.DispatchAllowed(a, "") {
		t.Fatal("unrelated login invalidated dispatch")
	}
	p.SyncToDir([]*auth.Auth{{UID: "existing", AccessToken: "changed"}})
	if p.AuthByUID(a.UID) == a || p.DispatchAllowed(a, "") {
		t.Fatal("real replacement retained stale dispatch")
	}
}

func TestSyncToDirRejectsIdenticalCredentialsFromNewFileIncarnation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workbuddy-existing.json")
	a := &auth.Auth{UID: "existing", AccessToken: "same", FilePath: path}
	if err := a.SaveAtomic(); err != nil {
		t.Fatal(err)
	}
	p := New(filepath.Join(dir, "state.json"))
	p.Add(a)
	if err := auth.RemoveCredentialFile(path); err != nil {
		t.Fatal(err)
	}
	replacement := &auth.Auth{UID: "existing", AccessToken: "same", FilePath: path}
	if err := replacement.SaveAtomic(); err != nil {
		t.Fatal(err)
	}
	loaded, err := auth.LoadDir(dir, auth.RegionAll)
	if err != nil || len(loaded) != 1 {
		t.Fatalf("load: %v, count %d", err, len(loaded))
	}
	p.SyncToDir(loaded)
	if p.AuthByUID(a.UID) == a || p.DispatchAllowed(a, "") {
		t.Fatal("new incarnation retained stale dispatch")
	}
}
