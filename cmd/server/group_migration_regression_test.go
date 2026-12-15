package main

import (
	"testing"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/pool"
)

func TestOwnerMigrationSkipsPendingAndDeleting(t *testing.T) {
	g, err := groups.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := pool.New("")
	p.Add(&auth.Auth{UID: "legacy"})
	p.Add(&auth.Auth{UID: "deleting"})
	if a, busy, err := p.BeginDelete("deleting"); a == nil || busy || err != nil {
		t.Fatalf("begin delete: busy=%v err=%v", busy, err)
	}
	if ok, err := p.AddPending(&auth.Auth{UID: "pending"}, "imported; pending", []string{"default"}); !ok || err != nil {
		t.Fatalf("add pending: %v %v", ok, err)
	}
	p.Add(&auth.Auth{UID: "empty"})
	if err := g.SetAccountGroups("empty", nil); err != nil {
		t.Fatal(err)
	}
	if got := migrateOwnerGroups(g, p, false); got != 0 {
		t.Fatalf("standby migrated %d", got)
	}
	if got := migrateOwnerGroups(g, p, true); got != 1 {
		t.Fatalf("owner migrated %d, want only legacy", got)
	}
	for _, uid := range []string{"pending", "deleting"} {
		if names, exists, err := g.RegisteredMembership(uid); err != nil || exists {
			t.Fatalf("%s unexpectedly registered: %v %v %v", uid, names, exists, err)
		}
	}
	if names, exists, err := g.RegisteredMembership("empty"); err != nil || !exists || len(names) != 0 {
		t.Fatalf("empty choice lost: %v %v %v", names, exists, err)
	}
	if !g.AccountsInGroup(groups.DefaultGroup)["legacy"] {
		t.Fatal("legacy account was not migrated")
	}
}
