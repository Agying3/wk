package codeartsruntime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/providers/codearts"
)

func TestCodeArtsPeriodicConfirmationResumesWithoutClaimable(t *testing.T) {
	for _, claimable := range []bool{false, true} {
		t.Run(map[bool]string{false: "not_claimable", true: "lagging_claimable"}[claimable], func(t *testing.T) {
			ctx := context.Background()
			r, f := rightsRuntime(t)
			enableAutomaticRights(t, r)
			f.needConfirm = true
			f.confirmError = &codearts.Error{Kind: codearts.KindUpstream, Code: "codearts_activity_not_refreshable"}
			if err := r.RefreshDueEntitlements(ctx); err == nil {
				t.Fatal("setup must reject the first confirmation")
			}
			if f.writes.Load() != 1 || f.confirms.Load() != 1 {
				t.Fatal("first collection repeated an operation")
			}
			f.confirmError = nil
			f.activityStatus = "CLAIMED"
			f.claimable = claimable
			f.now = f.now.Add(61 * time.Second)
			if err := r.RefreshDueEntitlements(ctx); err != nil {
				t.Fatal(err)
			}
			state, err := r.Entitlements(ctx, "ca_a")
			if err != nil || state.Tasks["claim/57"].Status != "claimed" || f.writes.Load() != 1 || f.confirms.Load() != 2 {
				t.Fatalf("pending confirmation was not resumed exactly once: state=%+v claim=%d confirm=%d err=%v", state.Tasks["claim/57"], f.writes.Load(), f.confirms.Load(), err)
			}
			f.now = f.now.Add(61 * time.Second)
			if err := r.RefreshDueEntitlements(ctx); err != nil || f.writes.Load() != 1 || f.confirms.Load() != 2 {
				t.Fatal("a completed reward was sent again", err)
			}
		})
	}
}

func TestCodeArtsPeriodicRewardsPreserveUnresolvedAndCompletedGuards(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     string
		status   string
		activity string
		guard    time.Duration
		proof    bool
	}{
		{name: "unknown_claim", kind: "claim", status: "unknown", proof: true},
		{name: "unverified_claim", kind: "claim", status: "verification_required", proof: true},
		{name: "unknown_confirmation_with_pending_catalog", kind: "confirm", status: "unknown", activity: "CLAIMED", proof: true},
		{name: "unverified_confirmation_with_pending_catalog", kind: "confirm", status: "verification_required", activity: "CLAIMED", proof: true},
		{name: "claimed_cooldown", kind: "claim", status: "claimed", guard: time.Hour},
		{name: "claimed_without_window", kind: "claim", status: "claimed"},
		{name: "claimed_final_catalog_after_window", kind: "confirm", status: "claimed", activity: "CONFIRMED", guard: -time.Hour},
		{name: "pending_without_confirmation_evidence", kind: "claim", status: "awaiting_confirmation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, f := rightsRuntime(t)
			enableAutomaticRights(t, r)
			f.activityStatus = tc.activity
			task := RewardTask{Kind: tc.kind, CampaignID: 57, Status: tc.status, AttemptID: "old", UpdatedAt: f.now}
			if tc.guard != 0 {
				task.NextClaimNotBefore = f.now.Add(tc.guard)
			}
			if tc.proof {
				required := true
				task.Claim = &codearts.ActivityClaim{CampaignID: 57, RequiresConfirmation: &required}
			}
			if err := r.update(ctx, func(s *runtimeState) error {
				s.Accounts["ca_a"].Entitlements.Tasks = map[string]RewardTask{"claim/57": task}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := r.RefreshDueEntitlements(ctx); err != nil || f.writes.Load() != 0 || f.confirms.Load() != 0 {
				t.Fatal("periodic work replayed a guarded reward", err)
			}
			state, err := r.Entitlements(ctx, "ca_a")
			if err != nil || state.Tasks["claim/57"].Status != tc.status {
				t.Fatal("collection unlocked a guarded reward", err)
			}
		})
	}
}

