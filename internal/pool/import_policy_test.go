package pool

import (
	"path/filepath"
	"testing"

	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/auth"
)

func TestAddPendingPolicyPersistsAndDoesNotOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	p := New(path)
	a := &auth.Auth{UID: "import-policy"}
	reserve := 5.0
	policy := accountpolicy.Scheduling{Weight: 4, ReserveCredits: &reserve, DisabledModels: []string{"blocked"}}
	if added, err := p.AddPendingWithPolicy(a, "imported", []string{"default"}, policy, "label"); !added || err != nil {
		t.Fatalf("add: %v %v", added, err)
	}
	policy.DisabledModels[0] = "changed"
	reserve = 100
	if added, err := p.AddPendingWithPolicy(a, "overwrite", nil, accountpolicy.Scheduling{}, "lost"); added || err != nil {
		t.Fatalf("overwrite: %v %v", added, err)
	}
	q := New(path)
	q.Add(a)
	got, ok := q.Status(a.UID)
	if !ok || !got.Disabled || got.Label != "label" || got.Scheduling.Weight != 4 || got.Scheduling.ReserveCredits == nil || *got.Scheduling.ReserveCredits != 5 || len(got.Scheduling.DisabledModels) != 1 || got.Scheduling.DisabledModels[0] != "blocked" || len(got.PendingGroups) != 1 {
		t.Fatalf("import state lost: %+v", got)
	}
}
