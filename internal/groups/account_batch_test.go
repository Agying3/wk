package groups

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

func TestChangeAccountsAtomicMergeAndPersistence(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if err := s.CreateWithRegion(name, "cn"); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for _, name := range []string{"a", "b"} {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			if _, err := s.ChangeAccounts(map[string]string{"u": "cn"}, []string{name}, "append"); err != nil {
				t.Error(err)
			}
		}(name)
	}
	wg.Wait()
	want := []string{"a", "b", "default"}
	if got := s.AccountGroups("u"); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	reloaded, err := New(dir)
	if err != nil || !reflect.DeepEqual(reloaded.AccountGroups("u"), want) {
		t.Fatalf("reload failed: %v", err)
	}
	before := s.AccountGroups("u")
	blocked := filepath.Join(dir, "blocked")
	if err := os.WriteFile(blocked, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	s.accFp = filepath.Join(blocked, "account-groups.json")
	if _, err := s.ChangeAccounts(map[string]string{"u": "cn"}, []string{"b"}, "replace"); err == nil {
		t.Fatal("write failure hidden")
	}
	if !reflect.DeepEqual(s.AccountGroups("u"), before) {
		t.Fatal("failed write changed memory")
	}
}

func TestChangeAccountsValidationAndDefaultRegion(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateWithRegion("global", "global"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetGroupRegion("default", "cn"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAccountGroups("u", []string{"global"}); err != nil {
		t.Fatal(err)
	}
	issues, err := s.ChangeAccounts(map[string]string{"u": "global"}, []string{"global"}, "remove")
	if err != nil || issues["u"] == nil || !reflect.DeepEqual(s.AccountGroups("u"), []string{"global"}) {
		t.Fatalf("incompatible default accepted: %v %v", issues, err)
	}
	for _, mode := range []string{"bad", "replace"} {
		if _, err := s.ChangeAccounts(map[string]string{"u": "global"}, []string{"missing"}, mode); err == nil {
			t.Fatal("invalid target accepted")
		}
	}
}

func TestEnsureDefaultAccountOnlyRegistersAbsentUID(t *testing.T) {
	for _, shared := range []bool{false, true} {
		name := "serial"
		if shared {
			name = "shared"
		}
		t.Run(name, func(t *testing.T) {
			s, _, _ := renameFixture(t)
			authority := &groupAuthorityFixture{}
			if shared {
				s.SetSharedAuthority(authority, true)
			}
			if err := s.SetAccountGroups("u1", []string{}); err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := s.EnsureDefaultAccount("u1", RegionCN); err != nil {
						t.Error(err)
					}
				}()
			}
			wg.Wait()
			if names, exists := s.SnapshotAccountGroups()["u1"]; !exists || len(names) != 0 {
				t.Fatal("explicit empty registration overwritten")
			}
			if s.AccountsInGroup(DefaultGroup)["u1"] {
				t.Fatal("admin-only UID became usable by default key")
			}
			if err := s.SetAccountGroups("explicit-empty-new", []string{}); err != nil {
				t.Fatal(err)
			}
			if err := s.EnsureDefaultAccount("explicit-empty-new", RegionCN); err != nil {
				t.Fatal(err)
			}
			if names, exists := s.SnapshotAccountGroups()["explicit-empty-new"]; !exists || len(names) != 0 {
				t.Fatal("initially empty registration was treated as absent")
			}
			if err := s.EnsureDefaultAccount("new", RegionCN); err != nil {
				t.Fatal(err)
			}
			if !s.AccountsInGroup(DefaultGroup)["new"] {
				t.Fatal("absent UID not registered")
			}
			if err := s.SetGroupRegion(DefaultGroup, RegionGlobal); err != nil {
				t.Fatal(err)
			}
			if err := s.EnsureDefaultAccount("incompatible", RegionCN); err == nil {
				t.Fatal("incompatible default registration accepted")
			}
			if _, exists := s.SnapshotAccountGroups()["incompatible"]; exists {
				t.Fatal("incompatible UID published")
			}
			if shared {
				authority.fail = true
				if err := s.EnsureDefaultAccount("during-outage", RegionGlobal); err == nil {
					t.Fatal("shared read failure treated as missing registration")
				}
				if _, exists := s.accountOf["during-outage"]; exists {
					t.Fatal("shared outage published registration")
				}
			}
		})
	}
}

func TestEnsureDefaultAccountWriteFailureKeepsUIDAbsent(t *testing.T) {
	s, _, _ := renameFixture(t)
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocked, []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	s.accFp = filepath.Join(blocked, "account-groups.json")
	if err := s.EnsureDefaultAccount("new", RegionCN); err == nil {
		t.Fatal("write failure hidden")
	}
	if _, exists := s.SnapshotAccountGroups()["new"]; exists {
		t.Fatal("failed registration published memory")
	}
}

