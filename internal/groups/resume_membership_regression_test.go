package groups

import (
	"errors"
	"testing"

	"workbuddy2api/internal/provider"
)

func TestEqualMembershipsUsesSetsWithoutMutatingInput(t *testing.T) {
	input := []string{"z", "a", "a"}
	if !EqualMemberships(input, []string{"a", "z"}) || EqualMemberships(input, []string{"a"}) {
		t.Fatal("group set comparison is incorrect")
	}
	if input[0] != "z" || input[1] != "a" || len(input) != 3 {
		t.Fatal("comparison mutated the caller's group list")
	}
}

func TestResumeMembershipPreservesExplicitAssignments(t *testing.T) {
	for _, source := range []string{provider.WorkBuddy, provider.Raccoon} {
		t.Run(source, func(t *testing.T) {
			dir := t.TempDir()
			owner, err := New(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"a", "z"} {
				if err := owner.CreateWithRegion(name, RegionCN); err != nil {
					t.Fatal(err)
				}
			}
			peer, err := New(dir)
			if err != nil {
				t.Fatal(err)
			}
			authority := &groupAuthorityFixture{}
			owner.SetSharedAuthority(authority, true)
			peer.SetSharedAuthority(authority, true)
			uid := "account"
			if source == provider.Raccoon {
				uid = provider.GroupKey(source, uid)
			}
			// Load absence in the peer, then commit an explicit empty choice
			// through the other process before attempting the retry.
			if _, exists, err := peer.RegisteredMembership(uid); err != nil || exists {
				t.Fatalf("initial assignment: exists=%v error=%v", exists, err)
			}
			if err := owner.SetAccountGroups(uid, nil); err != nil {
				t.Fatal(err)
			}
			if err := peer.ResumeAccountGroups(uid, source, RegionCN, []string{"z", "a"}); !errors.Is(err, ErrMembershipChanged) {
				t.Fatalf("empty administrator assignment overwritten: %v", err)
			}
			if got, exists, err := owner.RegisteredMembership(uid); err != nil || !exists || len(got) != 0 {
				t.Fatalf("empty assignment lost: %v %v %v", got, exists, err)
			}
			if err := owner.SetAccountGroups(uid, []string{"a"}); err != nil {
				t.Fatal(err)
			}
			if err := peer.ResumeAccountGroups(uid, source, RegionCN, []string{"a", "z"}); !errors.Is(err, ErrMembershipChanged) {
				t.Fatalf("different assignment overwritten: %v", err)
			}
			if err := owner.RemoveAccountChecked(uid); err != nil {
				t.Fatal(err)
			}
			if err := peer.ResumeAccountGroups(uid, source, RegionCN, []string{"z", "a"}); err != nil {
				t.Fatal(err)
			}
			if err := owner.ResumeAccountGroups(uid, source, RegionCN, []string{"z", "a", "a"}); err != nil {
				t.Fatalf("set-equivalent retry: %v", err)
			}
			fresh, err := New(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got, exists, err := fresh.RegisteredMembership(uid); err != nil || !exists || !EqualMemberships(got, []string{"z", "a"}) {
				t.Fatalf("persisted assignment: %v %v %v", got, exists, err)
			}
		})
	}
}
