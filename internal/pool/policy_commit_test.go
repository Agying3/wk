package pool

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/auth"
)

type rejectingPolicyDB struct{ StatePersister }

func (rejectingPolicyDB) UpsertPoolAccounts(map[string][]byte) error {
	return errors.New("injected storage failure")
}

func TestPolicyFailureDoesNotPublish(t *testing.T) {
	for _, db := range []bool{false, true} {
		p := New("")
		a := &auth.Auth{UID: "x"}
		p.Add(a)
		p.SetCredits("x", 3)
		initial, _ := p.Status("x")
		if db {
			p.persister = rejectingPolicyDB{}
		} else {
			path := filepath.Join(t.TempDir(), "non-directory")
			if err := os.WriteFile(path, []byte("occupied"), 0600); err != nil {
				t.Fatal(err)
			}
			p.stateFp = filepath.Join(path, "state.json")
		}
		label := "uncommitted"
		if err := p.UpdatePolicy("x", initial.PolicyRevision, &accountpolicy.Scheduling{DisabledModels: []string{"m"}}, &label); err == nil {
			t.Fatal("expected storage failure")
		}
		after, _ := p.Status("x")
		if after.Label != "" || after.PolicyRevision != initial.PolicyRevision || !p.DispatchAllowed(a, "m") {
			t.Fatal("failed write published local state")
		}
	}
}

func TestV1WriterCannotErasePoolObservations(t *testing.T) {
	p, q, store, _ := sharedTestPools(t)
	p.SetCredits("A", 100)
	a := q.AuthByUID("A")
	mark, ok := q.BeginBalance(a)
	if !ok {
		t.Fatal("missing account")
	}
	p.RecordCharge("A", 0, false)
	p.Disable("A", "manual disabled")
	p.Cooldown("A", CoolSoft, time.Minute, "late")
	legacy := func() {
		updateSharedRuntime(t, store, func(s *sharedState) {
			if s.Version != 1 {
				t.Fatal("unexpected v2 during overlap")
			}
			v := s.Accounts["A"]
			v.State.ChargeRevision = 0
			v.State.UnknownCharges = 0
			v.State.DisableCause = ""
			s.Accounts["A"] = v
		})
	}
	legacy()
	if q.CommitBalance(mark, CreditDetail{Remaining: 100}) {
		t.Fatal("late balance won")
	}
	st, _ := q.Status("A")
	if st.UnknownCharges != 1 || st.DisableCause != "manual disabled" {
		t.Fatal("legacy writer lost accounting or disable reason")
	}
	if !q.Enable("A") {
		t.Fatal("enable")
	}
	mark, ok = q.BeginBalance(a)
	if !ok || !q.CommitBalance(mark, CreditDetail{Remaining: 90}) {
		t.Fatal("fresh read")
	}
	legacy()
	st, _ = p.Status("A")
	if st.UnknownCharges != 0 || st.DisableCause != "" || st.Credits != 90 {
		t.Fatal("old observations resurrected")
	}
	mark, _ = q.BeginBalance(a)
	updateSharedRuntime(t, store, func(s *sharedState) { v := s.Accounts["A"]; v.Spent += 2; s.Accounts["A"] = v })
	if q.CommitBalance(mark, CreditDetail{Remaining: 90}) {
		t.Fatal("legacy debit lost")
	}
	v := accountpolicy.Scheduling{Weight: 2}
	if err := p.UpdatePolicy("A", st.PolicyRevision, &v, nil); err != nil {
		t.Fatal(err)
	}
	if s, _ := sharedRuntime(t, store); s.Version != 2 {
		t.Fatal("policy did not fence legacy writers")
	}
}