func TestEnsureDefaultAccountRechecksFreshEmptyRecord(t *testing.T) {
	s, _, _ := renameFixture(t)
	next := make(map[string][]string, len(s.accountOf)+1)
	for uid, names := range s.accountOf {
		next[uid] = names
	}
	next["late-empty"] = []string{}
	raw, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	expected := readRenameFiles(t, s)
	expected[1] = raw
	// Publish a legitimate explicit empty choice after the initial read but
	// before registration's final authority transaction reads the files again.
	authority := &lateOrphanAuthority{at: 2, inject: func() error { return writeFileAtomic(s.accFp, raw) }}
	s.SetSharedAuthority(authority, true)
	if err := s.EnsureDefaultAccount("late-empty", RegionCN); err != nil {
		t.Fatal(err)
	}
	if authority.calls != 2 {
		t.Fatal("final registration transaction not exercised")
	}
	assertRenameFiles(t, s, expected)
	if names, exists := s.accountOf["late-empty"]; !exists || len(names) != 0 {
		t.Fatal("fresh explicit empty choice overwritten")
	}
}

func TestEnsureDefaultAccountBootstrapsEmptySharedOwner(t *testing.T) {
	dir := t.TempDir()
	authority := &groupAuthorityFixture{}
	candidate, err := NewShared(dir, authority, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := candidate.EnsureDefaultAccount("new", RegionCN); err != ErrReadOnly {
		t.Fatalf("readonly registration err=%v", err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("readonly candidate wrote files")
	}
	owner, err := NewShared(dir, authority, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.EnsureDefaultAccount("new", RegionCN); err != nil {
		t.Fatal(err)
	}
	if !owner.AccountsInGroup(DefaultGroup)["new"] {
		t.Fatal("first shared account not selectable after reload")
	}
	reopened, err := NewShared(dir, authority, false)
	if err != nil {
		t.Fatal(err)
	}
	if !reopened.AccountsInGroup(DefaultGroup)["new"] {
		t.Fatal("first shared account not selectable after reopen")
	}
}

func TestEnsureDefaultAccountPreservesDefaultOnlyLegacyLayout(t *testing.T) {
	dir := t.TempDir()
	legacy := map[string]string{
		"account-groups.json": `{"legacy":["default"],"admin-only":[]}`,
		"keys.json":           `[{"id":"legacy","key":"synthetic-legacy-default","group":"default"}]`,
		"group-regions.json":  `{"default":"cn"}`,
		"proxy-bindings.json": `{"default":["pg-saved"]}`,
	}
	for name, raw := range legacy {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := NewShared(dir, &groupAuthorityFixture{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureDefaultAccount("new", RegionCN); err != nil {
		t.Fatal(err)
	}
	if got := s.AccountsInGroup(DefaultGroup); !reflect.DeepEqual(got, map[string]bool{"legacy": true, "new": true}) {
		t.Fatalf("legacy/default accounts changed: %v", got)
	}
	if names, exists := s.SnapshotAccountGroups()["admin-only"]; !exists || len(names) != 0 {
		t.Fatal("legacy admin-only record changed")
	}
	if key, err := s.LookupKey("synthetic-legacy-default"); err != nil || key.Group != DefaultGroup {
		t.Fatal("legacy default key changed")
	}
	if s.RegionOf(DefaultGroup) != RegionCN || !reflect.DeepEqual(s.ProxyBindingsOf(DefaultGroup), []string{"pg-saved"}) {
		t.Fatal("legacy restrictions changed")
	}
}

func TestEnsureDefaultAccountBootstrapWriteFailures(t *testing.T) {
	for _, blocked := range []string{"groups.json", "account-groups.json"} {
		t.Run(blocked, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, blocked+".tmp"), 0700); err != nil {
				t.Fatal(err)
			}
			s, err := NewShared(dir, &groupAuthorityFixture{}, true)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.EnsureDefaultAccount("new", RegionCN); err == nil {
				t.Fatal("bootstrap write failure hidden")
			}
			if s.AccountsInGroup(DefaultGroup)["new"] {
				t.Fatal("failed bootstrap authorized UID")
			}
			if _, err := os.Stat(filepath.Join(dir, "account-groups.json")); !os.IsNotExist(err) {
				t.Fatal("failed bootstrap published account file")
			}
		})
	}
}

func TestMissingCoreDefinitionNeverOverwritesOtherGroupReferences(t *testing.T) {
	s, _, _ := renameFixture(t)
	if err := os.Remove(s.fp); err != nil {
		t.Fatal(err)
	}
	before := make([][]byte, 4)
	for i, path := range s.renamePaths()[1:] {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		before[i] = raw
	}
	owner, err := NewShared(filepath.Dir(s.fp), &groupAuthorityFixture{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.EnsureDefaultAccount("new", RegionCN); err == nil {
		t.Fatal("inconsistent nondefault layout initialized")
	}
	if err := owner.Create("another"); err == nil {
		t.Fatal("create overwrote inconsistent nondefault layout")
	}
	if _, err := os.Stat(s.fp); !os.IsNotExist(err) {
		t.Fatal("unknown core definition recreated")
	}
	for i, path := range s.renamePaths()[1:] {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(raw, before[i]) {
			t.Fatalf("existing file %d overwritten", i)
		}
	}
}
