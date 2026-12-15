package codeartsruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/providers/codearts"
)

func TestHandoffPreservesRewardLedgerAndDisablesAutomation(t *testing.T) {
	ctx := context.Background()
	source, target, _, p, ticket, peer := handoffTestPair(t)
	required := true
	amount := 42.0
	if err := source.update(ctx, func(s *runtimeState) error {
		a := s.Accounts["ca_source"]
		task := RewardTask{Kind: "claim", CampaignID: 58, Status: "awaiting_confirmation", AttemptID: "old-attempt", UpdatedAt: p.now, Claim: &codearts.ActivityClaim{CampaignID: 58, Status: "untrusted upstream free text", Amount: &amount, RequiresConfirmation: &required}}
		a.Entitlements = EntitlementState{Status: "ready", Settings: EntitlementSettings{Enabled: true, AutoClaim: true, IntervalSeconds: 60}, Tasks: map[string]RewardTask{
			"claim/57":  {Kind: "claim", CampaignID: 57, Status: "unknown", AttemptID: "uncertain", UpdatedAt: p.now},
			"claim/58":  task,
			"claim/59":  {Kind: "confirm", CampaignID: 59, Status: "claimed", AttemptID: "confirmed", UpdatedAt: p.now, NextClaimNotBefore: p.now.Add(24 * time.Hour)},
			"benefit/0": {Kind: "benefit", Status: "claimed", AttemptID: "benefit", UpdatedAt: p.now},
		}, LastTask: &task, Snapshot: &codearts.AccountSnapshot{Source: "do not transfer cached upstream text"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	status, err := source.TransferAccount(ctx, "ca_source", destinationFor(ticket), peer)
	if err != nil || status.Phase != "complete" || status.RewardLedgerVersion != 1 {
		t.Fatalf("handoff did not complete with ledger support: %v", err)
	}
	state, err := target.Entitlements(ctx, status.TargetAccountID)
	if err != nil || len(state.Tasks) != 4 || state.Tasks["claim/57"].Status != "unknown" || state.Tasks["claim/59"].Status != "claimed" || !state.Tasks["claim/59"].NextClaimNotBefore.Equal(p.now.Add(24*time.Hour)) || state.Tasks["benefit/0"].Status != "claimed" {
		t.Fatalf("handoff lost durable reward guards: %v", err)
	}
	if state.Settings.Enabled || state.Settings.AutoClaim || state.Snapshot != nil || state.Activities != nil {
		t.Fatal("receiver inherited automation or stale read snapshots")
	}
	claim := state.Tasks["claim/58"].Claim
	if claim == nil || claim.RequiresConfirmation == nil || !*claim.RequiresConfirmation || claim.Amount != nil || claim.Status != "" || state.LastTask == nil || state.LastTask.AttemptID != "handoff" {
		t.Fatal("confirmation guard was lost or non-whitelisted upstream data was persisted")
	}
	for _, operation := range []struct {
		kind string
		id   int64
	}{{"claim", 57}, {"claim", 58}, {"claim", 59}, {"benefit", 0}} {
		if _, err := target.RunReward(ctx, status.TargetAccountID, operation.kind, operation.id); !errors.Is(err, ErrEntitlements) {
			t.Fatalf("transferred %s/%d guard allowed a replay: %v", operation.kind, operation.id, err)
		}
	}
}

func TestHandoffConvertsExpiredSendingToDurableUnknown(t *testing.T) {
	ctx := context.Background()
	source, target, _, p, ticket, peer := handoffTestPair(t)
	required := true
	if err := source.update(ctx, func(s *runtimeState) error {
		a := s.Accounts["ca_source"]
		a.Entitlements.Tasks = map[string]RewardTask{"claim/57": {Kind: "claim", CampaignID: 57, Status: "awaiting_confirmation", Claim: &codearts.ActivityClaim{CampaignID: 57, RequiresConfirmation: &required}}}
		a.EntitlementTask = &entitlementIntent{AttemptID: "lost-confirm", Kind: "confirm", CampaignID: 57, Phase: "sending", Deadline: p.now.Add(-time.Second)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	status, err := source.TransferAccount(ctx, "ca_source", destinationFor(ticket), peer)
	if err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []struct {
		r  *Runtime
		id string
	}{{source, "ca_source"}, {target, status.TargetAccountID}} {
		state, err := endpoint.r.view(ctx)
		if err != nil {
			t.Fatal(err)
		}
		a := state.Accounts[endpoint.id]
		task := a.Entitlements.Tasks["claim/57"]
		if a.EntitlementTask != nil || task.Kind != "confirm" || task.Status != "unknown" || task.Claim == nil || task.Claim.RequiresConfirmation == nil || !*task.Claim.RequiresConfirmation {
			t.Fatal("handoff discarded an uncertain confirmation attempt")
		}
	}
}

type legacyLedgerPeer struct{ *localHandoffPeer }

func (p *legacyLedgerPeer) Status(ctx context.Context, id, token string) (HandoffStatus, error) {
	status, err := p.localHandoffPeer.Status(ctx, id, token)
	status.RewardLedgerVersion = 0
	return status, err
}

func TestHandoffRejectsPeerWithoutLedgerCapabilityBeforePausing(t *testing.T) {
	source, _, _, _, ticket, peer := handoffTestPair(t)
	if _, err := source.TransferAccount(context.Background(), "ca_source", destinationFor(ticket), &legacyLedgerPeer{peer}); !errors.Is(err, ErrHandoffTicket) {
		t.Fatalf("legacy peer without ledger support was accepted: %v", err)
	}
	state, err := source.view(context.Background())
	if err != nil || !state.Accounts["ca_source"].Enabled || state.Accounts["ca_source"].Handoff != nil || len(state.Handoffs) != 0 {
		t.Fatal("capability failure paused the source or published a handoff")
	}
}

func TestReceiveHandoffRejectsInvalidRewardLedgerWithoutSideEffects(t *testing.T) {
	cases := []struct {
		name string
		edit func(*HandoffBundle)
		err  error
	}{
		{"missing-version", func(b *HandoffBundle) { b.RewardLedgerVersion = 0 }, ErrHandoffTicket},
		{"unknown-version", func(b *HandoffBundle) { b.RewardLedgerVersion = 2 }, ErrHandoffTicket},
		{"missing-ledger", func(b *HandoffBundle) { b.RewardLedger = nil }, ErrEntitlements},
		{"invalid-kind", func(b *HandoffBundle) {
			b.RewardLedger.Tasks["claim/57"] = HandoffRewardTask{Kind: "sensitive raw text", CampaignID: 57, Status: "unknown"}
		}, ErrEntitlements},
		{"invalid-status", func(b *HandoffBundle) {
			b.RewardLedger.Tasks["claim/57"] = HandoffRewardTask{Kind: "claim", CampaignID: 57, Status: "untrusted raw response"}
		}, ErrEntitlements},
		{"invalid-key", func(b *HandoffBundle) {
			b.RewardLedger.Tasks["wrong/57"] = HandoffRewardTask{Kind: "claim", CampaignID: 57, Status: "unknown"}
		}, ErrEntitlements},
		{"invalid-campaign", func(b *HandoffBundle) {
			b.RewardLedger.Tasks["claim/-1"] = HandoffRewardTask{Kind: "claim", CampaignID: -1, Status: "unknown"}
		}, ErrEntitlements},
		{"missing-confirmation-proof", func(b *HandoffBundle) {
			b.RewardLedger.Tasks["claim/57"] = HandoffRewardTask{Kind: "claim", CampaignID: 57, Status: "awaiting_confirmation"}
		}, ErrEntitlements},
		{"task-limit", func(b *HandoffBundle) {
			for i := int64(1); i <= 1001; i++ {
				b.RewardLedger.Tasks[rewardKey("claim", i)] = HandoffRewardTask{Kind: "claim", CampaignID: i, Status: "unknown"}
			}
		}, ErrEntitlements},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, _, secrets, p := newHandoffTestRuntime(t, "invalid-ledger-"+tc.name)
			ticket, err := r.CreateReceiveTicket(ctx, []string{"huawei"}, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			bundle := HandoffBundle{OriginID: tokenDigest("distinct-origin"), SourceAccountID: "ca_incoming", SourceGeneration: 1, Subject: p.subject, Label: "incoming", RewardLedgerVersion: 1, RewardLedger: &HandoffRewardLedger{Tasks: map[string]HandoffRewardTask{}}, Credential: p.credential}
			tc.edit(&bundle)
			if _, err := r.ReceiveHandoff(ctx, ticket.HandoffID, ticket.Token, bundle, func(context.Context, string, []string) error { t.Error("invalid ledger bound groups"); return nil }); !errors.Is(err, tc.err) {
				t.Fatalf("invalid ledger error=%v want=%v", err, tc.err)
			}
			state, err := r.view(ctx)
			if err != nil || len(state.Accounts) != 0 || state.Handoffs[ticket.HandoffID].Phase != "waiting" {
				t.Fatal("invalid ledger changed authority state")
			}
			secrets.mu.Lock()
			count := len(secrets.values)
			secrets.mu.Unlock()
			if count != 0 {
				t.Fatal("invalid ledger persisted a credential")
			}
		})
	}
}

func TestHandoffLedgerAcceptsFullBoundAndLegacyLastTaskGuard(t *testing.T) {
	ledger := HandoffRewardLedger{Tasks: map[string]HandoffRewardTask{}}
	for id := int64(1); id <= 1000; id++ {
		ledger.Tasks[rewardKey("claim", id)] = HandoffRewardTask{Kind: "claim", CampaignID: id, Status: "unknown"}
	}
	if state, err := receiveRewardLedger(ledger); err != nil || len(state.Tasks) != 1000 {
		t.Fatalf("valid full ledger was refused: %v", err)
	}
	last := HandoffRewardTask{Kind: "benefit", Status: "claimed"}
	ledger.LastTask = &last
	if _, err := receiveRewardLedger(ledger); !errors.Is(err, ErrEntitlements) {
		t.Fatal("LastTask inserted an unbounded extra guard")
	}
	state, err := receiveRewardLedger(HandoffRewardLedger{LastTask: &last})
	if err != nil || state.Tasks["benefit/0"].Status != "claimed" {
		t.Fatal("legacy LastTask-only guard was discarded")
	}
}

func TestHandoffRecordCapacityRejectsSourceAndTicketWithoutPoisoning(t *testing.T) {
	source, _, _, p, ticket, peer := handoffTestPair(t)
	ctx := context.Background()
	if err := source.update(ctx, func(s *runtimeState) error {
		s.Version = 2
		for i := 0; i < maxRuntimeHandoffs; i++ {
			id := fmt.Sprintf("cah_%040x", i)
			s.Handoffs[id] = &handoffRecord{HandoffStatus: HandoffStatus{HandoffID: id, Role: "target", Phase: "waiting", State: "waiting", Groups: []string{"huawei"}, CreatedAt: p.now, UpdatedAt: p.now, ExpiresAt: p.now.Add(time.Minute), RewardLedgerVersion: 1}, TokenHash: strings.Repeat("a", 64)}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.CreateReceiveTicket(ctx, []string{"huawei"}, time.Minute); !errors.Is(err, ErrBusy) {
		t.Fatalf("ticket exceeded handoff capacity: %v", err)
	}
	if _, err := source.TransferAccount(ctx, "ca_source", destinationFor(ticket), peer); !errors.Is(err, ErrBusy) {
		t.Fatalf("source exceeded handoff capacity: %v", err)
	}
	state, err := source.view(ctx)
	if err != nil || len(state.Handoffs) != maxRuntimeHandoffs || !state.Accounts["ca_source"].Enabled || state.Accounts["ca_source"].Handoff != nil {
		t.Fatalf("capacity rejection poisoned authority or paused source: %v", err)
	}
}

func TestRotateEmptyLegacyTicketAdvertisesLedgerCapability(t *testing.T) {
	r, _, _, _ := newHandoffTestRuntime(t, "legacy-ticket")
	ctx := context.Background()
	ticket, err := r.CreateReceiveTicket(ctx, []string{"huawei"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.update(ctx, func(s *runtimeState) error { s.Handoffs[ticket.HandoffID].RewardLedgerVersion = 0; return nil }); err != nil {
		t.Fatal(err)
	}
	rotated, err := r.RotateReceiveTicket(ctx, ticket.HandoffID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	status, err := r.PeerHandoffStatus(ctx, rotated.HandoffID, rotated.Token)
	if err != nil || status.RewardLedgerVersion != 1 {
		t.Fatal("empty legacy ticket could not be safely upgraded by rotation")
	}
}

func TestLegacyPreparedHandoffCannotFinalizeWithoutRewardLedger(t *testing.T) {
	source, target, _, _, ticket, peer := handoffTestPair(t)
	ctx := context.Background()
	peer.bind = func(context.Context, string, []string) error {
		return errors.New("synthetic interrupted group binding")
	}
	status, err := source.TransferAccount(ctx, "ca_source", destinationFor(ticket), peer)
	if err == nil || status.Phase != "sending" {
		t.Fatal("fixture did not persist an unfinished receiver")
	}
	if err := target.update(ctx, func(s *runtimeState) error { s.Handoffs[ticket.HandoffID].RewardLedgerVersion = 0; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := target.ResumeReceiveHandoff(ctx, ticket.HandoffID, ticket.Token, func(context.Context, string, []string) error {
		t.Error("legacy receiver resumed group binding")
		return nil
	}); !errors.Is(err, ErrHandoffUnknown) {
		t.Fatalf("legacy receive without ledger was resumed: %v", err)
	}
	receiver, err := target.GetHandoff(ctx, ticket.HandoffID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := target.FinalizeReceiveHandoff(ctx, ticket.HandoffID, ticket.Token, HandoffCommit{OriginID: status.OriginID, SourceAccountID: status.SourceAccountID, SourceGeneration: status.SourceGeneration, TargetAccountID: receiver.TargetAccountID, RetirementID: "synthetic-retirement"}, peer.bind); !errors.Is(err, ErrHandoffUnknown) {
		t.Fatalf("legacy receive without ledger was finalized: %v", err)
	}
}
