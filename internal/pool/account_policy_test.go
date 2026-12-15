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

func TestWorkBuddyPolicyPersistenceAndAdmission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	p := New(path)
	a := &auth.Auth{UID: "only"}
	p.Add(a)
	initial, _ := p.Status(a.UID)
	reserve := 10.0
	policy := accountpolicy.Scheduling{Weight: 3, ReserveCredits: &reserve, DisabledModels: []string{"blocked"}}
	label := "local"
	if err := p.UpdatePolicy(a.UID, initial.PolicyRevision, &policy, &label); err != nil {
		t.Fatal(err)
	}
	if err := p.UpdatePolicy(a.UID, initial.PolicyRevision, nil, &label); !errors.Is(err, ErrPolicyChanged) {
		t.Fatal("stale edit accepted")
	}
	reserve = 0
	policy.DisabledModels[0] = "mutated"
	if p.Pick() != nil {
		t.Fatal("unknown balance admitted")
	}
	p.SetCredits(a.UID, 20)
	if p.PickByUIDForModel(a.UID, "ok") == nil || p.PickByUIDForModel(a.UID, "blocked") != nil || p.PickForModelExcluding("blocked", nil) != nil || p.PickAndAcquireRoute("blocked", RouteRequest{}, nil, nil) != nil || p.DispatchAllowed(a, "blocked") {
		t.Fatal("model guard bypass")
	}
	p.Cooldown(a.UID, CoolSoft, time.Minute, "local")
	if p.PickForModelExcluding("blocked", nil) != nil {
		t.Fatal("fallback bypass")
	}
	p.ClearLocal(a.UID)
	read, ok := p.BeginBalance(a)
	if !ok {
		t.Fatal("cannot collect")
	}
	p.RecordCharge(a.UID, 10, true)
	if p.CommitBalance(read, CreditDetail{Remaining: 20}) || p.Pick() != nil {
		t.Fatal("stale balance restored spent amount")
	}
	if err := p.FlushWithError(); err != nil {
		t.Fatal(err)
	}
	again := New(path)
	again.Add(a)
	if again.AuthByUID(a.UID) != a {
		t.Fatal("explicit add did not replace restored placeholder")
	}
	st, _ := again.Status(a.UID)
	if st.Label != label || st.Scheduling.Weight != 3 || st.EffectiveCredits != 10 || again.Pick() != nil {
		t.Fatal("lost account policy or charged amount")
	}
	again.SetCredits(a.UID, 50)
	again.RecordCharge(a.UID, 0, false)
	if again.Pick() != nil {
		t.Fatal("unknown cost admitted")
	}
	newer, _ := again.BeginBalance(a)
	if !again.CommitBalance(newer, CreditDetail{Remaining: 40}) || again.Pick() == nil || again.CommitBalance(newer, CreditDetail{Remaining: 90}) {
		t.Fatal("invalid settlement")
	}
}

func TestWorkBuddyLocalResetAndDeleteGuard(t *testing.T) {
	p := New("")
	a := &auth.Auth{UID: "u"}
	pending := []string{"default"}
	if ok, err := p.AddPending(a, "imported; pending", pending); !ok || err != nil {
		t.Fatal(err)
	}
	if p.Enable("u") || p.CompleteGroups("u", []string{"other"}) || !p.CompleteGroups("u", pending) || !p.Enable("u") {
		t.Fatal("group guard")
	}
	p.CooldownModel("u", "model", time.Hour, "upstream")
	p.Cooldown("u", CoolHard, time.Hour, "credit")
	if !p.ClearLocal("u") || p.Pick() != nil {
		t.Fatal("cleared hard cooldown")
	}
	p.SetCreditDetail("u", CreditDetail{Remaining: 1})
	if p.PickByUIDForModel("u", "model") != nil {
		t.Fatal("cleared model limit")
	}
	if !p.Acquire("u") {
		t.Fatal("cannot reserve")
	}
	if _, busy, _ := p.BeginDelete("u"); !busy {
		t.Fatal("deleted in flight")
	}
	if _, ok := p.BeginBalance(a); ok {
		t.Fatal("balance began in flight")
	}
	p.Release("u")
	p.Disable("u", "manual disabled")
	p.Cooldown("u", CoolSoft, time.Second, "late")
	p.Disable("u", "late")
	if st, _ := p.Status("u"); st.DisableCause != "manual disabled" {
		t.Fatal("lost operator decision")
	}
	if got, busy, err := p.BeginDelete("u"); got != a || busy || err != nil || p.Enable("u") || p.Acquire("u") {
		t.Fatal("pending deletion bypassed")
	}
}

func TestSharedPolicyCrossInstance(t *testing.T) {
	p, q, _, _ := sharedTestPools(t)
	p.SetCredits("A", 20)
	a := q.AuthByUID("A")
	mark, ok := q.BeginBalance(a)
	if !ok {
		t.Fatal("no read")
	}
	initial, _ := p.Status("A")
	rule := accountpolicy.Scheduling{Weight: 2, DisabledModels: []string{"blocked"}}
	if err := p.UpdatePolicy("A", initial.PolicyRevision, &rule, nil); err != nil {
		t.Fatal(err)
	}
	if got, _, err := q.AcquireShared("blocked", RouteRequest{}, nil, nil, "A", true); err != nil || got != nil {
		t.Fatal("shared admission")
	}
	if err := q.UpdatePolicy("A", initial.PolicyRevision, &rule, nil); !errors.Is(err, ErrPolicyChanged) {
		t.Fatal("stale replica wrote policy")
	}
	p.RecordCharge("A", 5, true)
	if q.CommitBalance(mark, CreditDetail{Remaining: 20}) {
		t.Fatal("stale replica erased charge")
	}
	current, _ := q.Status("A")
	if current.EffectiveCredits != 15 || current.Scheduling.Weight != 2 {
		t.Fatal("shared state diverged")
	}
	if err := q.UpdatePolicy("A", current.PolicyRevision, &accountpolicy.Scheduling{}, nil); err != nil {
		t.Fatal(err)
	}
	if st, _ := p.Status("A"); st.Scheduling.Custom() {
		t.Fatal("reset lost")
	}
}

func TestSharedCredentialReplacementInvalidatesOldScan(t *testing.T) {
	p, q, store, _ := sharedTestPools(t)
	path := filepath.Join(t.TempDir(), "workbuddy-new.json")
	raw := []byte(`{"uid":"new","accessToken":"old","refreshToken":"old-r"}`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	old, err := auth.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	old.FilePath = path
	original, err := auth.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	original.FilePath = path
	p.Add(original)
	if a := q.AuthByUID("new"); a == nil || a.Snapshot().AccessToken != "old" {
		t.Fatal("missing original")
	}
	defer auth.SetSharedAuthority(store)()
	before := original.Snapshot()
	next := before
	next.AccessToken = "replacement"
	next.RefreshToken = "replacement-r"
	if err := auth.WithCredentialWrite(t.Context(), path, func() error { return p.ReplaceVerified(original, before, next) }); err != nil {
		t.Fatal(err)
	}
	if err := q.AttachSharedAuths([]*auth.Auth{old}); err != nil {
		t.Fatal(err)
	}
	if got := q.AuthByUID("new"); got == nil || got.Snapshot().AccessToken != "replacement" {
		t.Fatal("stale bootstrap overwrote verified credential")
	}
	if p.DisableIfCurrent(original, before, "late") || p.IsDisabled("new") {
		t.Fatal("late rejection invalidated new credential")
	}
	if err := old.SaveAtomic(); err == nil {
		t.Fatal("stale writer restored old credential")
	}
}
