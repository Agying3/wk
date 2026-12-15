package groups

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"workbuddy2api/internal/provider"
)

func TestMembershipMergeUsesFinalSharedSnapshot(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		for _, mode := range []string{"append", "remove"} {
			name := "composite/" + mode
			if legacy {
				name = "legacy/" + mode
			}
			t.Run(name, func(t *testing.T) {
				s, _, _ := renameFixture(t)
				for _, group := range []string{"peer", "other"} {
					if err := s.CreateWithRegion(group, RegionCN); err != nil {
						t.Fatal(err)
					}
				}
				// An overlap peer commits after preparation's snapshot and before
				// this operation's final authority transaction. Its revocation of
				// vip and its unrelated explicit-empty choice must both survive.
				raw := []byte(`{"u1":["peer"],"u2":[]}`)
				authority := &lateOrphanAuthority{at: 2, inject: func() error { return writeFileAtomic(s.accFp, raw) }}
				s.SetSharedAuthority(authority, true)
				target := "other"
				want := []string{"other", "peer"}
				if mode == "remove" {
					target, want = "vip", []string{"peer"}
				}
				if legacy {
					issues, err := s.ChangeAccounts(map[string]string{"u1": RegionCN}, []string{target}, mode)
					if err != nil || issues["u1"] != nil {
						t.Fatalf("legacy change: %v %v", issues, err)
					}
				} else if err := s.ChangeAccountGroups("u1", provider.WorkBuddy, RegionCN, []string{target}, mode); err != nil {
					t.Fatal(err)
				}
				if authority.calls != 2 {
					t.Fatalf("final transaction was not exercised: %d", authority.calls)
				}
				fresh := s.fresh()
				if err := fresh.loadAll(); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(fresh.accountOf["u1"], want) || !slices.Equal(s.accountOf["u1"], want) {
					t.Fatalf("peer update lost: disk=%v memory=%v want=%v", fresh.accountOf["u1"], s.accountOf["u1"], want)
				}
				if names, exists := fresh.accountOf["u2"]; !exists || len(names) != 0 {
					t.Fatal("unrelated peer update lost")
				}
			})
		}
	}
}

func TestMembershipAppendAcrossSharedStores(t *testing.T) {
	s, _, _ := renameFixture(t)
	for _, name := range []string{"a", "b"} {
		if err := s.Create(name); err != nil {
			t.Fatal(err)
		}
	}
	authority := &groupAuthorityFixture{}
	s.SetSharedAuthority(authority, true)
	peer, err := NewShared(filepath.Dir(s.fp), authority, true)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, store := range []*Store{s, peer} {
		wg.Add(1)
		go func(store *Store, group string) {
			defer wg.Done()
			<-start
			if err := store.ChangeAccountGroups("u1", provider.WorkBuddy, RegionCN, []string{group}, "append"); err != nil {
				t.Error(err)
			}
		}(store, []string{"a", "b"}[i])
	}
	close(start)
	wg.Wait()
	if got := peer.AccountGroups("u1"); !slices.Equal(got, []string{"a", "b", "vip"}) {
		t.Fatalf("shared append lost: %v", got)
	}
}

func TestMembershipExplicitEmptyRemainsDistinctFromAbsent(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "composite"
		if legacy {
			name = "legacy"
		}
		t.Run(name, func(t *testing.T) {
			s, _, _ := renameFixture(t)
			if err := s.SetAccountGroups("u1", []string{}); err != nil {
				t.Fatal(err)
			}
			if got := s.AccountGroups("u1"); got == nil || len(got) != 0 {
				t.Fatalf("explicit empty projected as implicit default: %v", got)
			}
			if got := s.AccountGroups("absent"); !slices.Equal(got, []string{DefaultGroup}) {
				t.Fatalf("legacy implicit default changed: %v", got)
			}
			if legacy {
				issues, err := s.ChangeAccounts(map[string]string{"u1": RegionCN}, []string{"vip"}, "append")
				if err != nil || issues["u1"] != nil {
					t.Fatalf("legacy append: %v %v", issues, err)
				}
			} else if err := s.ChangeAccountGroups("u1", provider.WorkBuddy, RegionCN, []string{"vip"}, "append"); err != nil {
				t.Fatal(err)
			}
			if got := s.AccountGroups("u1"); !slices.Equal(got, []string{"vip"}) || s.AccountsInGroup(DefaultGroup)["u1"] {
				t.Fatalf("append unexpectedly granted default: %v", got)
			}
		})
	}
}

func TestMembershipFailureDoesNotPublishAndCanRetry(t *testing.T) {
	for _, shared := range []bool{false, true} {
		name := "serial"
		if shared {
			name = "shared"
		}
		t.Run(name, func(t *testing.T) {
			s, _, _ := renameFixture(t)
			if shared {
				s.SetSharedAuthority(&groupAuthorityFixture{}, true)
			}
			before, err := os.ReadFile(s.accFp)
			if err != nil {
				t.Fatal(err)
			}
			blocked := s.accFp + ".tmp"
			if err := os.Mkdir(blocked, 0700); err != nil {
				t.Fatal(err)
			}
			if err := s.ChangeAccountGroups("u1", provider.WorkBuddy, RegionCN, []string{DefaultGroup}, "append"); err == nil {
				t.Fatal("write failure hidden")
			}
			after, err := os.ReadFile(s.accFp)
			if err != nil || !bytes.Equal(after, before) || !slices.Equal(s.AccountGroups("u1"), []string{"vip"}) {
				t.Fatal("failed write changed disk or memory")
			}
			if err := os.Remove(blocked); err != nil {
				t.Fatal(err)
			}
			if err := s.ChangeAccountGroups("u1", provider.WorkBuddy, RegionCN, []string{DefaultGroup}, "append"); err != nil {
				t.Fatal(err)
			}
			if got := s.AccountGroups("u1"); !slices.Equal(got, []string{DefaultGroup, "vip"}) {
				t.Fatalf("retry did not persist: %v", got)
			}
		})
	}
}

func TestMembershipProviderRulesAndPartialLegacyFailure(t *testing.T) {
	s, _, _ := renameFixture(t)
	if err := s.CreateWithRegion("global", RegionGlobal); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeAccountGroups("ca_new", provider.CodeArts, RegionCN, []string{DefaultGroup}, "append"); !errors.Is(err, ErrInvalidMembership) {
		t.Fatalf("CodeArts default grant accepted: %v", err)
	}
	if err := s.ChangeAccountGroups("ca_new", provider.CodeArts, RegionCN, []string{"vip"}, "append"); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeAccountGroups("ca_new", provider.CodeArts, RegionCN, []string{"vip"}, "remove"); err != nil {
		t.Fatal(err)
	}
	if names, exists := s.SnapshotAccountGroups()["ca_new"]; !exists || len(names) != 0 {
		t.Fatalf("CodeArts removal fell back to default: %v", names)
	}
	issues, err := s.ChangeAccounts(map[string]string{"u1": RegionCN, "u2": RegionGlobal}, []string{"global"}, "replace")
	if err != nil || issues["u1"] == nil || issues["u2"] != nil {
		t.Fatalf("partial validation changed: %v %v", issues, err)
	}
	raw, err := os.ReadFile(s.accFp)
	var saved map[string][]string
	if err != nil || json.Unmarshal(raw, &saved) != nil || !slices.Equal(saved["u1"], []string{"vip"}) || !slices.Equal(saved["u2"], []string{"global"}) {
		t.Fatal("partial legacy batch did not preserve failed account and commit valid account")
	}
}