func TestCodeArtsPeriodicClaimReadbackAllowsFirstConfirmation(t *testing.T) {
	for _, status := range []string{"unknown", "verification_required"} {
		t.Run(status, func(t *testing.T) {
			ctx := context.Background()
			r, f := rightsRuntime(t)
			enableAutomaticRights(t, r)
			f.activityStatus = "CLAIMED"
			f.claimable = false
			if err := r.update(ctx, func(s *runtimeState) error {
				s.Accounts["ca_a"].Entitlements.Tasks = map[string]RewardTask{"claim/57": {Kind: "claim", CampaignID: 57, Status: status, AttemptID: "lost-claim", UpdatedAt: f.now}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := r.RefreshDueEntitlements(ctx); err != nil || f.writes.Load() != 0 || f.confirms.Load() != 1 {
				t.Fatal("explicit claim readback did not allow its first confirmation", err)
			}
			state, err := r.Entitlements(ctx, "ca_a")
			task := state.Tasks["claim/57"]
			if err != nil || task.Status != "claimed" || task.Claim == nil || task.Claim.RequiresConfirmation == nil || !*task.Claim.RequiresConfirmation {
				t.Fatal("confirmation lost its recovered claim evidence", err)
			}
		})
	}
}

func TestCodeArtsPeriodicPendingConfirmationRequiresLiveActivity(t *testing.T) {
	ctx := context.Background()
	r, f := rightsRuntime(t)
	f.needConfirm = true
	if _, err := r.RunReward(ctx, "ca_a", "claim", 57); err != nil {
		t.Fatal(err)
	}
	enableAutomaticRights(t, r)
	f.omitActivities = true
	if err := r.RefreshDueEntitlements(ctx); err != nil || f.confirms.Load() != 0 || f.writes.Load() != 1 {
		t.Fatal("missing activity was treated as confirmation eligibility", err)
	}
	state, err := r.Entitlements(ctx, "ca_a")
	if err != nil || state.Tasks["claim/57"].Status != "awaiting_confirmation" {
		t.Fatal("a missing activity erased the pending confirmation", err)
	}
}

func TestCodeArtsPeriodicDailyClaimCanResumeAfterLocalWindow(t *testing.T) {
	ctx := context.Background()
	r, f := rightsRuntime(t)
	enableAutomaticRights(t, r)
	if err := r.RefreshDueEntitlements(ctx); err != nil || f.writes.Load() != 1 {
		t.Fatal("first daily claim failed", err)
	}
	f.now = f.now.Add(61 * time.Second)
	if err := r.RefreshDueEntitlements(ctx); err != nil || f.writes.Load() != 1 {
		t.Fatal("daily claim ignored its local window", err)
	}
	f.now = f.now.Add(24 * time.Hour)
	if err := r.RefreshDueEntitlements(ctx); err != nil || f.writes.Load() != 2 || f.confirms.Load() != 0 {
		t.Fatal("fresh eligibility after the local window stayed permanently blocked", err)
	}
}

func TestCodeArtsPeriodicResumedConfirmationRechecksAdmission(t *testing.T) {
	for _, control := range []string{"owner", "account", "collection", "auto_claim"} {
		t.Run(control, func(t *testing.T) {
			ctx := context.Background()
			r, f := rightsRuntime(t)
			f.needConfirm = true
			if _, err := r.RunReward(ctx, "ca_a", "claim", 57); err != nil {
				t.Fatal(err)
			}
			enableAutomaticRights(t, r)
			f.activityStatus = "CLAIMED"
			f.claimable = false
			if control == "owner" {
				r.opts.ModelRefreshAdmission = func() (func(), bool) { return nil, false }
			} else {
				var setups atomic.Int32
				r.opts.ProtocolFactory = func(_ context.Context, _, purpose string) (Protocol, error) {
					if purpose == "entitlements" && setups.Add(1) == 2 {
						if err := disableAutomaticRights(ctx, r, control); err != nil {
							t.Fatal(err)
						}
					}
					return f, nil
				}
			}
			if err := r.RefreshDueEntitlements(ctx); err != nil || f.confirms.Load() != 0 || f.writes.Load() != 1 {
				t.Fatal("resumed confirmation bypassed current admission", err)
			}
			state, err := r.Entitlements(ctx, "ca_a")
			if err != nil || state.Tasks["claim/57"].Status != "awaiting_confirmation" {
				t.Fatal("revoked admission erased the pending confirmation", err)
			}
		})
	}
}

func TestCodeArtsExpiredConfirmationIntentRetainsUnknownEvidence(t *testing.T) {
	ctx := context.Background()
	r, f := rightsRuntime(t)
	f.needConfirm = true
	if _, err := r.RunReward(ctx, "ca_a", "claim", 57); err != nil {
		t.Fatal(err)
	}
	enableAutomaticRights(t, r)
	if err := r.update(ctx, func(s *runtimeState) error {
		s.Accounts["ca_a"].EntitlementTask = &entitlementIntent{AttemptID: "lost-confirm", Kind: "confirm", CampaignID: 57, Phase: "sending", Deadline: f.now.Add(-time.Second)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.activityStatus = "CLAIMED"
	f.claimable = false
	if err := r.RefreshDueEntitlements(ctx); err != nil || f.confirms.Load() != 0 || f.writes.Load() != 1 {
		t.Fatal("expired confirmation was replayed", err)
	}
	state, err := r.Entitlements(ctx, "ca_a")
	task := state.Tasks["claim/57"]
	if err != nil || task.Kind != "confirm" || task.Status != "unknown" || task.AttemptID != "lost-confirm" || task.ErrorCode != "outcome_uncertain" || task.Claim == nil || task.Claim.RequiresConfirmation == nil || !*task.Claim.RequiresConfirmation {
		t.Fatalf("expired intent lost its claim evidence: %+v %v", task, err)
	}
	if _, err := r.RunReward(ctx, "ca_a", "confirm", 57); !errors.Is(err, ErrEntitlements) || f.confirms.Load() != 0 {
		t.Fatal("unknown confirmation allowed a manual replay", err)
	}
	f.activityStatus = "CONFIRMED"
	state, err = r.RefreshEntitlements(ctx, "ca_a")
	if err != nil || state.Tasks["claim/57"].Status != "claimed" || f.confirms.Load() != 0 {
		t.Fatal("explicit completed readback did not settle the unknown confirmation", err)
	}
}

func TestCodeArtsExpiredEntitlementIntentRecoveryFailsClosed(t *testing.T) {
	now := time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)
	t.Run("live_sending", func(t *testing.T) {
		intent := &entitlementIntent{AttemptID: "live", Kind: "claim", CampaignID: 57, Phase: "sending", Deadline: now.Add(time.Minute)}
		a := &accountRecord{EntitlementTask: intent}
		if err := recoverExpiredEntitlementIntent(a, now); !errors.Is(err, ErrBusy) || a.EntitlementTask != intent || len(a.Entitlements.Tasks) != 0 {
			t.Fatal("live send was recovered", err)
		}
	})
	t.Run("expired_checking", func(t *testing.T) {
		a := &accountRecord{EntitlementTask: &entitlementIntent{Kind: "claim", Phase: "checking", Deadline: now.Add(-time.Second)}}
		if err := recoverExpiredEntitlementIntent(a, now); err != nil || a.EntitlementTask != nil || len(a.Entitlements.Tasks) != 0 {
			t.Fatal("read-only checking invented a write guard", err)
		}
	})
	t.Run("full_ledger", func(t *testing.T) {
		intent := &entitlementIntent{AttemptID: "lost", Kind: "claim", CampaignID: 2001, Phase: "sending", Deadline: now.Add(-time.Second)}
		a := &accountRecord{EntitlementTask: intent, Entitlements: EntitlementState{Tasks: map[string]RewardTask{}}}
		for i := int64(1); i <= 1000; i++ {
			a.Entitlements.Tasks[rewardKey("claim", i)] = RewardTask{Kind: "claim", CampaignID: i, Status: "claimed"}
		}
		if err := recoverExpiredEntitlementIntent(a, now); !errors.Is(err, ErrEntitlements) || a.EntitlementTask != intent || len(a.Entitlements.Tasks) != 1000 {
			t.Fatal("full ledger discarded a send without a durable guard", err)
		}
	})
	t.Run("last_task_evidence", func(t *testing.T) {
		required := true
		claim := &codearts.ActivityClaim{CampaignID: 57, RequiresConfirmation: &required}
		a := &accountRecord{EntitlementTask: &entitlementIntent{AttemptID: "lost", Kind: "confirm", CampaignID: 57, Phase: "sending", Deadline: now.Add(-time.Second)}, Entitlements: EntitlementState{LastTask: &RewardTask{Kind: "claim", CampaignID: 57, Status: "awaiting_confirmation", Claim: claim}}}
		if err := recoverExpiredEntitlementIntent(a, now); err != nil {
			t.Fatal(err)
		}
		task := a.Entitlements.Tasks["claim/57"]
		if a.EntitlementTask != nil || task.Status != "unknown" || task.Claim != claim || a.Entitlements.LastTask == nil || a.Entitlements.LastTask.Status != "unknown" {
			t.Fatal("recovery lost the earlier claim proof")
		}
	})
}

func TestCodeArtsRewardSendGetsFreshRecoveryDeadline(t *testing.T) {
	ctx := context.Background()
	r, f := rightsRuntime(t)
	f.beforeList = func() { f.now = f.now.Add(3 * time.Minute) }
	f.afterClaim = func() {
		state, err := r.view(ctx)
		if err != nil {
			t.Error(err)
			return
		}
		intent := state.Accounts["ca_a"].EntitlementTask
		if intent == nil || intent.Phase != "sending" || !intent.Deadline.Equal(f.now.Add(2*time.Minute)) {
			t.Error("the POST inherited an already expired checking deadline")
		}
	}
	if _, err := r.RunReward(ctx, "ca_a", "claim", 57); err != nil || f.writes.Load() != 1 {
		t.Fatal("long preparation failed to admit one bounded write", err)
	}
}
