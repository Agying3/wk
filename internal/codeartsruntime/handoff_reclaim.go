package codeartsruntime

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"workbuddy2api/internal/credentialstore"
)

type handoffQuiescenceKey struct{}
type handoffQuiescenceLease struct{ active atomic.Bool }

// BeginHandoffQuiescence is only for trusted management admission after it has
// acquired exclusive ownership and drained older admitted HTTP/I/O. It must
// never be derived from a request header. release invalidates copied contexts,
// including contexts detached with context.WithoutCancel.
func BeginHandoffQuiescence(ctx context.Context) (context.Context, func()) {
	lease := &handoffQuiescenceLease{}
	lease.active.Store(true)
	return context.WithValue(ctx, handoffQuiescenceKey{}, lease), func() { lease.active.Store(false) }
}

func HasHandoffQuiescence(ctx context.Context) bool {
	lease, _ := ctx.Value(handoffQuiescenceKey{}).(*handoffQuiescenceLease)
	return lease != nil && lease.active.Load()
}

// lockHandoffIO joins real local calls, rather than inferring their completion
// from a persisted deadline. No authority transaction spans this wait or I/O.
func (r *Runtime) lockHandoffIO(ctx context.Context) (func(), error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r.handoffIO <- struct{}{}:
	}
	if err := ctx.Err(); err != nil {
		<-r.handoffIO
		return nil, err
	}
	return func() { <-r.handoffIO }, nil
}

func (r *Runtime) handoffRecoveryGuard(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !r.opts.Shared {
		return func() {}, nil
	}
	if r.opts.HandoffQuiesce == nil {
		return nil, ErrUnavailable
	}
	release, err := r.opts.HandoffQuiesce(ctx)
	if err != nil || release == nil {
		if release != nil {
			release()
		}
		return nil, ErrUnavailable
	}
	return release, nil
}

func validRevocation(v HandoffRevocation) bool {
	return validTokenHash(v.OriginID) && validCodeArtsAccountID(v.SourceAccountID) && v.SourceGeneration != 0 && validTokenHash(v.CredentialDigest)
}

func matchesRevocation(h *handoffRecord, v HandoffRevocation) bool {
	return h != nil && h.OriginID == v.OriginID && h.SourceAccountID == v.SourceAccountID && h.SourceGeneration == v.SourceGeneration && h.CredentialDigest == v.CredentialDigest
}

func matchesRevocationReceipt(status HandoffStatus, id string, v HandoffRevocation) bool {
	return status.HandoffID == id && status.Role == "target" && status.Phase == "aborted" && status.Revoked && !status.SourceRetired && status.OriginID == v.OriginID && status.SourceAccountID == v.SourceAccountID && status.SourceGeneration == v.SourceGeneration && status.CredentialDigest == v.CredentialDigest
}

