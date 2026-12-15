package codeartsruntime

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"workbuddy2api/internal/providers/codearts"
)

func completeRecoveryLogin(t *testing.T, r *Runtime) LoginResult {
	t.Helper()
	ctx := context.Background()
	login, err := r.BeginLogin(ctx, "http://127.0.0.1:18686/oauth/callback")
	if err != nil {
		t.Fatal(err)
	}
	result, err := r.CompleteLogin(ctx, login.SessionID, "synthetic callback", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestOAuthReauthorizationPreservesUnknownRewardGuard(t *testing.T) {
	r, f := rightsRuntime(t)
	ctx := context.Background()
	f.subject = codearts.VerifiedSubject{Subject: "ca_a", Tenant: "tenant", Scope: "authority"}
	settings := EntitlementSettings{Enabled: true, AutoClaim: true, IntervalSeconds: 60}
	if err := r.ConfigureEntitlements(ctx, "ca_a", settings); err != nil {
		t.Fatal(err)
	}
	f.failWrite = true
	if task, err := r.RunReward(ctx, "ca_a", "claim", 57); err == nil || task.Status != "unknown" {
		t.Fatalf("unknown claim fixture failed: task=%s err=%v", task.Status, err)
	}
	f.failWrite = false
	if result := completeRecoveryLogin(t, r); result.AccountID != "ca_a" {
		t.Fatal("reauthorization replaced the verified identity")
	}
	state, err := r.Entitlements(ctx, "ca_a")
	if err != nil || state.Tasks["claim/57"].Status != "unknown" || state.LastTask == nil || state.LastTask.Status != "unknown" || state.Settings != settings {
		t.Fatalf("reauthorization erased reward safety state: %v", err)
	}
	if state.Snapshot != nil || state.Activities != nil {
		t.Fatal("credential generation retained stale read snapshots")
	}
	if _, err := r.RefreshEntitlements(ctx, "ca_a"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RunReward(ctx, "ca_a", "claim", 57); !errors.Is(err, ErrEntitlements) || f.writes.Load() != 1 {
		t.Fatal("lagging claimable=true replayed the unknown claim after OAuth")
	}
}

func TestOAuthReauthorizationRecoversExpiredSendingBeforeReplacingCredential(t *testing.T) {
	r, f := rightsRuntime(t)
	ctx := context.Background()
	f.subject = codearts.VerifiedSubject{Subject: "ca_a", Tenant: "tenant", Scope: "authority"}
	required := true
	if err := r.update(ctx, func(s *runtimeState) error {
		a := s.Accounts["ca_a"]
		task := RewardTask{Kind: "claim", CampaignID: 57, Status: "awaiting_confirmation", AttemptID: "original", UpdatedAt: f.now, Claim: &codearts.ActivityClaim{CampaignID: 57, RequiresConfirmation: &required}}
		a.Entitlements.Tasks = map[string]RewardTask{"claim/57": task}
		a.Entitlements.LastTask = &task
		a.EntitlementTask = &entitlementIntent{AttemptID: "lost-confirm", Kind: "confirm", CampaignID: 57, Phase: "sending", Deadline: f.now.Add(-time.Second)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	completeRecoveryLogin(t, r)
	state, err := r.view(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a := state.Accounts["ca_a"]
	task := a.Entitlements.Tasks["claim/57"]
	if a.EntitlementTask != nil || task.Kind != "confirm" || task.Status != "unknown" || task.AttemptID != "lost-confirm" || task.Claim == nil || task.Claim.RequiresConfirmation == nil || !*task.Claim.RequiresConfirmation {
		t.Fatal("reauthorization cleared a sending confirmation without a durable guard")
	}
	if f.writes.Load() != 0 || f.confirms.Load() != 0 {
		t.Fatal("credential recovery invoked an entitlement write")
	}
}

func TestDeletedUncertainRefreshCleanupAllowsFirstHandoff(t *testing.T) {
	ctx := context.Background()
	authority, secrets, protocol := fixtures()
	r := testRuntime(t, authority, secrets, protocol)
	const id = "ca_deleted_uncertain"
	seedAccount(t, r, protocol, id, true)
	protocol.refresh = func(context.Context, codearts.Credential) (codearts.Credential, error) {
		return codearts.Credential{}, &codearts.Error{Kind: codearts.KindTransport, UnknownResult: true}
	}
	if _, err := r.credentials(ctx, id); err != nil {
		t.Fatal(err)
	}
	before, err := r.view(ctx)
	if err != nil || before.Accounts[id].Refresh == nil || before.Accounts[id].State != "refresh_uncertain" {
		t.Fatal("fixture did not enter uncertain refresh through the refresh path")
	}
	if err := r.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	secrets.mu.Lock()
	remaining := len(secrets.values)
	secrets.mu.Unlock()
	if remaining != 0 {
		t.Fatal("deletion did not finish credential cleanup")
	}
	if _, err := r.CreateReceiveTicket(ctx, []string{"huawei"}, time.Minute); err != nil {
		t.Fatalf("cleaned terminal tombstone blocked first handoff: %v", err)
	}
}

func TestLegacyDeletedInstallRequiresCleanupRetryAndFencesLiveWork(t *testing.T) {
	for _, active := range []string{"none", "install", "refresh", "model", "rights-check", "rights-send"} {
		t.Run(active, func(t *testing.T) {
			ctx := context.Background()
			r, _, secrets, p := newHandoffTestRuntime(t, "legacy-cleanup-"+active)
			seedAccount(t, r, p, "ca_source", false)
			if err := r.update(ctx, func(s *runtimeState) error {
				a := s.Accounts["ca_source"]
				deleted := p.now.Add(-time.Minute)
				a.DeletedAt, a.Enabled, a.State = &deleted, false, "deleted"
				a.InstallAttempt = "legacy-install"
				rememberSecret(a, a.CredentialRef)
				a.CredentialRef = credentialRef(a.ID, a.InstallAttempt)
				a.InstallDeadline = p.now.Add(-time.Second)
				switch active {
				case "install":
					a.InstallDeadline = p.now.Add(time.Minute)
				case "refresh":
					a.Refresh = &refreshIntent{AttemptID: "active", Phase: "pending", Deadline: p.now.Add(time.Minute)}
				case "model":
					a.ModelTask = &modelDiscoveryIntent{AttemptID: "active", Deadline: p.now.Add(time.Minute)}
				case "rights-check", "rights-send":
					phase := "checking"
					if active == "rights-send" {
						phase = "sending"
					}
					a.EntitlementTask = &entitlementIntent{AttemptID: "active", Kind: "claim", CampaignID: 57, Phase: phase, Deadline: p.now.Add(time.Minute)}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := r.CreateReceiveTicket(ctx, []string{"huawei"}, time.Minute); !errors.Is(err, ErrBusy) {
				t.Fatalf("unproved legacy cleanup was skipped: %v", err)
			}
			secrets.failDelete.Store(true)
			if err := r.Delete(ctx, "ca_source"); !errors.Is(err, ErrCredential) {
				t.Fatalf("injected cleanup error was lost: %v", err)
			}
			state, err := r.view(ctx)
			if err != nil || state.Accounts["ca_source"].CredentialCleanupComplete {
				t.Fatal("failed cleanup was published as complete")
			}
			secrets.failDelete.Store(false)
			if err := r.Delete(ctx, "ca_source"); err != nil {
				t.Fatal(err)
			}
			state, err = r.view(ctx)
			if err != nil || !state.Accounts["ca_source"].CredentialCleanupComplete {
				t.Fatal("retry did not durably prove credential cleanup")
			}
			_, err = r.CreateReceiveTicket(ctx, []string{"huawei"}, time.Minute)
			if active == "none" && err != nil {
				t.Fatalf("completed legacy cleanup still blocked handoff: %v", err)
			}
			if active != "none" && !errors.Is(err, ErrBusy) {
				t.Fatalf("live %s work was ignored after cleanup: %v", active, err)
			}
		})
	}
}

func fillRuntimeAccountCapacity(t *testing.T, r *Runtime, now time.Time) {
	t.Helper()
	if err := r.update(context.Background(), func(state *runtimeState) error {
		for len(state.Accounts) < maxRuntimeAccounts {
			id := fmt.Sprintf("ca_capacity_%05d", len(state.Accounts))
			deleted := now
			state.Accounts[id] = &accountRecord{Account: Account{ID: id, Provider: "codearts", Subject: id, Tenant: "synthetic-tenant", Scope: "synthetic-scope", CredentialRef: legacyCredentialRef(id), State: "deleted", Generation: 1, Models: []string{}, ManualModels: []string{}, CreatedAt: now, DeletedAt: &deleted}}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAccountCapacityRejectsWithoutPoisoningAuthority(t *testing.T) {
	for _, path := range []string{"oauth", "handoff-receive", "metadata"} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			r, _, secrets, p := newHandoffTestRuntime(t, "capacity-"+path)
			ticket, err := r.CreateReceiveTicket(ctx, []string{"huawei"}, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			fillRuntimeAccountCapacity(t, r, p.now)
			var operationError error
			switch path {
			case "oauth":
				login, err := r.BeginLogin(ctx, "http://127.0.0.1:18686/oauth/callback")
				if err != nil {
					t.Fatal(err)
				}
				_, operationError = r.CompleteLogin(ctx, login.SessionID, "synthetic callback", "capacity", nil)
			case "handoff-receive":
				bundle := HandoffBundle{OriginID: tokenDigest("distinct-origin"), SourceAccountID: "ca_incoming", SourceGeneration: 1, Subject: p.subject, Label: "capacity", RewardLedger: &HandoffRewardLedger{}, RewardLedgerVersion: 1, Credential: p.credential}
				_, operationError = r.ReceiveHandoff(ctx, ticket.HandoffID, ticket.Token, bundle, func(context.Context, string, []string) error { return nil })
			case "metadata":
				_, operationError = r.StageMetadata(ctx, "capacity", nil, "ca_incoming")
			}
			if !errors.Is(operationError, ErrUnavailable) {
				t.Fatalf("new account was not refused at capacity: %v", operationError)
			}
			state, err := r.view(ctx)
			if err != nil || len(state.Accounts) != maxRuntimeAccounts {
				t.Fatalf("rejected %s poisoned authority: %v", path, err)
			}
			secrets.mu.Lock()
			remaining := len(secrets.values)
			secrets.mu.Unlock()
			if remaining != 0 || state.Handoffs[ticket.HandoffID].Phase != "waiting" {
				t.Fatal("capacity rejection wrote credentials or changed ticket state")
			}
		})
	}
}

func TestExistingIdentityCanReauthorizeAtAccountCapacity(t *testing.T) {
	r, _, _, p := newHandoffTestRuntime(t, "full-existing")
	seedAccount(t, r, p, "ca_source", false)
	fillRuntimeAccountCapacity(t, r, p.now)
	if result := completeRecoveryLogin(t, r); result.AccountID != "ca_source" {
		t.Fatal("full capacity blocked the existing identity's recovery")
	}
	state, err := r.view(context.Background())
	if err != nil || len(state.Accounts) != maxRuntimeAccounts {
		t.Fatalf("existing identity recovery changed capacity: %v", err)
	}
}

func TestStagedMetadataCanAuthorizeAtAccountCapacity(t *testing.T) {
	r, _, _, p := newHandoffTestRuntime(t, "full-staged")
	ctx := context.Background()
	stub, err := r.StageMetadata(ctx, "staged", []string{"manual"}, "ca_import_origin")
	if err != nil {
		t.Fatal(err)
	}
	fillRuntimeAccountCapacity(t, r, p.now)
	login, err := r.BeginMetadataLogin(ctx, stub.ID, "http://127.0.0.1:18686/oauth/callback")
	if err != nil {
		t.Fatal(err)
	}
	result, err := r.CompleteLogin(ctx, login.SessionID, "synthetic callback", "", nil)
	if err != nil || result.AccountID != stub.ID {
		t.Fatalf("full capacity blocked staged identity authorization: %v", err)
	}
	state, err := r.view(ctx)
	if err != nil || len(state.Accounts) != maxRuntimeAccounts || state.Accounts[stub.ID].Subject != p.subject.Subject {
		t.Fatal("staged identity authorization changed capacity or lost verified identity")
	}
}
