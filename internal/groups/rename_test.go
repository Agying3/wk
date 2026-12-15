package groups

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

func renameFixture(t *testing.T) (*Store, Key, Key) {
	t.Helper()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateWithRegion("vip", RegionCN); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAccountGroups("u1", []string{"vip"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAccountGroups("u2", []string{DefaultGroup}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetProxyBindings("vip", []string{"pg-vip"}); err != nil {
		t.Fatal(err)
	}
	vip, err := s.CreateKey("synthetic-vip", "vip")
	if err != nil {
		t.Fatal(err)
	}
	def, err := s.CreateKey("synthetic-default", DefaultGroup)
	if err != nil {
		t.Fatal(err)
	}
	return s, vip, def
}

// Read only the old five-file format, bypassing journal recovery exactly as an
// old binary does. Do not print keys or raw credential-bearing files on failure.
func assertLegacyRenamePermissions(t *testing.T, s *Store, vip, def Key) {
	t.Helper()
	fresh := s.fresh()
	if err := fresh.loadAll(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key Key
		uid string
	}{{vip, "u1"}, {def, "u2"}} {
		group := ""
		for _, k := range fresh.keys {
			if k.ID == tc.key.ID {
				group = k.Group
			}
		}
		if group == "" || !fresh.hasGroupLocked(group) {
			t.Fatal("key references absent group")
		}
		allow := map[string]bool{}
		for uid, names := range fresh.accountOf {
			for _, name := range names {
				if name == group {
					allow[uid] = true
				}
			}
		}
		if !reflect.DeepEqual(allow, map[string]bool{tc.uid: true}) {
			t.Fatalf("key account set changed: %v", allow)
		}
		if tc.uid == "u1" && (fresh.regions[group] != RegionCN || !reflect.DeepEqual(fresh.pgBindings[group], []string{"pg-vip"})) {
			t.Fatal("rename changed effective region or proxy restriction")
		}
	}
}

func readRenameFiles(t *testing.T, s *Store) [][]byte {
	t.Helper()
	out := make([][]byte, 5)
	for i, path := range s.renamePaths() {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = raw
	}
	return out
}
func assertRenameFiles(t *testing.T, s *Store, want [][]byte) {
	t.Helper()
	for i, raw := range readRenameFiles(t, s) {
		if !bytes.Equal(raw, want[i]) {
			t.Fatalf("file %d changed unexpectedly", i)
		}
	}
}

func TestRenameEveryWriteFailureRollsBack(t *testing.T) {
	for step := 0; step < 9; step++ {
		t.Run(fmt.Sprint(step), func(t *testing.T) {
			s, vip, def := renameFixture(t)
			before := readRenameFiles(t, s)
			s.renameWrite = func(i int, path string, raw []byte) error {
				if i == step {
					return errors.New("synthetic write failure")
				}
				if err := writeFileAtomic(path, raw); err != nil {
					return err
				}
				assertLegacyRenamePermissions(t, s, vip, def)
				return nil
			}
			if err := s.Rename("vip", "premium"); err == nil {
				t.Fatal("write failure hidden")
			}
			assertRenameFiles(t, s, before)
			if s.hasGroupLocked("premium") {
				t.Fatal("failed rename published memory")
			}
			reloaded, err := NewReadOnly(filepath.Dir(s.fp))
			if err != nil {
				t.Fatal(err)
			}
			assertLegacyRenamePermissions(t, reloaded, vip, def)
			if key, err := reloaded.LookupKey(vip.Key); err != nil || key.Group != "vip" {
				t.Fatal("failed rename changed key scope")
			}
		})
	}
}

func crashRenameAfter(t *testing.T, s *Store, step int, vip, def Key) {
	t.Helper()
	crashed := false
	s.renameWrite = func(i int, path string, raw []byte) error {
		if err := writeFileAtomic(path, raw); err != nil {
			return err
		}
		assertLegacyRenamePermissions(t, s, vip, def)
		if i == step {
			panic("synthetic process crash")
		}
		return nil
	}
	func() {
		defer func() {
			if recover() != nil {
				crashed = true
			}
		}()
		if err := s.Rename("vip", "premium"); err != nil {
			t.Fatal(err)
		}
	}()
	if !crashed {
		t.Fatal("crash point not reached")
	}
	s.renameWrite = nil
}

func TestRenameCrashPrefixesRecoverSerialAndShared(t *testing.T) {
	for _, shared := range []bool{false, true} {
		for step := 0; step < 9; step++ {
			t.Run(fmt.Sprintf("shared=%t/step=%d", shared, step), func(t *testing.T) {
				s, vip, def := renameFixture(t)
				dir := filepath.Dir(s.fp)
				before := readRenameFiles(t, s)
				authority := &groupAuthorityFixture{}
				if shared {
					s.SetSharedAuthority(authority, true)
				}
				crashRenameAfter(t, s, step, vip, def)
				partial := readRenameFiles(t, s)
				if _, err := NewReadOnly(dir); !errors.Is(err, ErrRenamePending) {
					t.Fatalf("candidate pending error = %v", err)
				}
				if _, err := NewShared(dir, authority, false); !errors.Is(err, ErrRenamePending) {
					t.Fatalf("shared candidate pending error = %v", err)
				}
				assertRenameFiles(t, s, partial)
				var owner *Store
				var err error
				if shared {
					owner, err = NewShared(dir, authority, true)
				} else {
					owner, err = New(dir)
				}
				if err != nil {
					t.Fatal(err)
				}
				assertRenameFiles(t, owner, before)
				assertLegacyRenamePermissions(t, owner, vip, def)
				if key, err := owner.LookupKey(vip.Key); err != nil || key.Group != "vip" {
					t.Fatal("recovery changed key scope")
				}
				if _, err := os.Stat(owner.renameJournalPath()); !os.IsNotExist(err) {
					t.Fatal("completed recovery kept journal")
				}
			})
		}
	}
}

func TestRenameRecoveryPreservesLaterOldWriterChanges(t *testing.T) {
	s, vip, def := renameFixture(t)
	crashRenameAfter(t, s, 4, vip, def)
	fresh := s.fresh()
	if err := fresh.loadAll(); err != nil {
		t.Fatal(err)
	}
	// A legitimate old writer adds a different group using the unchanged format.
	fresh.groups = append(fresh.groups, "added-by-old-writer")
	if err := fresh.persistFilesLocked(); err != nil {
		t.Fatal(err)
	}
	afterOldWriter := readRenameFiles(t, s)
	for _, writable := range []bool{false, true} {
		if _, err := NewShared(filepath.Dir(s.fp), &groupAuthorityFixture{}, writable); !errors.Is(err, ErrRenameConflict) {
			t.Fatalf("external conflict must block owner/candidate, got %v", err)
		}
		assertRenameFiles(t, s, afterOldWriter)
	}
	if _, err := New(filepath.Dir(s.fp)); !errors.Is(err, ErrRenameConflict) {
		t.Fatalf("serial conflict = %v", err)
	}
	assertRenameFiles(t, s, afterOldWriter)
}

func TestRenameSuccessKeepsLegacyWriterReaderCompatibility(t *testing.T) {
	s, vip, def := renameFixture(t)
	authority := &groupAuthorityFixture{}
	s.SetSharedAuthority(authority, true)
	if err := s.Rename("vip", "premium"); err != nil {
		t.Fatal(err)
	}
	assertLegacyRenamePermissions(t, s, vip, def)
	legacy := s.fresh()
	if err := legacy.loadAll(); err != nil {
		t.Fatal(err)
	}
	if !legacy.hasGroupLocked("premium") || legacy.hasGroupLocked("vip") {
		t.Fatal("legacy reader missed committed rename")
	}
	legacy.groups = append(legacy.groups, "legacy-new")
	if err := legacy.persistFilesLocked(); err != nil {
		t.Fatal(err)
	}
	candidate, err := NewShared(filepath.Dir(s.fp), authority, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := candidate.CheckShared(); err != nil {
		t.Fatal(err)
	}
	if !candidate.hasGroupLocked("legacy-new") {
		t.Fatal("new reader ignored old writer")
	}
}

func TestRenameSharedOwnerAcceptsLegacyLayoutWithoutSidecars(t *testing.T) {
	s, vip, _ := renameFixture(t)
	if err := os.Remove(s.regionFp); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.pgFp); err != nil {
		t.Fatal(err)
	}
	owner, err := NewShared(filepath.Dir(s.fp), &groupAuthorityFixture{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.Rename("vip", "premium"); err != nil {
		t.Fatal(err)
	}
	if key, err := owner.LookupKey(vip.Key); err != nil || key.Group != "premium" {
		t.Fatal("legacy scope not renamed")
	}
	if !reflect.DeepEqual(owner.AccountsInGroup("premium"), map[string]bool{"u1": true}) {
		t.Fatal("legacy membership changed")
	}
	if owner.RegionOf("premium") != RegionAll {
		t.Fatal("legacy all-region default changed")
	}
}

func TestUnknownKeyGroupDeniedWithoutChangingLegacyUnboundKey(t *testing.T) {
	s, _, def := renameFixture(t)
	keys := append(s.keys,
		Key{ID: "orphan", Key: "synthetic-orphan-key", Group: "missing"},
		Key{ID: "unbound", Key: "synthetic-legacy-unbound", Group: ""})
	raw, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(s.keysFp, raw); err != nil {
		t.Fatal(err)
	}
	reloaded, err := New(filepath.Dir(s.fp))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reloaded.LookupKey("synthetic-orphan-key"); !errors.Is(err, ErrNotFound) {
		t.Fatal("orphan key accepted")
	}
	if key, err := reloaded.LookupKey("synthetic-legacy-unbound"); err != nil || key.Group != "" {
		t.Fatal("explicit legacy unbound key changed")
	}
	if key, err := reloaded.LookupKey(def.Key); err != nil || key.Group != DefaultGroup {
		t.Fatal("valid default key changed")
	}
	for _, key := range reloaded.keys {
		if key.ID == "orphan" && key.Group != "missing" {
			t.Fatal("orphan reference silently rewritten")
		}
	}
}

func TestRenameAndCreateDoNotReviveOrphanKey(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared=%t", shared), func(t *testing.T) {
			s, vip, _ := renameFixture(t)
			orphan := Key{ID: "orphan-target", Key: "synthetic-orphan-target-key", Group: "premium"}
			raw, err := json.Marshal(append(s.keys, orphan))
			if err != nil {
				t.Fatal(err)
			}
			if err := writeFileAtomic(s.keysFp, raw); err != nil {
				t.Fatal(err)
			}
			s, err = New(filepath.Dir(s.fp))
			if err != nil {
				t.Fatal(err)
			}
			if shared {
				s.SetSharedAuthority(&groupAuthorityFixture{}, true)
			}
			before := readRenameFiles(t, s)
			if _, err := s.LookupKey(orphan.Key); !errors.Is(err, ErrNotFound) {
				t.Fatal("orphan key initially authorized")
			}
			if err := s.Rename("vip", "premium"); err == nil {
				t.Fatal("rename revived orphan target")
			}
			assertRenameFiles(t, s, before)
			if err := s.CreateWithRegion("premium", RegionCN); err == nil {
				t.Fatal("create revived orphan target")
			}
			assertRenameFiles(t, s, before)
			if _, err := s.LookupKey(orphan.Key); !errors.Is(err, ErrNotFound) {
				t.Fatal("rejected operation authorized orphan")
			}
			if key, err := s.LookupKey(vip.Key); err != nil || key.Group != "vip" {
				t.Fatal("rejected rename changed valid key")
			}
			// An explicit administrative rebind repairs the reference. It is then
			// safe to use the formerly reserved name in an ordinary rename.
			if err := s.UpdateKey(orphan.ID, "explicit-rebind", "vip"); err != nil {
				t.Fatal(err)
			}
			if err := s.Rename("vip", "premium"); err != nil {
				t.Fatal(err)
			}
			if key, err := s.LookupKey(orphan.Key); err != nil || key.Group != "premium" {
				t.Fatal("explicitly repaired key did not follow rename")
			}
			if !reflect.DeepEqual(s.AccountsInGroup("premium"), map[string]bool{"u1": true}) {
				t.Fatal("repaired key has unexpected accounts")
			}
			if err := s.CreateWithRegion("unreserved", RegionCN); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type lateOrphanAuthority struct {
	groupAuthorityFixture
	calls  int
	at     int
	inject func() error
}

func (a *lateOrphanAuthority) Update(ctx context.Context, key string, fn func(json.RawMessage) (json.RawMessage, error)) error {
	return a.groupAuthorityFixture.Update(ctx, key, func(raw json.RawMessage) (json.RawMessage, error) {
		a.calls++
		// Rename's preparation and ValidateName each reload once. Inject only
		// after those checks, when the final authority transaction has begun.
		at := a.at
		if at == 0 {
			at = 3
		}
		if a.calls == at {
			if err := a.inject(); err != nil {
				return nil, err
			}
		}
		return fn(raw)
	})
}

func TestRenameRechecksOrphanInsideAuthorityTransaction(t *testing.T) {
	s, _, _ := renameFixture(t)
	orphan := Key{ID: "late-orphan", Key: "synthetic-late-orphan-key", Group: "premium"}
	raw, err := json.Marshal(append(s.keys, orphan))
	if err != nil {
		t.Fatal(err)
	}
	expected := readRenameFiles(t, s)
	expected[2] = raw
	authority := &lateOrphanAuthority{inject: func() error { return writeFileAtomic(s.keysFp, raw) }}
	s.SetSharedAuthority(authority, true)
	if err := s.Rename("vip", "premium"); err == nil {
		t.Fatal("late orphan target was authorized")
	}
	if authority.calls != 3 {
		t.Fatal("final authority check not exercised")
	}
	assertRenameFiles(t, s, expected)
	if _, err := os.Stat(s.renameJournalPath()); !os.IsNotExist(err) {
		t.Fatal("rejected target started a rename journal")
	}
}

func TestCreateRechecksOrphanInsideAuthorityTransaction(t *testing.T) {
	s, _, _ := renameFixture(t)
	orphan := Key{ID: "late-create-orphan", Key: "synthetic-late-create-key", Group: "premium"}
	raw, err := json.Marshal(append(s.keys, orphan))
	if err != nil {
		t.Fatal(err)
	}
	expected := readRenameFiles(t, s)
	expected[2] = raw
	authority := &lateOrphanAuthority{inject: func() error { return writeFileAtomic(s.keysFp, raw) }}
	s.SetSharedAuthority(authority, true)
	if err := s.CreateWithRegion("premium", RegionCN); err == nil {
		t.Fatal("late orphan target was created")
	}
	if authority.calls != 3 {
		t.Fatal("final create authority transaction not exercised")
	}
	assertRenameFiles(t, s, expected)
	if _, err := s.LookupKey(orphan.Key); !errors.Is(err, ErrNotFound) {
		t.Fatal("late orphan key authorized")
	}
}

func TestConcurrentSharedCreateKeepsOtherWriterState(t *testing.T) {
	s, vip, def := renameFixture(t)
	authority := &groupAuthorityFixture{}
	a, err := NewShared(filepath.Dir(s.fp), authority, true)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewShared(filepath.Dir(s.fp), authority, true)
	if err != nil {
		t.Fatal(err)
	}
	stores := []*Store{a, b}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := stores[i%2].CreateWithRegion(fmt.Sprintf("concurrent-%d", i), RegionCN); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	seen := map[string]int{}
	for _, name := range a.List() {
		seen[name]++
	}
	for i := 0; i < 8; i++ {
		if seen[fmt.Sprintf("concurrent-%d", i)] != 1 {
			t.Fatal("concurrent create lost or duplicated a group")
		}
	}
	if len(a.ListKeys()) != 2 {
		t.Fatal("concurrent create changed existing keys")
	}
	assertLegacyRenamePermissions(t, a, vip, def)
	results := make(chan error, 2)
	for _, store := range stores {
		go func(store *Store) { results <- store.Create("same-name") }(store)
	}
	succeeded := 0
	for i := 0; i < 2; i++ {
		if <-results == nil {
			succeeded++
		}
	}
	if succeeded != 1 {
		t.Fatal("same-name concurrent create must commit exactly once")
	}
}
