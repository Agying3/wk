package codeartsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/credentialstore"
)

func pendingReclaimFixture(t *testing.T, phase string) (*Runtime, *Runtime, *handoffTestSecrets, *fakeProtocol, ReceiveTicket, *localHandoffPeer) {
	t.Helper()
	source, target, _, protocol, ticket, peer := handoffTestPair(t)
	if phase == "receiving" {
		authority := target.opts.Authority.(*fakeAuthority)
		authority.failCommit = func(raw json.RawMessage) bool {
			var state runtimeState
			if json.Unmarshal(raw, &state) != nil {
				return true
			}
			h := state.Handoffs[ticket.HandoffID]
			return h != nil && h.Phase == "groups_pending"
		}
	} else {
		peer.bind = func(context.Context, string, []string) error { return ErrAuthority }
	}
	status, err := source.TransferAccount(context.Background(), "ca_source", destinationFor(ticket), peer)
	if err == nil || status.SourceRetired || !status.CanReclaim || status.Phase != "sending" {
		t.Fatal("fixture did not stop with a reclaimable source")
	}
	received, err := target.GetHandoff(context.Background(), ticket.HandoffID)
	if err != nil || received.Phase != phase {
		t.Fatalf("receiver phase=%s err=%v", received.Phase, err)
	}
	target.opts.Authority.(*fakeAuthority).failCommit = nil
	return source, target, target.opts.Secrets.(*handoffTestSecrets), protocol, ticket, peer
}

