package codeartsruntime

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"workbuddy2api/internal/providers/codearts"
)

func completeInheritedLogin(t *testing.T, r *Runtime, metadata bool, sourceRef string) LoginResult {
	t.Helper()
	if !metadata {
		return completeRecoveryLogin(t, r)
	}
	ctx := context.Background()
	stub, err := r.StageMetadata(ctx, "new imported metadata", nil, sourceRef)
	if err != nil {
		t.Fatal(err)
	}
	login, err := r.BeginMetadataLogin(ctx, stub.ID, "http://127.0.0.1:18686/oauth/callback")
	if err != nil {
		t.Fatal(err)
	}
	result, err := r.CompleteLogin(ctx, login.SessionID, "synthetic callback", "", nil)
	if err != nil || result.AccountID != stub.ID {
		t.Fatalf("metadata authorization=%s err=%v", result.AccountID, err)
	}
	return result
}

func TestDeletedIdentityOAuthInheritsRewardGuards(t *testing.T) {
	for _, metadata := range []bool{false, true} {
		for _, operation := range []string{"claim", "benefit", "cooldown"} {
			name := operation
			if metadata {
				name += "_metadata"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				r, f := rightsRuntime(t)
				f.subject = codearts.VerifiedSubject{Subject: "ca_a", Tenant: "tenant", Scope: "authority"}
				kind, campaign := "claim", int64(57)
				if operation == "benefit" {
					kind, campaign = "benefit", 0
					f.benefitError = &codearts.Error{Kind: codearts.KindTransport, UnknownResult: true}
				} else if operation == "claim" {
					f.failWrite = true
				}
				task, err := r.RunReward(ctx, "ca_a", kind, campaign)
				if operation == "cooldown" && (err != nil || task.Status != "claimed") || operation != "cooldown" && (err == nil || task.Status != "unknown") {
					t.Fatalf("reward fixture status=%s err=%v", task.Status, err)
				}
				if err := r.update(ctx, func(s *runtimeState) error {
					a := s.Accounts["ca_a"]
					a.SourceRef = "ca_old_provenance"
					a.Entitlements.Settings = EntitlementSettings{Enabled: true, AutoClaim: true, IntervalSeconds: 60}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := r.Delete(ctx, "ca_a"); err != nil {
					t.Fatal(err)
				}
				f.failWrite, f.benefitError = false, nil
				result := completeInheritedLogin(t, r, metadata, "ca_new_provenance")
				if result.AccountID == "ca_a" {
					t.Fatal("deleted account ID was resurrected")
				}
				state, err := r.view(ctx)
				if err != nil {
					t.Fatal(err)
				}
				old, current := state.Accounts["ca_a"], state.Accounts[result.AccountID]
				inherited := current.Entitlements.Tasks[rewardKey(kind, campaign)]
				if old.DeletedAt == nil || old.SourceRef != "ca_old_provenance" || old.EntitlementSuccessorID != current.ID || inherited.Status != task.Status || !inherited.NextClaimNotBefore.Equal(task.NextClaimNotBefore) {
					t.Fatal("verified identity registration discarded a guard or tombstone lineage")
				}
				if current.Enabled || current.Entitlements.Settings.Enabled || current.Entitlements.Settings.AutoClaim {
					t.Fatal("new identity inherited enablement or reward automation")
				}
				if _, err := r.StageMetadata(ctx, "old", nil, "ca_old_provenance"); !errors.Is(err, ErrDuplicate) {
					t.Fatal("guard inheritance freed deleted source provenance")
				}
				if _, err := r.RunReward(ctx, current.ID, kind, campaign); !errors.Is(err, ErrEntitlements) || f.writes.Load() != 1 {
					t.Fatalf("delete and %s registration bypassed %s guard: %v", name, operation, err)
				}
			})
		}
	}
}

func TestDeletedIdentityActiveSendBlocksEveryOAuthCreationPath(t *testing.T) {
	for _, metadata := range []bool{false, true} {
		name := "oauth"
		if metadata {
			name = "metadata"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			r, f := rightsRuntime(t)
			f.subject = codearts.VerifiedSubject{Subject: "ca_a", Tenant: "tenant", Scope: "authority"}
			if err := r.update(ctx, func(s *runtimeState) error {
				s.Accounts["ca_a"].EntitlementTask = &entitlementIntent{AttemptID: "still-sending", Kind: "benefit", Phase: "sending", Deadline: f.now.Add(time.Minute)}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := r.Delete(ctx, "ca_a"); err != nil {
				t.Fatal(err)
			}
			var login Login
			var err error
			var stub Account
			if metadata {
				stub, err = r.StageMetadata(ctx, "staged successor", nil, "ca_new_source")
				if err == nil {
					login, err = r.BeginMetadataLogin(ctx, stub.ID, "http://127.0.0.1:18686/oauth/callback")
				}
			} else {
				login, err = r.BeginLogin(ctx, "http://127.0.0.1:18686/oauth/callback")
			}
			if err != nil {
				t.Fatal(err)
			}
			before, err := r.opts.Authority.View(ctx, stateKey)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.CompleteLogin(ctx, login.SessionID, "synthetic callback", "", nil); !errors.Is(err, ErrBusy) {
				t.Fatalf("active deleted sender was bypassed: %v", err)
			}
			after, err := r.opts.Authority.View(ctx, stateKey)
			if err != nil || string(before) != string(after) {
				t.Fatal("rejected registration modified the intent, lineage or account publication")
			}
			f.now = f.now.Add(2 * time.Minute)
			var result LoginResult
			if metadata {
				login, err = r.BeginMetadataLogin(ctx, stub.ID, "http://127.0.0.1:18686/oauth/callback")
				if err == nil {
					result, err = r.CompleteLogin(ctx, login.SessionID, "fresh synthetic callback", "", nil)
				}
				if err != nil {
					t.Fatal(err)
				}
			} else {
				result = completeRecoveryLogin(t, r)
			}
			state, err := r.view(ctx)
			if err != nil || state.Accounts["ca_a"].EntitlementTask != nil || state.Accounts["ca_a"].EntitlementSuccessorID != result.AccountID || state.Accounts[result.AccountID].Entitlements.Tasks["benefit/0"].Status != "unknown" {
				t.Fatal("expired sender was not atomically inherited as unknown")
			}
			if _, err := r.RunReward(ctx, result.AccountID, "benefit", 0); !errors.Is(err, ErrEntitlements) || f.writes.Load() != 0 {
				t.Fatal("expired deleted benefit sender was replayed")
			}
		})
	}
}

func TestInheritedGuardPositiveConfirmationDoesNotResurrectAncestorUnknown(t *testing.T) {
	ctx := context.Background()
	r, f := rightsRuntime(t)
	f.subject = codearts.VerifiedSubject{Subject: "ca_a", Tenant: "tenant", Scope: "authority"}
	f.failWrite = true
	if _, err := r.RunReward(ctx, "ca_a", "claim", 57); err == nil {
		t.Fatal("fixture must produce an uncertain claim")
	}
	if err := r.Delete(ctx, "ca_a"); err != nil {
		t.Fatal(err)
	}
	f.failWrite = false
	first := completeRecoveryLogin(t, r)
	f.activityStatus = "CONFIRMED"
	state, err := r.RefreshEntitlements(ctx, first.AccountID)
	if err != nil || state.Tasks["claim/57"].Status != "claimed" {
		t.Fatal("explicit confirmation did not resolve the inherited unknown")
	}
	confirmedUntil := state.Tasks["claim/57"].NextClaimNotBefore
	if reauth := completeRecoveryLogin(t, r); reauth.AccountID != first.AccountID {
		t.Fatal("existing successor was unexpectedly replaced")
	}
	if err := r.Delete(ctx, first.AccountID); err != nil {
		t.Fatal(err)
	}
	second := completeInheritedLogin(t, r, true, "ca_chain_import")
	all, err := r.view(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if all.Accounts["ca_a"].Entitlements.Tasks["claim/57"].Status != "unknown" || all.Accounts["ca_a"].EntitlementSuccessorID != first.AccountID || all.Accounts[first.AccountID].EntitlementSuccessorID != second.AccountID {
		t.Fatal("fixture did not retain the immutable ancestor and successor chain")
	}
	resolved := all.Accounts[second.AccountID].Entitlements.Tasks["claim/57"]
	if resolved.Status != "claimed" || !resolved.NextClaimNotBefore.Equal(confirmedUntil) {
		t.Fatal("ancestor unknown was reimported after positive confirmation")
	}
	f.now = f.now.Add(25 * time.Hour)
	f.credential = testCredential(f.now)
	f.activityStatus = ""
	if _, err := r.RunReward(ctx, second.AccountID, "claim", 57); err != nil || f.writes.Load() != 2 {
		t.Fatalf("resolved inherited guard remained permanently blocked after cooldown: %v", err)
	}
}

func TestMultipleDeletedIdentityLedgersMergeConservativelyAndOnce(t *testing.T) {
	ctx := context.Background()
	r, f := rightsRuntime(t)
	f.subject = codearts.VerifiedSubject{Subject: "ca_a", Tenant: "tenant", Scope: "authority"}
	seedAccount(t, r, f.fakeProtocol, "ca_b", false)
	required := true
	if err := r.update(ctx, func(s *runtimeState) error {
		a, b := s.Accounts["ca_a"], s.Accounts["ca_b"]
		b.Subject = a.Subject
		a.Entitlements.Tasks = map[string]RewardTask{"claim/57": {Kind: "confirm", CampaignID: 57, Status: "unknown", AttemptID: "lost-confirm", Claim: &codearts.ActivityClaim{CampaignID: 57, RequiresConfirmation: &required}}}
		b.Entitlements.Tasks = map[string]RewardTask{
			"claim/57":  {Kind: "claim", CampaignID: 57, Status: "claimed", UpdatedAt: f.now, NextClaimNotBefore: f.now.Add(24 * time.Hour)},
			"benefit/0": {Kind: "benefit", Status: "unknown", UpdatedAt: f.now},
			"claim/58":  {Kind: "claim", CampaignID: 58, Status: "claimed", UpdatedAt: f.now, NextClaimNotBefore: f.now.Add(12 * time.Hour)},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"ca_a", "ca_b"} {
		if err := r.Delete(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	result := completeRecoveryLogin(t, r)
	state, err := r.view(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ledger := state.Accounts[result.AccountID].Entitlements
	if len(ledger.Tasks) != 3 || ledger.Tasks["claim/57"].Kind != "confirm" || ledger.Tasks["claim/57"].Status != "unknown" || !ledger.Tasks["claim/57"].NextClaimNotBefore.Equal(f.now.Add(24*time.Hour)) || ledger.Tasks["benefit/0"].Status != "unknown" || !ledger.Tasks["claim/58"].NextClaimNotBefore.Equal(f.now.Add(12*time.Hour)) {
		t.Fatal("multiple legacy tombstones lost independent guards or weakened a conflicting guard")
	}
	if state.Accounts["ca_a"].EntitlementSuccessorID != result.AccountID || state.Accounts["ca_b"].EntitlementSuccessorID != result.AccountID {
		t.Fatal("not all old ledger owners were consumed in one transaction")
	}
}

func TestHandoffReceiveInheritsLocalDeletedGuardAndFencesActiveSend(t *testing.T) {
	for _, active := range []bool{false, true} {
		name := "unknown"
		if active {
			name = "active-send"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			r, _, _, p := newHandoffTestRuntime(t, "receive-local-inheritance-"+name)
			ticket, err := r.CreateReceiveTicket(ctx, []string{"huawei"}, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			seedAccount(t, r, p, "ca_old_local", false)
			if err := r.update(ctx, func(s *runtimeState) error {
				a := s.Accounts["ca_old_local"]
				a.Subject = p.subject.Subject
				a.Entitlements.Tasks = map[string]RewardTask{"claim/57": {Kind: "claim", CampaignID: 57, Status: "unknown", UpdatedAt: p.now}}
				if active {
					a.EntitlementTask = &entitlementIntent{AttemptID: "inflight", Kind: "benefit", Phase: "sending", Deadline: p.now.Add(time.Minute)}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := r.Delete(ctx, "ca_old_local"); err != nil {
				t.Fatal(err)
			}
			before, err := r.opts.Authority.View(ctx, stateKey)
			if err != nil {
				t.Fatal(err)
			}
			bundle := HandoffBundle{OriginID: tokenDigest("distinct-backend"), SourceAccountID: "ca_remote", SourceGeneration: 1, Subject: p.subject, Label: "incoming", RewardLedgerVersion: 1, RewardLedger: &HandoffRewardLedger{}, Credential: p.credential}
			status, err := r.ReceiveHandoff(ctx, ticket.HandoffID, ticket.Token, bundle, func(context.Context, string, []string) error { return nil })
			if active {
				if !errors.Is(err, ErrBusy) {
					t.Fatalf("receive bypassed active deleted sender: %v", err)
				}
				after, err := r.opts.Authority.View(ctx, stateKey)
				if err != nil || string(before) != string(after) {
					t.Fatal("failed receive published a partial target or transferred lineage")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			state, err := r.view(ctx)
			if err != nil || state.Accounts["ca_old_local"].EntitlementSuccessorID != status.TargetAccountID || state.Accounts[status.TargetAccountID].Entitlements.Tasks["claim/57"].Status != "unknown" {
				t.Fatal("empty source ledger bypassed receiver's local unknown guard")
			}
		})
	}
}

func TestExistingOAuthIdentityAbsorbsUntransferredLegacyTombstone(t *testing.T) {
	ctx := context.Background()
	r, f := rightsRuntime(t)
	f.subject = codearts.VerifiedSubject{Subject: "ca_a", Tenant: "tenant", Scope: "authority"}
	seedAccount(t, r, f.fakeProtocol, "ca_legacy", false)
	if err := r.update(ctx, func(s *runtimeState) error {
		a := s.Accounts["ca_legacy"]
		a.Subject = "ca_a"
		a.Entitlements.Tasks = map[string]RewardTask{"benefit/0": {Kind: "benefit", Status: "unknown", UpdatedAt: f.now}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, "ca_legacy"); err != nil {
		t.Fatal(err)
	}
	if result := completeRecoveryLogin(t, r); result.AccountID != "ca_a" {
		t.Fatal("existing identity was replaced during legacy ledger absorption")
	}
	state, err := r.view(ctx)
	if err != nil || state.Accounts["ca_legacy"].EntitlementSuccessorID != "ca_a" || state.Accounts["ca_a"].Entitlements.Tasks["benefit/0"].Status != "unknown" {
		t.Fatal("existing OAuth branch skipped a legacy tombstone")
	}
}

func TestDeletedIdentityLedgerOverflowRollsBackWholeRegistration(t *testing.T) {
	ctx := context.Background()
	r, f := rightsRuntime(t)
	f.subject = codearts.VerifiedSubject{Subject: "ca_a", Tenant: "tenant", Scope: "authority"}
	seedAccount(t, r, f.fakeProtocol, "ca_b", false)
	if err := r.update(ctx, func(s *runtimeState) error {
		a, b := s.Accounts["ca_a"], s.Accounts["ca_b"]
		b.Subject = a.Subject
		a.Entitlements.Tasks = map[string]RewardTask{}
		for campaign := int64(1); campaign <= 1000; campaign++ {
			a.Entitlements.Tasks[fmt.Sprintf("claim/%d", campaign)] = RewardTask{Kind: "claim", CampaignID: campaign, Status: "unknown", UpdatedAt: f.now}
		}
		b.EntitlementTask = &entitlementIntent{AttemptID: "expired", Kind: "benefit", Phase: "sending", Deadline: f.now.Add(-time.Second)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"ca_a", "ca_b"} {
		if err := r.Delete(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	before, err := r.opts.Authority.View(ctx, stateKey)
	if err != nil {
		t.Fatal(err)
	}
	login, err := r.BeginLogin(ctx, "http://127.0.0.1:18686/oauth/callback")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.CompleteLogin(ctx, login.SessionID, "synthetic callback", "", nil); !errors.Is(err, ErrEntitlements) {
		t.Fatalf("overflow silently discarded a guard: %v", err)
	}
	after, err := r.opts.Authority.View(ctx, stateKey)
	if err != nil || string(before) != string(after) {
		t.Fatal("failed ledger merge changed expired intent, lineage or account publication")
	}
}

func TestFailedHandoffIdentityVerificationDoesNotMoveLocalGuard(t *testing.T) {
	ctx := context.Background()
	r, _, _, p := newHandoffTestRuntime(t, "failed-identity-inheritance")
	ticket, err := r.CreateReceiveTicket(ctx, []string{"huawei"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	seedAccount(t, r, p, "ca_local", false)
	if err := r.update(ctx, func(s *runtimeState) error {
		a := s.Accounts["ca_local"]
		a.Subject = p.subject.Subject
		a.Entitlements.Tasks = map[string]RewardTask{"benefit/0": {Kind: "benefit", Status: "unknown", UpdatedAt: p.now}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, "ca_local"); err != nil {
		t.Fatal(err)
	}
	p.verifyError = errors.New("synthetic identity verification failure")
	bundle := HandoffBundle{OriginID: tokenDigest("unverified-origin"), SourceAccountID: "ca_unverified", SourceGeneration: 1, Subject: p.subject, Label: "unverified", RewardLedgerVersion: 1, RewardLedger: &HandoffRewardLedger{Tasks: map[string]HandoffRewardTask{
		"claim/57": {Kind: "claim", CampaignID: 57, Status: "unknown", UpdatedAt: p.now},
		"claim/58": {Kind: "claim", CampaignID: 58, Status: "claimed", UpdatedAt: p.now, NextClaimNotBefore: p.now.Add(24 * time.Hour)},
	}}, Credential: p.credential}
	if _, err := r.ReceiveHandoff(ctx, ticket.HandoffID, ticket.Token, bundle, func(context.Context, string, []string) error { t.Error("unverified identity bound groups"); return nil }); !errors.Is(err, ErrCredential) {
		t.Fatalf("identity verification fixture failed: %v", err)
	}
	state, err := r.view(ctx)
	if err != nil || state.Accounts["ca_local"].EntitlementSuccessorID != "" {
		t.Fatal("unverified receive moved local reward ownership")
	}
	unverifiedID := state.Handoffs[ticket.HandoffID].TargetAccountID
	if state.Accounts[unverifiedID].CommittedAttempt != "" {
		t.Fatal("failed identity verification published a committed receive")
	}
	digest, err := handoffCredentialDigest(bundle.Credential)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.RevokeReceiveHandoff(ctx, ticket.HandoffID, ticket.Token, HandoffRevocation{OriginID: bundle.OriginID, SourceAccountID: bundle.SourceAccountID, SourceGeneration: 1, CredentialDigest: digest}); err != nil {
		t.Fatal(err)
	}
	p.verifyError = nil
	result := completeRecoveryLogin(t, r)
	state, err = r.view(ctx)
	if err != nil || state.Accounts["ca_local"].EntitlementSuccessorID != result.AccountID || state.Accounts[result.AccountID].Entitlements.Tasks["benefit/0"].Status != "unknown" {
		t.Fatal("failed and revoked receive stranded the local guard before OAuth")
	}
	if len(state.Accounts[result.AccountID].Entitlements.Tasks) != 1 || state.Accounts[unverifiedID].EntitlementSuccessorID != "" {
		t.Fatal("unverified peer ledger polluted the verified OAuth identity")
	}
}

func TestVerifiedReceivedLedgerSurvivesRevocationAndOAuth(t *testing.T) {
	ctx := context.Background()
	r, _, _, p := newHandoffTestRuntime(t, "verified-revoked-ledger")
	ticket, err := r.CreateReceiveTicket(ctx, []string{"huawei"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	bundle := HandoffBundle{OriginID: tokenDigest("verified-origin"), SourceAccountID: "ca_remote", SourceGeneration: 1, Subject: p.subject, Label: "verified", RewardLedgerVersion: 1, RewardLedger: &HandoffRewardLedger{Tasks: map[string]HandoffRewardTask{
		"claim/57":  {Kind: "claim", CampaignID: 57, Status: "unknown", UpdatedAt: p.now},
		"benefit/0": {Kind: "benefit", Status: "claimed", UpdatedAt: p.now},
	}}, Credential: p.credential}
	status, err := r.ReceiveHandoff(ctx, ticket.HandoffID, ticket.Token, bundle, func(context.Context, string, []string) error { return nil })
	if err != nil || status.Phase != "received_pending" {
		t.Fatalf("verified receive fixture failed: %v", err)
	}
	state, err := r.view(ctx)
	if err != nil || state.Accounts[status.TargetAccountID].CommittedAttempt == "" {
		t.Fatal("verified receive did not publish its credential commit")
	}
	digest, err := handoffCredentialDigest(bundle.Credential)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.RevokeReceiveHandoff(ctx, ticket.HandoffID, ticket.Token, HandoffRevocation{OriginID: bundle.OriginID, SourceAccountID: bundle.SourceAccountID, SourceGeneration: 1, CredentialDigest: digest}); err != nil {
		t.Fatal(err)
	}
	result := completeRecoveryLogin(t, r)
	state, err = r.view(ctx)
	if err != nil || state.Accounts[status.TargetAccountID].EntitlementSuccessorID != result.AccountID || state.Accounts[result.AccountID].Entitlements.Tasks["claim/57"].Status != "unknown" || state.Accounts[result.AccountID].Entitlements.Tasks["benefit/0"].Status != "claimed" {
		t.Fatal("revocation dropped a verified receiver's reward guards")
	}
}

func TestCompletedHandoffOAuthInstallFailureStillTransfersVerifiedLedger(t *testing.T) {
	ctx := context.Background()
	source, target, _, _, ticket, peer := handoffTestPair(t)
	if err := source.update(ctx, func(s *runtimeState) error {
		s.Accounts["ca_source"].Entitlements.Tasks = map[string]RewardTask{"benefit/0": {Kind: "benefit", Status: "unknown"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	status, err := source.TransferAccount(ctx, "ca_source", destinationFor(ticket), peer)
	if err != nil || status.Phase != "complete" {
		t.Fatalf("completed handoff fixture failed: %v", err)
	}
	store := target.opts.Secrets.(*handoffTestSecrets)
	store.mu.Lock()
	store.saveAfterError = true
	store.mu.Unlock()
	login, err := target.BeginLogin(ctx, "http://127.0.0.1:18686/oauth/callback")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := target.CompleteLogin(ctx, login.SessionID, "synthetic failed install", "", nil); !errors.Is(err, ErrCredential) {
		t.Fatalf("OAuth install did not exercise secure-store failure: %v", err)
	}
	state, err := target.view(ctx)
	if err != nil {
		t.Fatal(err)
	}
	old := state.Accounts[status.TargetAccountID]
	if old.CommittedAttempt != "" || old.Handoff == nil || old.Handoff.Phase != "complete" || old.State != "credential_error" {
		t.Fatal("fixture did not retain verified handoff lineage after failed OAuth install")
	}
	store.mu.Lock()
	store.saveAfterError = false
	store.mu.Unlock()
	if err := target.Delete(ctx, status.TargetAccountID); err != nil {
		t.Fatal(err)
	}
	result := completeRecoveryLogin(t, target)
	state, err = target.view(ctx)
	if err != nil || state.Accounts[status.TargetAccountID].EntitlementSuccessorID != result.AccountID || state.Accounts[result.AccountID].Entitlements.Tasks["benefit/0"].Status != "unknown" {
		t.Fatal("empty commit after OAuth failure discarded a previously verified handoff ledger")
	}
}
