package codeartsruntime

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"workbuddy2api/internal/providers/codearts"
)

type rightsFixture struct {
	*fakeProtocol
	reads            atomic.Int32
	writes           atomic.Int32
	confirms         atomic.Int32
	failRead         bool
	failWrite        bool
	claimable        bool
	needConfirm      bool
	activityStatus   string
	claimError       error
	confirmError     error
	benefitError     error
	omitConfirmation bool
	omitActivities   bool
	afterSnapshot    func()
	beforeList       func()
	afterClaim       func()
}

func (f *rightsFixture) FetchAccountSnapshot(context.Context, codearts.Credential) (codearts.AccountSnapshot, error) {
	f.reads.Add(1)
	if f.failRead {
		return codearts.AccountSnapshot{}, errors.New("synthetic")
	}
	zero := float64(0)
	if f.afterSnapshot != nil {
		f.afterSnapshot()
	}
	return codearts.AccountSnapshot{Source: "fixture", FetchedAt: f.now, CreditBuckets: []codearts.CreditBucket{{Kind: "total", Unit: "credit", Remaining: &zero}}}, nil
}
func (f *rightsFixture) ListActivities(context.Context, codearts.Credential) (codearts.ActivityCatalog, error) {
	f.reads.Add(1)
	if f.beforeList != nil {
		f.beforeList()
	}
	if f.omitActivities {
		return codearts.ActivityCatalog{Source: "fixture", FetchedAt: f.now, Activities: []codearts.Activity{}}, nil
	}
	claimable := f.claimable
	return codearts.ActivityCatalog{Source: "fixture", FetchedAt: f.now, Activities: []codearts.Activity{{CampaignID: 57, Type: codearts.ActivityTypeDailyLogin, Status: f.activityStatus, Claimable: &claimable}}}, nil
}
func (f *rightsFixture) ClaimActivity(context.Context, codearts.Credential, int64) (codearts.ActivityClaim, error) {
	f.writes.Add(1)
	if f.claimError != nil {
		return codearts.ActivityClaim{}, f.claimError
	}
	if f.failWrite {
		return codearts.ActivityClaim{}, &codearts.Error{Kind: codearts.KindTransport, UnknownResult: true}
	}
	need := f.needConfirm
	if f.afterClaim != nil {
		f.afterClaim()
	}
	if f.omitConfirmation {
		return codearts.ActivityClaim{CampaignID: 57}, nil
	}
	return codearts.ActivityClaim{CampaignID: 57, RequiresConfirmation: &need}, nil
}
func (f *rightsFixture) ConfirmActivity(context.Context, codearts.Credential, int64) (codearts.ActivityConfirmation, error) {
	f.confirms.Add(1)
	if f.confirmError != nil {
		return codearts.ActivityConfirmation{}, f.confirmError
	}
	return codearts.ActivityConfirmation{Confirmed: true}, nil
}
func (f *rightsFixture) ClaimBenefit(context.Context, codearts.Credential) (codearts.BenefitClaim, error) {
	f.writes.Add(1)
	if f.benefitError != nil {
		return codearts.BenefitClaim{}, f.benefitError
	}
	return codearts.BenefitClaim{Success: true}, nil
}
func rightsRuntime(t *testing.T) (*Runtime, *rightsFixture) {
	a, s, p := fixtures()
	f := &rightsFixture{fakeProtocol: p, claimable: true}
	r := testRuntime(t, a, s, p)
	r.opts.ProtocolFactory = func(context.Context, string, string) (Protocol, error) { return f, nil }
	seedAccount(t, r, p, "ca_a", false)
	return r, f
}
func TestCodeArtsEntitlementQueriesArePureAndSnapshotsPreserveZero(t *testing.T) {
	r, f := rightsRuntime(t)
	ctx := context.Background()
	first, e := r.Entitlements(ctx, "ca_a")
	if e != nil || first.Status != "unknown" || f.reads.Load() != 0 || f.writes.Load() != 0 {
		t.Fatal("GET caused upstream activity")
	}
	state, e := r.RefreshEntitlements(ctx, "ca_a")
	if e != nil || state.Snapshot == nil || state.Snapshot.CreditBuckets[0].Remaining == nil || *state.Snapshot.CreditBuckets[0].Remaining != 0 {
		t.Fatalf("measured zero lost: %v", e)
	}
	f.failRead = true
	state, e = r.RefreshEntitlements(ctx, "ca_a")
	if e == nil || state.Status != "stale" || state.Snapshot == nil || state.Activities == nil {
		t.Fatal("partial failure erased good values")
	}
	before := f.reads.Load()
	_, _ = r.Entitlements(ctx, "ca_a")
	if f.reads.Load() != before {
		t.Fatal("cached read was not pure")
	}
}
func TestCodeArtsRewardUncertainAndIneligibleNeverReplay(t *testing.T) {
	r, f := rightsRuntime(t)
	ctx := context.Background()
	f.failWrite = true
	task, e := r.RunReward(ctx, "ca_a", "claim", 57)
	if e == nil || task.Status != "unknown" || f.writes.Load() != 1 {
		t.Fatal("unknown write not preserved")
	}
	if _, e := r.RunReward(ctx, "ca_a", "claim", 57); !errors.Is(e, ErrEntitlements) || f.writes.Load() != 1 {
		t.Fatal("unknown claim replayed")
	}
	if _, e = r.RefreshEntitlements(ctx, "ca_a"); e != nil {
		t.Fatal(e)
	}
	if _, e := r.RunReward(ctx, "ca_a", "claim", 57); !errors.Is(e, ErrEntitlements) || f.writes.Load() != 1 {
		t.Fatal("claimable=true incorrectly proved prior failure")
	}
	f.claimable = false
	if _, e := r.RunReward(ctx, "ca_a", "claim", 58); e == nil || f.writes.Load() != 1 {
		t.Fatal("non-delivery campaign sent")
	}
}
func TestCodeArtsRewardConfirmAndAutomaticOwnerAdmission(t *testing.T) {
	r, f := rightsRuntime(t)
	ctx := context.Background()
	f.needConfirm = true
	if e := r.ConfigureEntitlements(ctx, "ca_a", EntitlementSettings{Enabled: true, AutoClaim: true, IntervalSeconds: 60}); e != nil {
		t.Fatal(e)
	}
	var owner atomic.Bool
	r.opts.ModelRefreshAdmission = func() (func(), bool) { return func() {}, owner.Load() }
	if e := r.RefreshDueEntitlements(ctx); e != nil || f.reads.Load() != 0 {
		t.Fatal("paused owner started new work")
	}
	owner.Store(true)
	if e := r.RefreshDueEntitlements(ctx); e != nil {
		t.Fatal(e)
	}
	if f.writes.Load() != 1 || f.confirms.Load() != 1 {
		t.Fatalf("automatic task count %d/%d", f.writes.Load(), f.confirms.Load())
	}
	if _, e := r.RunReward(ctx, "ca_a", "claim", 57); !errors.Is(e, ErrEntitlements) || f.writes.Load() != 1 {
		t.Fatal("duplicate click ignored local guard")
	}
	state, _ := r.Entitlements(ctx, "ca_a")
	if state.LastTask.Status != "claimed" || state.LastTask.NextClaimNotBefore.IsZero() {
		t.Fatal("local guard missing")
	}
	if state.Snapshot.ResetAt != nil {
		t.Fatal("invented upstream reset")
	}
}
func TestCodeArtsRewardCrashedSendingIntentRemainsUnknown(t *testing.T) {
	r, f := rightsRuntime(t)
	ctx := context.Background()
	if e := r.update(ctx, func(s *runtimeState) error {
		s.Accounts["ca_a"].EntitlementTask = &entitlementIntent{AttemptID: "crashed", Kind: "claim", CampaignID: 57, Phase: "sending", Deadline: r.now().Add(-time.Second)}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	if _, e := r.RunReward(ctx, "ca_a", "claim", 57); !errors.Is(e, ErrEntitlements) || f.writes.Load() != 0 {
		t.Fatal("crashed send replayed")
	}
	state, _ := r.Entitlements(ctx, "ca_a")
	if state.LastTask == nil || state.LastTask.Status != "unknown" {
		t.Fatal("crash was not durably visible")
	}
}

func TestCodeArtsHandoffBlocksNewEntitlementWorkAndCooldownChanges(t *testing.T) {
	r, f := rightsRuntime(t)
	ctx := context.Background()
	id := "cah_" + strings.Repeat("a", 40)
	if err := r.update(ctx, func(s *runtimeState) error {
		s.Version = 2
		s.Handoffs[id] = &handoffRecord{HandoffStatus: HandoffStatus{HandoffID: id, Role: "source", SourceAccountID: "ca_a", Phase: "waiting_for_work"}, TokenHash: strings.Repeat("b", 64)}
		s.Accounts["ca_a"].Handoff = &accountHandoff{ID: id, Role: "source", Phase: "waiting_for_work"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.ConfigureEntitlements(ctx, "ca_a", EntitlementSettings{Enabled: true, AutoClaim: true, IntervalSeconds: 60}); !errors.Is(err, ErrHandoff) {
		t.Fatalf("configuration during handoff: %v", err)
	}
	if _, err := r.RefreshEntitlements(ctx, "ca_a"); !errors.Is(err, ErrHandoff) {
		t.Fatalf("refresh during handoff: %v", err)
	}
	if _, err := r.RunReward(ctx, "ca_a", "claim", 57); !errors.Is(err, ErrHandoff) {
		t.Fatalf("claim during handoff: %v", err)
	}
	if err := r.ClearCooldown(ctx, "ca_a"); !errors.Is(err, ErrHandoff) {
		t.Fatalf("cooldown change during handoff: %v", err)
	}
	if err := r.RefreshDueEntitlements(ctx); err != nil || f.reads.Load() != 0 || f.writes.Load() != 0 {
		t.Fatal("paused account performed upstream work", err)
	}
	if _, err := r.Entitlements(ctx, "ca_a"); err != nil {
		t.Fatal("handoff prevented cached inspection", err)
	}
	if err := r.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.ClearCooldown(ctx, "ca_a"); !errors.Is(err, ErrClosed) {
		t.Fatalf("cooldown change after shutdown: %v", err)
	}
}

func TestCodeArtsRewardReadbackRestoresPendingConfirmation(t *testing.T) {
	for _, missingReply := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing_confirmation_field", true: "lost_claim_reply"}[missingReply], func(t *testing.T) {
			r, f := rightsRuntime(t)
			ctx := context.Background()
			f.failWrite = missingReply
			f.omitConfirmation = !missingReply
			task, err := r.RunReward(ctx, "ca_a", "claim", 57)
			if missingReply && (err == nil || task.Status != "unknown") || !missingReply && (err != nil || task.Status != "verification_required") {
				t.Fatalf("unexpected initial result: %+v %v", task, err)
			}
			// claimable may lag behind the explicit lifecycle state. It must not
			// permit a second claim or hide the outstanding confirmation.
			f.activityStatus = "CLAIMED"
			state, err := r.RefreshEntitlements(ctx, "ca_a")
			task = state.Tasks["claim/57"]
			if err != nil || task.Status != "awaiting_confirmation" || task.ErrorCode != "" || task.Claim == nil || task.Claim.RequiresConfirmation == nil || !*task.Claim.RequiresConfirmation {
				t.Fatalf("pending confirmation not recovered: %+v %v", task, err)
			}
			if _, err := r.RunReward(ctx, "ca_a", "claim", 57); !errors.Is(err, ErrEntitlements) || f.writes.Load() != 1 {
				t.Fatal("readback allowed another claim", err)
			}
			if task, err := r.RunReward(ctx, "ca_a", "confirm", 57); err != nil || task.Status != "claimed" || f.confirms.Load() != 1 {
				t.Fatal("recovered claim could not be confirmed", err)
			}
		})
	}
}

func TestCodeArtsRewardReadbackSettlesLostConfirmation(t *testing.T) {
	for _, status := range []string{"CONFIRMED", "CONSUMED"} {
		t.Run(status, func(t *testing.T) {
			r, f := rightsRuntime(t)
			ctx := context.Background()
			f.needConfirm = true
			if _, err := r.RunReward(ctx, "ca_a", "claim", 57); err != nil {
				t.Fatal(err)
			}
			f.confirmError = &codearts.Error{Kind: codearts.KindTransport, UnknownResult: true}
			if task, err := r.RunReward(ctx, "ca_a", "confirm", 57); err == nil || task.Status != "unknown" {
				t.Fatal("lost confirmation was not retained as unknown", err)
			}
			f.activityStatus = status
			f.claimable = false
			state, err := r.RefreshEntitlements(ctx, "ca_a")
			task := state.Tasks["claim/57"]
			if err != nil || task.Status != "claimed" || task.ErrorCode != "" || task.NextClaimNotBefore.IsZero() {
				t.Fatalf("completed confirmation not recovered: %+v %v", task, err)
			}
			if _, err := r.RunReward(ctx, "ca_a", "confirm", 57); !errors.Is(err, ErrEntitlements) || f.confirms.Load() != 1 {
				t.Fatal("completed confirmation was sent again", err)
			}
		})
	}
}

func TestCodeArtsRewardDefiniteRejectionsRemainRetryable(t *testing.T) {
	for _, kind := range []string{"claim", "confirm", "benefit"} {
		for _, rejection := range []struct {
			name string
			err  error
		}{
			{"http_401", &codearts.Error{Kind: codearts.KindAuthExpired, HTTPStatus: 401}},
			{"business_40001", &codearts.Error{Kind: codearts.KindUpstream, Code: "codearts_activity_not_refreshable"}},
		} {
			t.Run(kind+"/"+rejection.name, func(t *testing.T) {
				r, f := rightsRuntime(t)
				ctx := context.Background()
				campaign := int64(57)
				f.needConfirm = true
				if kind == "confirm" {
					if _, err := r.RunReward(ctx, "ca_a", "claim", 57); err != nil {
						t.Fatal(err)
					}
					f.confirmError = rejection.err
				} else if kind == "claim" {
					f.claimError = rejection.err
				} else {
					campaign = 0
					f.benefitError = rejection.err
				}
				task, err := r.RunReward(ctx, "ca_a", kind, campaign)
				expected := "failed"
				if kind == "confirm" {
					expected = "awaiting_confirmation"
				}
				if err == nil || task.Status != expected || task.ErrorCode != "operation_failed" {
					t.Fatalf("definite rejection became unrecoverable: %+v %v", task, err)
				}
				if kind == "confirm" && (task.Claim == nil || task.Claim.RequiresConfirmation == nil || !*task.Claim.RequiresConfirmation) {
					t.Fatal("retryable confirmation lost its claim evidence")
				}
				f.claimError, f.confirmError, f.benefitError = nil, nil, nil
				if _, err := r.RunReward(ctx, "ca_a", kind, campaign); err != nil {
					t.Fatal("definite rejection blocked an explicit retry", err)
				}
				if kind != "confirm" && f.writes.Load() != 2 || kind == "confirm" && f.confirms.Load() != 2 {
					t.Fatal("explicit retry did not send exactly one new request")
				}
			})
		}
	}
}

func TestCodeArtsRewardUnclassifiedSendFailureStaysUnknown(t *testing.T) {
	r, f := rightsRuntime(t)
	f.claimError = errors.New("unclassified write failure")
	if task, err := r.RunReward(context.Background(), "ca_a", "claim", 57); err == nil || task.Status != "unknown" {
		t.Fatal("unclassified send failure was treated as a definite rejection", err)
	}
	if _, err := r.RunReward(context.Background(), "ca_a", "claim", 57); !errors.Is(err, ErrEntitlements) || f.writes.Load() != 1 {
		t.Fatal("uncertain write was replayed", err)
	}
}

func disableAutomaticRights(ctx context.Context, r *Runtime, control string) error {
	if control == "account" {
		disabled := false
		return r.Update(ctx, "ca_a", Patch{Enabled: &disabled})
	}
	settings := EntitlementSettings{Enabled: true, AutoClaim: true, IntervalSeconds: 60}
	if control == "collection" {
		settings.Enabled = false
	} else {
		settings.AutoClaim = false
	}
	return r.ConfigureEntitlements(ctx, "ca_a", settings)
}

func enableAutomaticRights(t *testing.T, r *Runtime) {
	t.Helper()
	if err := r.ConfigureEntitlements(context.Background(), "ca_a", EntitlementSettings{Enabled: true, AutoClaim: true, IntervalSeconds: 60}); err != nil {
		t.Fatal(err)
	}
}

func TestCodeArtsPeriodicRightsRecheckAfterOwnerAdmission(t *testing.T) {
	for _, control := range []string{"account", "collection"} {
		t.Run(control, func(t *testing.T) {
			r, f := rightsRuntime(t)
			enableAutomaticRights(t, r)
			r.opts.ModelRefreshAdmission = func() (func(), bool) {
				if err := disableAutomaticRights(context.Background(), r, control); err != nil {
					t.Fatal(err)
				}
				return func() {}, true
			}
			if err := r.RefreshDueEntitlements(context.Background()); err != nil || f.reads.Load() != 0 || f.writes.Load() != 0 || f.confirms.Load() != 0 {
				t.Fatal("old scheduling snapshot bypassed the disabled state", err)
			}
		})
	}
}

func TestCodeArtsPeriodicRightsRecheckBeforeCollectionCalls(t *testing.T) {
	for _, stage := range []string{"protocol_setup", "after_snapshot"} {
		t.Run(stage, func(t *testing.T) {
			r, f := rightsRuntime(t)
			enableAutomaticRights(t, r)
			disable := func() {
				if err := disableAutomaticRights(context.Background(), r, "collection"); err != nil {
					t.Fatal(err)
				}
			}
			expectedReads := int32(0)
			if stage == "protocol_setup" {
				r.opts.ProtocolFactory = func(_ context.Context, _, purpose string) (Protocol, error) {
					if purpose == "entitlements" {
						disable()
					}
					return f, nil
				}
			} else {
				f.afterSnapshot = disable
				expectedReads = 1
			}
			if err := r.RefreshDueEntitlements(context.Background()); err != nil || f.reads.Load() != expectedReads || f.writes.Load() != 0 || f.confirms.Load() != 0 {
				t.Fatal("disabled collection started another upstream call", err)
			}
		})
	}
}

func TestCodeArtsPeriodicClaimRechecksSettingsAfterBlockedPreflight(t *testing.T) {
	for _, control := range []string{"account", "collection", "auto_claim"} {
		t.Run(control, func(t *testing.T) {
			r, f := rightsRuntime(t)
			enableAutomaticRights(t, r)
			entered, resume := make(chan struct{}), make(chan struct{})
			var lists atomic.Int32
			f.beforeList = func() {
				if lists.Add(1) == 2 {
					close(entered)
					<-resume
				}
			}
			done := make(chan error, 1)
			go func() { done <- r.RefreshDueEntitlements(context.Background()) }()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				close(resume)
				t.Fatal("claim preflight was not reached")
			}
			err := disableAutomaticRights(context.Background(), r, control)
			close(resume)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil || f.writes.Load() != 0 || f.confirms.Load() != 0 {
					t.Fatal("claim was sent after settings changed during preflight", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("periodic rights task did not finish")
			}
			state, err := r.Entitlements(context.Background(), "ca_a")
			if err != nil || state.Status == "running" || len(state.Tasks) != 0 {
				t.Fatal("cancelled automatic claim left a task or replay guard", err)
			}
		})
	}
}

func TestCodeArtsPeriodicConfirmationRechecksCurrentSettings(t *testing.T) {
	for _, control := range []string{"account", "collection", "auto_claim"} {
		for _, stage := range []string{"after_claim", "confirm_protocol_setup"} {
			t.Run(control+"/"+stage, func(t *testing.T) {
				r, f := rightsRuntime(t)
				enableAutomaticRights(t, r)
				f.needConfirm = true
				disable := func() {
					if err := disableAutomaticRights(context.Background(), r, control); err != nil {
						t.Fatal(err)
					}
				}
				if stage == "after_claim" {
					f.afterClaim = disable
				} else {
					var setups atomic.Int32
					r.opts.ProtocolFactory = func(_ context.Context, _, purpose string) (Protocol, error) {
						if purpose == "entitlements" && setups.Add(1) == 3 {
							disable()
						}
						return f, nil
					}
				}
				if err := r.RefreshDueEntitlements(context.Background()); err != nil || f.writes.Load() != 1 || f.confirms.Load() != 0 {
					t.Fatal("automatic confirmation ignored current settings", err)
				}
				state, err := r.Entitlements(context.Background(), "ca_a")
				if err != nil || state.Tasks["claim/57"].Status != "awaiting_confirmation" {
					t.Fatal("stopping automation lost the outstanding confirmation", err)
				}
			})
		}
	}
}

func TestCodeArtsManualRightsRemainExplicitWhenAutomationAndAccountDisabled(t *testing.T) {
	r, f := rightsRuntime(t)
	ctx := context.Background()
	if err := r.ConfigureEntitlements(ctx, "ca_a", EntitlementSettings{IntervalSeconds: 60}); err != nil {
		t.Fatal(err)
	}
	disabled := false
	if err := r.Update(ctx, "ca_a", Patch{Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RefreshEntitlements(ctx, "ca_a"); err != nil || f.reads.Load() != 2 {
		t.Fatal("manual collection inherited automatic admission restrictions", err)
	}
	if _, err := r.RunReward(ctx, "ca_a", "claim", 57); err != nil || f.writes.Load() != 1 {
		t.Fatal("manual claim inherited automatic admission restrictions", err)
	}
}