func revocationFor(t *testing.T, r *Runtime, id string) HandoffRevocation {
	t.Helper()
	status, err := r.GetHandoff(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return HandoffRevocation{OriginID: status.OriginID, SourceAccountID: status.SourceAccountID, SourceGeneration: status.SourceGeneration, CredentialDigest: status.CredentialDigest}
}

func TestHandoffReclaimExpiredPendingReceiver(t *testing.T) {
	for _, phase := range []string{"receiving", "groups_pending"} {
		t.Run(phase, func(t *testing.T) {
			source, target, secrets, protocol, ticket, peer := pendingReclaimFixture(t, phase)
			protocol.now = protocol.now.Add(2 * time.Hour)
			target.opts.Now = func() time.Time { return protocol.now }
			rotated, err := target.RotateReceiveTicket(context.Background(), ticket.HandoffID, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			status, err := source.ReclaimHandoff(context.Background(), ticket.HandoffID, destinationFor(rotated), peer)
			if err != nil || status.Phase != "aborted" || status.State != "aborted" || !status.Revoked || status.SourceRetired || status.CanReclaim {
				t.Fatalf("reclaim phase=%s err=%v", status.Phase, err)
			}
			from, err := source.Get(context.Background(), "ca_source")
			if err != nil || from.Enabled || from.State != "ready" || protocol.refreshes.Load() != 0 {
				t.Fatal("reclaim activated source or consumed a refresh token")
			}
			state, err := source.view(context.Background())
			if err != nil || state.Accounts["ca_source"].Handoff != nil {
				t.Fatal("reclaim did not restore ordinary account administration")
			}
			secrets.mu.Lock()
			remaining := len(secrets.values)
			secrets.mu.Unlock()
			if remaining != 0 {
				t.Fatal("receiver retained a pending secret")
			}
			accounts, err := target.List(context.Background())
			if err != nil || len(accounts) != 0 {
				t.Fatal("revoked receiver remained usable")
			}
			// The old bundle must remain rejected even if it is still fresh and
			// a delayed receiver POST arrives after cleanup.
			fresh := protocol.credential
			fresh.ExpiresAt = protocol.now.Add(time.Hour)
			bundle := HandoffBundle{OriginID: status.OriginID, SourceAccountID: "ca_source", SourceGeneration: status.SourceGeneration, Subject: protocol.subject, Label: "late", ManualModels: []string{"shared-model"}, RewardLedger: &HandoffRewardLedger{}, RewardLedgerVersion: 1, Credential: fresh}
			if _, err := target.ReceiveHandoff(context.Background(), ticket.HandoffID, rotated.Token, bundle, peer.bind); err == nil {
				t.Fatal("late receive crossed the revocation fence")
			}
			if _, err := target.ResumeReceiveHandoff(context.Background(), ticket.HandoffID, rotated.Token, peer.bind); err == nil {
				t.Fatal("late resume crossed the revocation fence")
			}
			commit := HandoffCommit{OriginID: status.OriginID, SourceAccountID: "ca_source", SourceGeneration: status.SourceGeneration, TargetAccountID: status.TargetAccountID, RetirementID: "late-retirement"}
			if _, err := target.FinalizeReceiveHandoff(context.Background(), ticket.HandoffID, rotated.Token, commit, peer.bind); err == nil {
				t.Fatal("late finalize crossed the revocation fence")
			}
			if err := source.SetEnabled(context.Background(), "ca_source", true); err != nil {
				t.Fatal("source administration stayed permanently fenced")
			}
		})
	}
}

func TestHandoffReclaimCleanupFailureAndLostReceipt(t *testing.T) {
	source, target, secrets, protocol, ticket, peer := pendingReclaimFixture(t, "groups_pending")
	secrets.failDelete.Store(true)
	status, err := source.ReclaimHandoff(context.Background(), ticket.HandoffID, destinationFor(ticket), peer)
	if err == nil || !status.CanReclaim || status.SourceRetired || status.Phase != "sending" {
		t.Fatal("source escaped after an uncertain receiver cleanup")
	}
	received, _ := target.GetHandoff(context.Background(), ticket.HandoffID)
	if received.Phase != "revoking" || received.Revoked {
		t.Fatal("failed cleanup produced a revocation receipt")
	}
	if err := source.SetEnabled(context.Background(), "ca_source", true); !errors.Is(err, ErrHandoff) {
		t.Fatal("source activated before receiver cleanup")
	}
	if _, err := source.TransferAccount(context.Background(), "ca_source", destinationFor(ticket), peer); !errors.Is(err, ErrHandoffUnknown) {
		t.Fatal("an in-progress reclaim resumed credential transfer")
	}
	secrets.failDelete.Store(false)
	peer.loseRevoke = true
	status, err = source.ReclaimHandoff(context.Background(), ticket.HandoffID, destinationFor(ticket), peer)
	if err != nil || status.Phase != "aborted" || !status.Revoked || protocol.refreshes.Load() != 0 {
		t.Fatal("lost cleanup acknowledgement did not reconcile safely")
	}
	if _, err := source.ReclaimHandoff(context.Background(), ticket.HandoffID, destinationFor(ticket), peer); err != nil {
		t.Fatal("reclaim completion was not idempotent")
	}
	// An expired capability after a lost acknowledgement can be rotated for
	// this same tombstoned handoff; it never authorizes a new installation.
	protocol.now = protocol.now.Add(2 * time.Hour)
	target.opts.Now = func() time.Time { return protocol.now }
	rotated, err := target.RotateReceiveTicket(context.Background(), ticket.HandoffID, time.Minute)
	if err != nil {
		t.Fatal("revocation receipt could not be recovered after ticket expiry")
	}
	if receipt, err := target.PeerHandoffStatus(context.Background(), ticket.HandoffID, rotated.Token); err != nil || !receipt.Revoked || receipt.Phase != "aborted" {
		t.Fatal("ticket rotation changed the revocation tombstone")
	}
}

func TestHandoffReclaimRejectsRetiredSourceAndMismatchedPublication(t *testing.T) {
	source, _, _, _, ticket, peer := handoffTestPair(t)
	if _, err := source.TransferAccount(context.Background(), "ca_source", destinationFor(ticket), peer); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ReclaimHandoff(context.Background(), ticket.HandoffID, destinationFor(ticket), peer); !errors.Is(err, ErrHandoff) {
		t.Fatal("retired source reclaimed an active receiver")
	}
	source, target, _, _, ticket, peer := pendingReclaimFixture(t, "groups_pending")
	if err := source.update(context.Background(), func(s *runtimeState) error {
		s.Accounts["ca_source"].Generation++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ReclaimHandoff(context.Background(), ticket.HandoffID, destinationFor(ticket), peer); !errors.Is(err, ErrHandoffUnknown) {
		t.Fatal("reclaim ignored a changed source publication")
	}
	if status, _ := target.GetHandoff(context.Background(), ticket.HandoffID); status.Phase != "groups_pending" {
		t.Fatal("mismatched source revoked the receiver")
	}
}

type blockingHandoffSave struct {
	*handoffTestSecrets
	started  chan struct{}
	release  chan struct{}
	finished atomic.Bool
	earlyDel atomic.Bool
}

func (s *blockingHandoffSave) Save(ctx context.Context, ref string, record credentialstore.Record) error {
	close(s.started)
	select {
	case <-s.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	err := s.handoffTestSecrets.Save(ctx, ref, record)
	s.finished.Store(true)
	return err
}

func (s *blockingHandoffSave) Delete(ctx context.Context, ref string) error {
	if !s.finished.Load() {
		s.earlyDel.Store(true)
	}
	return s.handoffTestSecrets.Delete(ctx, ref)
}

func TestHandoffRevocationWaitsForLiveReceiverIO(t *testing.T) {
	target, _, secrets, protocol := newHandoffTestRuntime(t, "live-receiver-backend")
	ticket, err := target.CreateReceiveTicket(context.Background(), []string{"huawei"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	blocked := &blockingHandoffSave{handoffTestSecrets: secrets, started: make(chan struct{}), release: make(chan struct{})}
	target.opts.Secrets = blocked
	bundle := HandoffBundle{OriginID: tokenDigest("separate source backend"), SourceAccountID: "ca_source", SourceGeneration: 1, Subject: protocol.subject, Label: "blocked receiver", ManualModels: []string{"shared-model"}, RewardLedger: &HandoffRewardLedger{}, RewardLedgerVersion: 1, Credential: protocol.credential}
	digest, _ := handoffCredentialDigest(bundle.Credential)
	revocation := HandoffRevocation{OriginID: bundle.OriginID, SourceAccountID: bundle.SourceAccountID, SourceGeneration: 1, CredentialDigest: digest}
	received := make(chan error, 1)
	go func() {
		_, err := target.ReceiveHandoff(context.Background(), ticket.HandoffID, ticket.Token, bundle, func(context.Context, string, []string) error { return ErrAuthority })
		received <- err
	}()
	select {
	case <-blocked.started:
	case <-time.After(time.Second):
		t.Fatal("receiver save did not start")
	}
	revoked := make(chan error, 1)
	go func() {
		_, err := target.RevokeReceiveHandoff(context.Background(), ticket.HandoffID, ticket.Token, revocation)
		revoked <- err
	}()
	select {
	case <-revoked:
		t.Fatal("revocation inferred that live I/O had stopped")
	case <-time.After(30 * time.Millisecond):
	}
	close(blocked.release)
	select {
	case <-received:
	case <-time.After(time.Second):
		t.Fatal("receiver did not finish")
	}
	select {
	case err := <-revoked:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("revocation did not finish after receiver drained")
	}
	if blocked.earlyDel.Load() {
		t.Fatal("receiver secret was deleted before its live writer ended")
	}
	secrets.mu.Lock()
	remaining := len(secrets.values)
	secrets.mu.Unlock()
	if remaining != 0 {
		t.Fatal("live receiver recreated a secret after cleanup")
	}
}

func TestHandoffSharedRecoveryRequiresLiveQuiescenceProof(t *testing.T) {
	source, target, _, _, ticket, _ := pendingReclaimFixture(t, "groups_pending")
	target.opts.Shared = true
	revocation := revocationFor(t, source, ticket.HandoffID)
	if _, err := target.RevokeReceiveHandoff(context.Background(), ticket.HandoffID, ticket.Token, revocation); !errors.Is(err, ErrUnavailable) {
		t.Fatal("shared recovery ran without explicit quiescence")
	}
	target.opts.HandoffQuiesce = func(ctx context.Context) (func(), error) {
		if ctx.Err() != nil || !HasHandoffQuiescence(ctx) {
			return nil, ErrUnavailable
		}
		return func() {}, nil
	}
	ctx, release := BeginHandoffQuiescence(context.Background())
	detached := context.WithoutCancel(ctx)
	if !HasHandoffQuiescence(detached) {
		t.Fatal("trusted proof was not visible")
	}
	release()
	if HasHandoffQuiescence(detached) {
		t.Fatal("released proof remained reusable")
	}
	if _, err := target.RevokeReceiveHandoff(detached, ticket.HandoffID, ticket.Token, revocation); !errors.Is(err, ErrUnavailable) {
		t.Fatal("released proof authorized shared recovery")
	}
	ctx, release = BeginHandoffQuiescence(context.Background())
	defer release()
	if _, err := target.RevokeReceiveHandoff(ctx, ticket.HandoffID, ticket.Token, revocation); err != nil {
		t.Fatal("trusted management admission could not recover")
	}
}
