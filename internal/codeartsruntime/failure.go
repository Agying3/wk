package codeartsruntime

import (
	"context"
	"time"

	"workbuddy2api/internal/providers/codearts"
)

func (r *Runtime) requestRefresh(ctx context.Context, id string, used codearts.Credential) error {
	snapshot, err := r.view(ctx)
	if err != nil {
		return err
	}
	previous := snapshot.Accounts[id]
	if previous == nil || previous.DeletedAt != nil || !previous.Enabled {
		return ErrUnavailable
	}
	record, err := r.opts.Secrets.Load(ctx, previous.CredentialRef)
	if err != nil || !matchesCommitted(previous, record) {
		return ErrCredential
	}
	credential, err := decodeCredential(record)
	if err != nil {
		return err
	}
	return r.update(ctx, func(s *runtimeState) error {
		a := s.Accounts[id]
		if a == nil || a.DeletedAt != nil || !a.Enabled {
			return ErrUnavailable
		}
		if !samePublication(a, previous) {
			return nil
		}
		// Another process may already have replaced the failed credential.
		if credential.AccessKey == used.AccessKey && credential.SecurityToken == used.SecurityToken {
			a.RefreshRequired = a.Generation
		}
		return nil
	})
}

// ReportFailure persists only a known category's scheduling consequence. It
// neither stores arbitrary upstream messages nor applies WorkBuddy reset rules.
func (r *Runtime) ReportFailure(ctx context.Context, id, model string, failure error) error {
	return r.reportFailure(ctx, id, model, failure, nil)
}

// ReportFailure fences late stream errors to the publication actually sent,
// preventing an old stream from blocking a newly authorized model/account.
func (l *Lease) ReportFailure(ctx context.Context, failure error) error {
	l.mu.Lock()
	publication := l.publication
	l.mu.Unlock()
	if publication == nil {
		return nil
	}
	return l.runtime.reportFailure(ctx, l.Account.ID, l.Model, failure, publication)
}

func (r *Runtime) reportFailure(ctx context.Context, id, model string, failure error, publication *accountRecord) error {
	class := codearts.Classify(failure)
	if class.Kind != codearts.KindModelPermission && class.Kind != codearts.KindQueue && class.Kind != codearts.KindRateLimit && class.Kind != codearts.KindDailyQuota && class.Kind != codearts.KindFunds {
		return nil
	}
	return r.update(ctx, func(s *runtimeState) error {
		a := s.Accounts[id]
		if a == nil || a.DeletedAt != nil {
			return ErrNotFound
		}
		if publication != nil && !samePublication(a, publication) {
			return nil
		}
		a.LastFailure = &codearts.Error{Kind:class.Kind, HTTPStatus:class.HTTPStatus, Code:class.Code, Action:class.Action, Scope:class.Scope, UnknownResult:class.UnknownResult}
		switch class.Kind {
		case codearts.KindModelPermission:
			if a.ModelBlocked == nil {
				a.ModelBlocked = map[string]bool{}
			}
			a.ModelBlocked[model] = true
		case codearts.KindQueue:
			a.NextAllowed = r.now().Add(2 * time.Second)
		case codearts.KindRateLimit:
			a.NextAllowed = r.now().Add(5 * time.Second)
		case codearts.KindDailyQuota, codearts.KindFunds:
			// No verified reset timestamp is available. A short admission backoff
			// prevents a tight loop; it does not claim the quota has recovered.
			a.NextAllowed = r.now().Add(time.Minute)
		}
		return nil
	})
}
