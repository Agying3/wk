package pool

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"workbuddy2api/internal/accountpolicy"
)

func TestSharedPoolCodecsOnlyEncodeChanges(t *testing.T) {
	p, _, store, _ := sharedTestPools(t)
	revision := sharedRevisionReader(t, store)
	before := revision()
	var phases sharedBaselinePhases
	s := p.shared.Load()
	s.observe = phases.observe
	p.List()
	s.observe = nil
	if phases.transactions != 1 || phases.decodes != 1 || phases.encodes != 0 || revision() != before {
		t.Fatalf("unchanged transaction codecs: %+v", phases)
	}
	phases = sharedBaselinePhases{}
	s.observe = phases.observe
	p.SpendCredits("A", 7)
	s.observe = nil
	if phases.transactions != 1 || phases.decodes != 1 || phases.encodes != 1 || revision() != before+1 {
		t.Fatalf("changed transaction codecs: %+v", phases)
	}
}

func TestSharedPoolOmittedEmptyPolicyDoesNotWriteOrMutateSource(t *testing.T) {
	p, _, store, _ := sharedTestPools(t)
	updateSharedRuntime(t, store, func(state *sharedState) {
		a := state.Accounts["A"]
		a.State.Scheduling = &accountpolicy.Scheduling{Weight: 2}
		state.Version, state.Accounts["A"] = 2, a
	})
	revision := sharedRevisionReader(t, store)
	before := revision()
	p.mu.Lock()
	p.byUID["A"].policy.DisabledModels = []string{}
	p.mu.Unlock()
	if revision() != before {
		t.Fatal("nil and omitted empty disabled_models caused a writeback")
	}
	source := &accountpolicy.Scheduling{Weight: 2, DisabledModels: []string{}}
	canonical := canonicalSharedAccount(sharedAccount{State: stateAccount{Scheduling: source}})
	if canonical.State.Scheduling.DisabledModels != nil || source.DisabledModels == nil || canonical.State.Scheduling == source {
		t.Fatal("canonical comparison mutated the source policy")
	}
}

func TestSharedPoolBaselineDetectsAliasedMutations(t *testing.T) {
	p, other, store, _ := sharedTestPools(t)
	_, held, err := p.AcquireShared("m", RouteRequest{}, nil, nil, "A", false)
	if err != nil {
		t.Fatal(err)
	}
	updateSharedRuntime(t, store, func(state *sharedState) {
		state.ServiceTimes = map[string]time.Duration{"A": time.Second}
		state.Waiters["A"] = []sharedWaiter{{ID: "w", Owner: "old", Route: RouteRequest{Tenant: "t", Session: "s"}}}
		state.Turns["A"] = sharedTurn{Tenant: "t", Sessions: map[string]string{"t": "s"}}
	})
	revision := sharedRevisionReader(t, store)
	before := revision()
	p.mu.Lock()
	s := p.shared.Load()
	delete(s.state.Leases, held.ID)
	p.byUID["A"].inFlight.Store(0)
	p.serviceTimes["A"] = 2 * time.Second
	p.queueTurns["A"].sessions["t"] = "next"
	p.waiters["A"][0].route.Session = "next"
	p.mu.Unlock()
	state, _ := sharedRuntime(t, store)
	if revision() != before+1 || len(state.Leases) != 0 || state.ServiceTimes["A"] != 2*time.Second || state.Turns["A"].Sessions["t"] != "next" || state.Waiters["A"][0].Route.Session != "next" {
		t.Fatal("mutable collection changes followed the baseline or were lost")
	}
	if got, _ := other.Status("A"); got.InFlight != 0 {
		t.Fatal("another member retained the deleted reservation")
	}
}

func TestSharedPoolLivenessFailureNeverReaps(t *testing.T) {
	p, other, store, _ := sharedTestPools(t)
	_, held, err := p.AcquireShared("m", RouteRequest{}, nil, nil, "A", false)
	if err != nil || held.ID == "" {
		t.Fatal("reserve", err)
	}
	revision := sharedRevisionReader(t, store)
	before := revision()
	probeErr := errors.New("owner proof unavailable")
	other.shared.Load().alive = func(string) (bool, error) { return false, probeErr }
	other.Status("A")
	if !errors.Is(other.SharedError(), probeErr) {
		t.Fatal("liveness error did not fence the member")
	}
	state, _ := sharedRuntime(t, store)
	if revision() != before || state.Leases[held.ID].Lease != held {
		t.Fatal("failed proof reclaimed a live owner's reservation")
	}
	if a, _, err := other.AcquireShared("m", RouteRequest{}, nil, nil, "A", false); a != nil || err == nil {
		t.Fatal("fenced member admitted after failed owner proof")
	}
	if err := p.ReleaseLease(held); err != nil {
		t.Fatal("owner could not finish after another member's proof failure", err)
	}
}

func TestSharedPoolFailedCommitRestoresOriginalCompanionAndMutableState(t *testing.T) {
	p, _, store, _ := sharedTestPools(t)
	updateSharedRuntime(t, store, func(state *sharedState) {
		state.ServiceTimes = map[string]time.Duration{"A": time.Second}
		state.Waiters["A"] = []sharedWaiter{{ID: "w", Owner: "old"}}
		state.Turns["A"] = sharedTurn{Sessions: map[string]string{"t": "before"}}
	})
	// Simulate an old V1 writer that dropped observations from the main row.
	tx, err := store.Begin(t.Context(), "pool/runtime")
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	data, err := json.Marshal(observations{"A": {Path: "offline-account-A.json", Revision: 9, Unknown: 3}})
	if err == nil {
		err = tx.WriteRelated(observationKey, data)
	}
	if err == nil {
		err = tx.CommitCurrent()
	}
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	s := p.shared.Load()
	p.byUID["A"].unknownCharges = 0
	p.serviceTimes["A"] = 9 * time.Second
	p.queueTurns["A"].sessions["t"] = "after"
	p.waiters["A"][0].id = "after"
	if err := s.tx.Rollback(); err != nil {
		p.mu.Unlock()
		t.Fatal(err)
	}
	p.mu.Unlock()
	if p.SharedError() == nil || p.byUID["A"].unknownCharges != 3 || p.serviceTimes["A"] != time.Second || p.queueTurns["A"].sessions["t"] != "before" || p.waiters["A"][0].id != "w" {
		t.Fatal("failed commit did not reconstruct the original row and observations")
	}
}
