package groups

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"

	"workbuddy2api/internal/provider"
)

type membershipMutationCase struct {
	name           string
	membershipOnly bool
	apply          func(*Store, Key) error
}

func membershipMutationCases() []membershipMutationCase {
	return []membershipMutationCase{
		{"remove-account", true, func(s *Store, _ Key) error { s.RemoveAccount("u1"); return nil }},
		{"migrate", true, func(s *Store, _ Key) error {
			if s.MigrateUnregistered([]string{"new-account"}, nil) != 1 {
				return errors.New("migration did not commit one account")
			}
			return nil
		}},
		{"delete-group", false, func(s *Store, _ Key) error { return s.Delete("disposable") }},
		{"region", false, func(s *Store, _ Key) error { return s.SetGroupRegion(DefaultGroup, RegionCN) }},
		{"bindings", false, func(s *Store, _ Key) error { return s.SetProxyBindings(DefaultGroup, []string{"own-binding"}) }},
		{"remove-proxy-reference", false, func(s *Store, _ Key) error {
			if s.RemoveProxyGroupRef("pg-vip") != 1 {
				return errors.New("proxy cleanup did not commit one group")
			}
			return nil
		}},
		{"create-key", false, func(s *Store, _ Key) error { _, err := s.CreateKey("own-key", "vip"); return err }},
		{"update-key", false, func(s *Store, key Key) error { return s.UpdateKey(key.ID, "own-key-update", "vip") }},
		{"delete-key", false, func(s *Store, key Key) error { return s.DeleteKey(key.ID) }},
	}
}

func TestMembershipAllWritersPreserveFinalPeerState(t *testing.T) {
	for _, tc := range membershipMutationCases() {
		t.Run(tc.name, func(t *testing.T) {
			s, vip, def := renameFixture(t)
			if err := s.Create("disposable"); err != nil {
				t.Fatal(err)
			}
			peer := s.copyStateLocked()
			peer.accountOf["u2"] = []string{}
			peer.groups = append(peer.groups, "peer-group")
			peer.regions["vip"], peer.regions["peer-group"] = RegionGlobal, RegionCN
			peer.pgBindings["vip"] = []string{"peer-binding", "pg-vip"}
			for i := range peer.keys {
				if peer.keys[i].ID == def.ID {
					peer.keys[i].Name = "peer-key-update"
				}
				if peer.keys[i].ID == vip.ID {
					peer.keys[i].Providers = []string{provider.CodeArts}
				}
			}
			peer.keys = append(peer.keys, Key{ID: "peer-key-id", Key: "synthetic-peer-key", Name: "peer-added", Group: "peer-group"})
			values := []any{peer.groups, peer.accountOf, peer.keys, peer.regions, peer.pgBindings}
			var committed [][]byte
			for _, value := range values {
				raw, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				committed = append(committed, raw)
			}
			authority := &lateOrphanAuthority{at: 2, inject: func() error {
				for i, path := range s.renamePaths() {
					if err := writeFileAtomic(path, committed[i]); err != nil {
						return err
					}
				}
				return nil
			}}
			s.SetSharedAuthority(authority, true)
			if err := tc.apply(s, vip); err != nil {
				t.Fatal(err)
			}
			if authority.calls != 2 {
				t.Fatalf("final transaction not exercised: %d", authority.calls)
			}
			fresh := s.fresh()
			if err := fresh.loadAll(); err != nil {
				t.Fatal(err)
			}
			if names, exists := fresh.accountOf["u2"]; !exists || len(names) != 0 {
				t.Fatal("writer restored peer-revoked account")
			}
			if !fresh.hasGroupLocked("peer-group") || fresh.regions["vip"] != RegionGlobal || fresh.regions["peer-group"] != RegionCN {
				t.Fatal("writer lost peer group or region")
			}
			wantBindings := []string{"peer-binding", "pg-vip"}
			if tc.name == "remove-proxy-reference" {
				wantBindings = []string{"peer-binding"}
			}
			if !slices.Equal(fresh.pgBindings["vip"], wantBindings) {
				t.Fatal("writer lost peer proxy binding")
			}
			foundPeer, foundDef, foundVIP, foundOwn := false, false, false, false
			for _, key := range fresh.keys {
				if key.ID == "peer-key-id" {
					foundPeer = true
				}
				if key.ID == def.ID {
					foundDef = key.Name == "peer-key-update"
				}
				if key.ID == vip.ID {
					foundVIP = true
					if !slices.Equal(key.Providers, []string{provider.CodeArts}) {
						t.Fatal("writer lost peer provider grants")
					}
					if tc.name == "update-key" && key.Name != "own-key-update" {
						t.Fatal("key update not applied")
					}
				}
				if key.Name == "own-key" {
					foundOwn = true
				}
			}
			if !foundPeer || !foundDef || foundVIP != (tc.name != "delete-key") {
				t.Fatal("writer lost peer keys or did not apply key deletion")
			}
			switch tc.name {
			case "remove-account":
				if _, exists := fresh.accountOf["u1"]; exists {
					t.Fatal("membership removal not applied")
				}
			case "migrate":
				if !slices.Equal(fresh.accountOf["new-account"], []string{DefaultGroup}) {
					t.Fatal("migration not applied")
				}
			case "delete-group":
				if fresh.hasGroupLocked("disposable") {
					t.Fatal("group deletion not applied")
				}
			case "region":
				if fresh.regions[DefaultGroup] != RegionCN {
					t.Fatal("region update not applied")
				}
			case "bindings":
				if !slices.Equal(fresh.pgBindings[DefaultGroup], []string{"own-binding"}) {
					t.Fatal("binding update not applied")
				}
			case "create-key":
				if !foundOwn {
					t.Fatal("key creation not applied")
				}
			}
		})
	}
}

