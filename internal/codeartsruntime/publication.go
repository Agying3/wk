package codeartsruntime

import (
	"context"
	"errors"
	"strings"
	"time"

	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/providers/codearts"
)

func legacyCredentialRef(id string) string    { return "codearts/accounts/" + id }
func credentialRef(id, attempt string) string { return legacyCredentialRef(id) + "/" + attempt }

func validAccountRef(id, ref string) bool {
	base := legacyCredentialRef(id)
	return credentialstore.ValidReference(ref) && (ref == base || strings.HasPrefix(ref, base+"/") && !strings.Contains(strings.TrimPrefix(ref, base+"/"), "/"))
}

func rememberSecret(a *accountRecord, ref string) {
	for _, old := range a.SecretRefs {
		if old == ref {
			return
		}
	}
	a.SecretRefs = append(a.SecretRefs, ref)
}

func matchesCommitted(a *accountRecord, record credentialstore.Record) bool {
	if record.Generation != a.Generation {
		return false
	}
	if a.CommittedAttempt == "" {
		// Only the earlier fixed-reference format has no committed attempt. It
		// remains readable, but every subsequent write uses a unique new ref.
		return a.CredentialRef == legacyCredentialRef(a.ID) && a.InstallAttempt == ""
	}
	return a.CredentialRef == credentialRef(a.ID, a.CommittedAttempt) && record.AttemptID == a.CommittedAttempt
}

func samePublication(a, snapshot *accountRecord) bool {
	return a != nil && a.DeletedAt == nil && a.Generation == snapshot.Generation && a.CredentialRef == snapshot.CredentialRef && a.CommittedAttempt == snapshot.CommittedAttempt
}

// reconcileInstall reads the immutable target without holding the authority
// lock. The short transaction publishes only that exact reserved installation.
func (r *Runtime) reconcileInstall(ctx context.Context, id string) (bool, error) {
	s, err := r.view(ctx)
	if err != nil {
		return false, err
	}
	a := s.Accounts[id]
	if a == nil || a.DeletedAt != nil || a.InstallAttempt == "" {
		return false, nil
	}
	record, err := r.opts.Secrets.Load(ctx, a.CredentialRef)
	if errors.Is(err, credentialstore.ErrNotFound) {
		return false, nil
	}
	if err != nil || record.Generation != a.Generation || record.AttemptID != a.InstallAttempt {
		return false, ErrCredential
	}
	c, err := decodeCredential(record)
	if err != nil {
		return false, ErrCredential
	}
	if !r.now().Before(c.ExpiresAt) {
		return false, nil
	}
	published := false
	err = r.update(ctx, func(s *runtimeState) error {
		current := s.Accounts[id]
		if !samePublication(current, a) || current.InstallAttempt != a.InstallAttempt {
			return nil
		}
		current.CommittedAttempt = a.InstallAttempt
		// Old pre-versioned pending records cannot be published under the new
		// invariant. A fresh OAuth grant may replace them after their deadline.
		if current.CredentialRef == legacyCredentialRef(id) {
			current.CommittedAttempt = ""
		}
		current.InstallAttempt = ""
		current.InstallDeadline = time.Time{}
		current.ExpiresAt = c.ExpiresAt
		current.State = "ready"
		current.Enabled = current.InstallResume
		current.InstallResume = false
		published = true
		return nil
	})
	return published, err
}

func (r *Runtime) reconcileRefresh(ctx context.Context, id string, snapshot *accountRecord) (bool, error) {
	intent := snapshot.Refresh
	if intent == nil || intent.TargetRef == "" {
		return false, nil
	}
	record, err := r.opts.Secrets.Load(ctx, intent.TargetRef)
	if errors.Is(err, credentialstore.ErrNotFound) {
		return false, nil
	}
	if err != nil || record.Generation != intent.To || record.AttemptID != intent.AttemptID {
		return false, ErrCredential
	}
	c, err := decodeCredential(record)
	if err != nil {
		return false, err
	}
	if err = r.verifyRefreshIdentity(ctx, id, snapshot, c); err != nil {
		r.markUncertain(id, intent.AttemptID)
		return false, err
	}
	published := false
	err = r.update(ctx, func(s *runtimeState) error {
		a := s.Accounts[id]
		if !samePublication(a, snapshot) || a.Refresh == nil || a.Refresh.AttemptID != intent.AttemptID || a.Refresh.TargetRef != intent.TargetRef {
			return nil
		}
		a.CredentialRef = intent.TargetRef
		a.CommittedAttempt = intent.AttemptID
		a.Generation = intent.To
		a.ExpiresAt = c.ExpiresAt
		a.Refresh = nil
		a.RefreshRequired = 0
		a.RefreshFailure = nil
		a.State = "ready"
		published = true
		return nil
	})
	return published, err
}

// Exported STS and refresh credentials may belong to different identities.
// This check is shared by normal publication and recovery of an ambiguous
// encrypted save. A failed check retains the one-use token in its fenced
// target without making it routable or replaying the old refresh token.
func (r *Runtime) verifyRefreshIdentity(ctx context.Context, id string, account *accountRecord, c codearts.Credential) error {
	if !c.VerifyRefreshIdentity {
		return nil
	}
	if account == nil || account.DeletedAt != nil || handoffBlocks(account) || !r.now().Before(c.ExpiresAt) {
		return ErrRefreshUncertain
	}
	verifyCtx, cancel := context.WithTimeout(ctx, r.opts.RefreshTimeout)
	defer cancel()
	p, err := r.protocol(verifyCtx, id, "refresh")
	if err != nil {
		return ErrRefreshUncertain
	}
	subject, err := p.VerifySubject(verifyCtx, c)
	if err != nil || subject.Subject != account.Subject || subject.Tenant != account.Tenant || subject.Scope != account.Scope {
		return ErrRefreshUncertain
	}
	return nil
}

// Only a writer to its own unique target may clean up an unpublishable save.
// It can never delete or overwrite a newer authorization's target.
func (r *Runtime) discardUnpublished(ref string) {
	cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = r.opts.Secrets.Delete(cleanup, ref)
}

func (r *Runtime) cleanupSuperseded(id, ref string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := r.view(ctx)
	if err != nil {
		return
	}
	a := s.Accounts[id]
	if a != nil && a.DeletedAt == nil && (a.CredentialRef == ref || a.Refresh != nil && a.Refresh.TargetRef == ref) {
		return
	}
	r.discardUnpublished(ref)
}