// ReclaimHandoff is an explicit administrator recovery. The source stays
// disabled until the target has permanently fenced this handoff and confirmed
// deletion of every pending secret. It never refreshes or exchanges a token.
func (r *Runtime) ReclaimHandoff(ctx context.Context, id string, destination HandoffDestination, peer HandoffPeer) (HandoffStatus, error) {
	if err := r.start(); err != nil {
		return HandoffStatus{}, err
	}
	defer r.end()
	if !validHandoffID(id) || destination.HandoffID != id || !validHandoffToken(destination.Token) || peer == nil {
		return HandoffStatus{}, ErrHandoffTicket
	}
	canonical, err := validateHandoffURL(destination.URL)
	if err != nil {
		return HandoffStatus{}, err
	}
	release, err := r.handoffRecoveryGuard(ctx)
	if err != nil {
		return HandoffStatus{}, err
	}
	defer release()
	unlock, err := r.lockHandoffIO(ctx)
	if err != nil {
		return HandoffStatus{}, err
	}
	defer unlock()
	attempt, err := randomID("handoff_reclaim_")
	if err != nil {
		return HandoffStatus{}, err
	}
	var revocation HandoffRevocation
	var alreadyReclaimed bool
	err = r.update(ctx, func(s *runtimeState) error {
		h := s.Handoffs[id]
		if h == nil || h.Role != "source" || h.DestinationURL != canonical || h.SourceRetired {
			return ErrHandoff
		}
		if h.Phase == "aborted" && h.Revoked {
			alreadyReclaimed = true
			return nil
		}
		a := s.Accounts[h.SourceAccountID]
		if h.Phase != "sending" || a == nil || a.DeletedAt != nil || a.Handoff == nil || a.Handoff.ID != id || a.Handoff.Role != "source" || a.Enabled || a.Generation != h.SourceGeneration || a.CredentialRef != h.SourceCredentialRef || a.CommittedAttempt != h.SourceCommittedAttempt || a.Refresh != nil || a.InstallAttempt != "" || a.ModelTask != nil || a.EntitlementTask != nil {
			return ErrHandoffUnknown
		}
		revocation = HandoffRevocation{OriginID: h.OriginID, SourceAccountID: h.SourceAccountID, SourceGeneration: h.SourceGeneration, CredentialDigest: h.CredentialDigest}
		if !validRevocation(revocation) {
			return ErrHandoffUnknown
		}
		h.Reclaiming = true
		h.RunAttempt = attempt
		h.RunDeadline = r.now().Add(handoffRunTTL)
		h.TokenHash = tokenDigest(destination.Token)
		h.UpdatedAt = r.now()
		return nil
	})
	if err != nil {
		return HandoffStatus{}, err
	}
	if alreadyReclaimed {
		return r.GetHandoff(ctx, id)
	}
	defer r.releaseHandoffRun(id, attempt)
	receipt, err := peer.Revoke(ctx, id, destination.Token, revocation)
	if err != nil {
		// A lost cleanup acknowledgement is reconciled with metadata only. No
		// credential operation, target install, or token exchange is replayed.
		receipt, err = peer.Status(ctx, id, destination.Token)
	}
	if err != nil || !matchesRevocationReceipt(receipt, id, revocation) {
		return r.handoffResult(ctx, id, ErrHandoffUnknown)
	}
	err = r.update(ctx, func(s *runtimeState) error {
		h := s.Handoffs[id]
		if !matchesRevocation(h, revocation) || h.Role != "source" || h.SourceRetired || h.Phase != "sending" || !h.Reclaiming || h.RunAttempt != attempt {
			return ErrHandoffUnknown
		}
		a := s.Accounts[h.SourceAccountID]
		if a == nil || a.DeletedAt != nil || a.Handoff == nil || a.Handoff.ID != id || a.Handoff.Role != "source" || a.Enabled || a.Generation != h.SourceGeneration || a.CredentialRef != h.SourceCredentialRef || a.CommittedAttempt != h.SourceCommittedAttempt || a.Refresh != nil || a.InstallAttempt != "" || a.ModelTask != nil || a.EntitlementTask != nil || h.TargetAccountID != "" && h.TargetAccountID != receipt.TargetAccountID {
			return ErrHandoffUnknown
		}
		a.Handoff = nil
		a.Enabled = false
		a.State = "ready"
		h.TargetAccountID = receipt.TargetAccountID
		h.Phase = "aborted"
		h.State = "aborted"
		h.Revoked = true
		h.Reclaiming = false
		h.ErrorCode = ""
		h.RunAttempt = ""
		h.RunDeadline = time.Time{}
		h.UpdatedAt = r.now()
		return nil
	})
	if err != nil {
		return r.handoffResult(ctx, id, err)
	}
	return r.GetHandoff(ctx, id)
}

