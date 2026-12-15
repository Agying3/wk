package pool

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

type secondPrecisionPersister struct {
	*fakePersister
	updated int64
}

func (s *secondPrecisionPersister) MaxPoolUpdatedAt() (int64, error) { return s.updated, nil }

func TestDatabaseRecoverySameSecondKeepsCommittedDisable(t *testing.T) {
	base := time.Unix(1700000000, 0)
	for _, tc := range []struct {
		name         string
		mirror       time.Time
		wantDisabled bool
	}{
		{"older", base.Add(-time.Millisecond), true},
		{"same-second-earlier-than-db-commit", base.Add(100 * time.Millisecond), true},
		{"next-second-is-newer", base.Add(time.Second + 100*time.Millisecond), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			if err := os.WriteFile(path, []byte(`{"accounts":{}}`), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, base.Add(-time.Hour), base.Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
			db := &secondPrecisionPersister{fakePersister: newFakePersister(), updated: base.Unix()}
			db.rows["u1"] = []byte(`{"disabled":true,"credits":10,"reason":"manual disabled"}`)
			p := New("") // No periodic flusher: keep ordering deterministic.
			p.stateFp = path
			p.SetStatePersister(db)
			if !p.IsDisabled("u1") {
				t.Fatal("database disable was not loaded")
			}
			raw, err := json.Marshal(snapshot{stateFile: stateFile{Accounts: map[string]stateAccount{"u1": {Disabled: false, Credits: 99}}}, SavedAt: tc.mirror})
			if err != nil {
				t.Fatal(err)
			}
			p.SetStore(&fakeRedisState{state: map[string][]byte{"k": raw}})
			p.RestoreFromSnapshot()
			if p.IsDisabled("u1") != tc.wantDisabled {
				t.Fatal("mirror restored the wrong disable state")
			}
			p.SyncToDir([]*auth.Auth{{UID: "u1", AccessToken: "synthetic"}})
			var saved stateAccount
			if err := json.Unmarshal(db.rows["u1"], &saved); err != nil {
				t.Fatal(err)
			}
			if saved.Disabled != tc.wantDisabled {
				t.Fatal("startup wrote an incorrectly recovered disable back to the database")
			}
		})
	}
}

func TestFileRecoveryRetainsSubsecondOrdering(t *testing.T) {
	base := time.Unix(1700000000, 0)
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"accounts":{"u1":{"credits":1}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, base, base); err != nil {
		t.Fatal(err)
	}
	p := New("")
	p.stateFp = path
	p.load()
	raw, err := json.Marshal(snapshot{stateFile: stateFile{Accounts: map[string]stateAccount{"u1": {Credits: 99}}}, SavedAt: base.Add(100 * time.Millisecond)})
	if err != nil {
		t.Fatal(err)
	}
	p.SetStore(&fakeRedisState{state: map[string][]byte{"k": raw}})
	p.RestoreFromSnapshot()
	if st, ok := p.Status("u1"); !ok || st.Credits != 99 {
		t.Fatal("file-only recovery lost precise ordering")
	}
}