func TestMembershipWritersDoNotPublishFailedChanges(t *testing.T) {
	for _, tc := range membershipMutationCases() {
		t.Run(tc.name, func(t *testing.T) {
			s, vip, _ := renameFixture(t)
			if err := s.Create("disposable"); err != nil {
				t.Fatal(err)
			}
			before := s.copyStateLocked()
			files := readRenameFiles(t, s)
			blocked := s.fp + ".tmp"
			if tc.membershipOnly {
				blocked = s.accFp + ".tmp"
			}
			if err := os.Mkdir(blocked, 0700); err != nil {
				t.Fatal(err)
			}
			err := tc.apply(s, vip)
			if tc.name != "remove-account" && err == nil {
				t.Fatal("persistence failure hidden")
			}
			state := func(store *Store) []any {
				return []any{store.groups, store.accountOf, store.keys, store.regions, store.pgBindings}
			}
			if !reflect.DeepEqual(state(s), state(before)) {
				t.Fatal("failed mutation published cache changes")
			}
			assertRenameFiles(t, s, files)
			if err := os.Remove(blocked); err != nil {
				t.Fatal(err)
			}
			if err := tc.apply(s, vip); err != nil {
				t.Fatalf("retry failed: %v", err)
			}
		})
	}
}

func TestMembershipFinalValidationUsesPeerReferences(t *testing.T) {
	for _, operation := range []string{"delete-group", "create-key", "update-key", "region", "bindings"} {
		t.Run(operation, func(t *testing.T) {
			s, vip, _ := renameFixture(t)
			if err := s.Create("disposable"); err != nil {
				t.Fatal(err)
			}
			authority := &lateOrphanAuthority{at: 2, inject: func() error {
				switch operation {
				case "delete-group":
					next := copyMemberships(s.accountOf)
					next["peer-only"] = []string{"disposable"}
					raw, _ := json.Marshal(next)
					return writeFileAtomic(s.accFp, raw)
				case "update-key":
					keys := append([]Key{}, s.keys...)
					for i := range keys {
						if keys[i].ID == vip.ID {
							keys[i].Providers = []string{provider.CodeArts}
						}
					}
					raw, _ := json.Marshal(keys)
					return writeFileAtomic(s.keysFp, raw)
				default:
					groups := slices.DeleteFunc(slices.Clone(s.groups), func(name string) bool { return name == "disposable" })
					raw, _ := json.Marshal(groups)
					return writeFileAtomic(s.fp, raw)
				}
			}}
			s.SetSharedAuthority(authority, true)
			var err error
			switch operation {
			case "delete-group":
				err = s.Delete("disposable")
			case "create-key":
				_, err = s.CreateKey("blocked", "disposable")
			case "update-key":
				err = s.UpdateKey(vip.ID, "blocked", DefaultGroup)
			case "region":
				err = s.SetGroupRegion("disposable", RegionCN)
			case "bindings":
				err = s.SetProxyBindings("disposable", []string{"blocked"})
			}
			if err == nil {
				t.Fatal("mutation validated a stale snapshot")
			}
			if authority.calls != 2 {
				t.Fatal("final transaction not exercised")
			}
			fresh := s.fresh()
			if err := fresh.loadAll(); err != nil {
				t.Fatal(err)
			}
			if operation == "delete-group" && (!fresh.hasGroupLocked("disposable") || !slices.Equal(fresh.accountOf["peer-only"], []string{"disposable"})) {
				t.Fatal("peer reference overwritten by rejected deletion")
			}
			if operation == "update-key" {
				for _, key := range fresh.keys {
					if key.ID == vip.ID && (key.Group != "vip" || !slices.Equal(key.Providers, []string{provider.CodeArts})) {
						t.Fatal("peer provider grants overwritten by rejected rebind")
					}
				}
			}
		})
	}
}

func TestMembershipEnsureAndMigrationPreserveConcurrentRegistration(t *testing.T) {
	for _, operation := range []string{"initialize", "default", "migrate"} {
		t.Run(operation, func(t *testing.T) {
			s, _, _ := renameFixture(t)
			authority := &lateOrphanAuthority{at: 2, inject: func() error {
				next := copyMemberships(s.accountOf)
				next["late"] = []string{"vip"}
				raw, _ := json.Marshal(next)
				return writeFileAtomic(s.accFp, raw)
			}}
			s.SetSharedAuthority(authority, true)
			var err error
			switch operation {
			case "initialize":
				err = s.EnsureAccountGroups("late", []string{})
			case "default":
				err = s.EnsureDefaultAccount("late", RegionCN)
			case "migrate":
				if s.MigrateUnregistered([]string{"late"}, nil) != 0 {
					t.Fatal("migration overwrote concurrent registration")
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			fresh := s.fresh()
			if err := fresh.loadAll(); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(fresh.accountOf["late"], []string{"vip"}) {
				t.Fatal("initializer overwrote administrator membership")
			}
			if err := s.EnsureAccountGroups("new-empty", []string{}); err != nil {
				t.Fatal(err)
			}
			if names, exists := s.SnapshotAccountGroups()["new-empty"]; !exists || len(names) != 0 {
				t.Fatal("initializer failed to persist explicit empty membership")
			}
		})
	}
}