// RevokeReceiveHandoff permanently fences a pending receiver before deleting
// secrets. revoking is durable and denies delayed Receive/Resume/Finalize even
// if deletion or the acknowledgement fails. Expiry never proves I/O completion.
func (r *Runtime) RevokeReceiveHandoff(ctx context.Context, id, token string, revocation HandoffRevocation) (HandoffStatus, error) {
	if err := r.start(); err != nil {
		return HandoffStatus{}, err
	}
	defer r.end()
	if !validHandoffID(id) || !validHandoffToken(token) || !validRevocation(revocation) {
		return HandoffStatus{}, ErrHandoffTicket
	}
	release, err := r.handoffRecoveryGuard(ctx)
	if err != nil {
		return HandoffStatus{}, err
	}
	defer release()
	unlock, err := r.lockHandoffIO(ctx)
	if err != nil {
		return HandoffStatus{}, err
	}
	defer unlock()
	refs := map[string]bool{}
	err = r.update(ctx, func(s *runtimeState) error {
		h := s.Handoffs[id]
		if !ticketMatches(h, token, r.now()) || h.Role != "target" {
			return ErrHandoffTicket
		}
		if h.SourceRetired || h.Phase == "complete" || h.Phase == "aborted" && !h.Revoked {
			return ErrHandoff
		}
		if h.Phase == "waiting" && h.TargetAccountID == "" && h.CredentialDigest == "" {
			h.OriginID, h.SourceAccountID, h.SourceGeneration, h.CredentialDigest = revocation.OriginID, revocation.SourceAccountID, revocation.SourceGeneration, revocation.CredentialDigest
		} else if !matchesRevocation(h, revocation) {
			return ErrHandoffUnknown
		}
		if h.TargetAccountID != "" {
			a := s.Accounts[h.TargetAccountID]
			if a == nil || a.Handoff == nil || a.Handoff.ID != id || a.Handoff.Role != "target" || a.Enabled || a.Generation != 1 || a.CredentialRef != h.ReceiveRef || a.Refresh != nil || a.InstallAttempt != "" || a.ModelTask != nil || a.EntitlementTask != nil {
				return ErrHandoffUnknown
			}
			for _, ref := range a.SecretRefs {
				refs[ref] = true
			}
			a.Enabled = false
			a.State = "handoff_revoked"
			a.Handoff.Phase = "revoking"
		}
		refs[h.ReceiveRef] = true
		h.Phase = "revoking"
		h.State = "pending"
		h.Revoked = false
		h.ErrorCode = ""
		h.RunAttempt = ""
		h.RunDeadline = time.Time{}
		h.UpdatedAt = r.now()
		return nil
	})
	if err != nil {
		return HandoffStatus{}, err
	}
	for ref := range refs {
		if ref == "" {
			continue
		}
		if err := r.opts.Secrets.Delete(ctx, ref); err != nil && !errors.Is(err, credentialstore.ErrNotFound) {
			return r.handoffResult(ctx, id, ErrHandoffCleanup)
		}
	}
	err = r.update(ctx, func(s *runtimeState) error {
		h := s.Handoffs[id]
		if !ticketMatches(h, token, r.now()) || h.Role != "target" || h.Phase != "revoking" || h.SourceRetired || !matchesRevocation(h, revocation) {
			return ErrHandoffUnknown
		}
		if h.TargetAccountID != "" {
			a := s.Accounts[h.TargetAccountID]
			if a == nil || a.Handoff == nil || a.Handoff.ID != id || a.Enabled || a.Handoff.Phase != "revoking" || a.CredentialRef != h.ReceiveRef || a.Generation != 1 {
				return ErrHandoffUnknown
			}
			now := r.now()
			a.DeletedAt = &now
			a.State = "handoff_revoked"
			a.Handoff.Phase = "aborted"
		}
		h.Phase = "aborted"
		h.State = "aborted"
		h.Revoked = true
		h.ErrorCode = ""
		h.UpdatedAt = r.now()
		return nil
	})
	if err != nil {
		return r.handoffResult(ctx, id, err)
	}
	return r.GetHandoff(ctx, id)
}
