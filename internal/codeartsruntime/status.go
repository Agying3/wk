package codeartsruntime

import (
	"context"
	"sort"
	"time"

	"workbuddy2api/internal/providers/codearts"
)

// StateView returns a registry-ready account snapshot and lease count from one
// authority read. It never loads credentials or calls the provider.
func (r *Runtime) StateView(ctx context.Context) ([]Account, error) {
	s, err := r.view(ctx)
	if err != nil {
		return nil, err
	}
	now := r.now()
	counts := make(map[string]int, len(s.Accounts))
	for _, lease := range s.Leases {
		if now.Before(lease.ExpiresAt) {
			counts[lease.AccountID]++
		}
	}
	accounts := make([]Account, 0, len(s.Accounts))
	for _, record := range s.Accounts {
		if record == nil || record.DeletedAt != nil {
			continue
		}
		account := cloneAccount(record.Account)
		account.InFlight = counts[account.ID]
		account.RefreshStatus = refreshStatus(record)
		account.CredentialStatus = credentialStatus(record)
		account.RefreshError = publicStatusError(record.RefreshFailure)
		account.LastError = publicStatusError(record.LastFailure)
		if record.NextAllowed.After(now) {
			until := record.NextAllowed
			account.CooldownUntil = &until
		}
		for model, blocked := range record.ModelBlocked {
			if blocked {
				account.BlockedModels = append(account.BlockedModels, model)
			}
		}
		sort.Strings(account.BlockedModels)
		account.Availability, account.AvailabilityReason = availability(record, now)
		accounts = append(accounts, account)
	}
	sort.Slice(accounts, func(i, j int) bool { return accounts[i].ID < accounts[j].ID })
	return accounts, nil
}

func credentialStatus(record *accountRecord) string {
	switch record.State {
	case "pending_credential":
		return "pending"
	case "credential_error":
		return "error"
	case "refresh_uncertain":
		return "uncertain"
	case "refresh_rejected", "reauthorize_required":
		return "reauthorize_required"
	default:
		if record.CredentialRef == "" {
			return "unavailable"
		}
		return "ready"
	}
}

func refreshStatus(record *accountRecord) string {
	if record.Refresh != nil && record.Refresh.Phase == "pending" {
		return "refreshing"
	}
	if record.RefreshRequired != 0 {
		return "required"
	}
	switch record.State {
	case "refresh_uncertain":
		return "uncertain"
	case "refresh_rejected", "reauthorize_required":
		return "reauthorize_required"
	case "credential_error":
		return "error"
	default:
		return "idle"
	}
}

func availability(record *accountRecord, now time.Time) (string, string) {
	if handoffBlocks(record) {
		return "unavailable", "handoff_paused"
	}
	if !record.Enabled {
		return "disabled", "manually_disabled"
	}
	switch record.State {
	case "pending_credential":
		return "unavailable", "credential_pending"
	case "credential_error":
		return "unavailable", "credential_error"
	case "refresh_uncertain":
		return "unavailable", "refresh_uncertain"
	case "refresh_rejected", "reauthorize_required":
		return "unavailable", "reauthorization_required"
	}
	if !record.NextAllowed.IsZero() && now.Before(record.NextAllowed) {
		return "cooldown", publicFailureKind(record.LastFailure)
	}
	if len(record.Account.Models) > 0 {
		allBlocked := true
		for _, model := range record.Account.Models {
			if !record.ModelBlocked[model] {
				allBlocked = false
				break
			}
		}
		if allBlocked {
			return "model_blocked", "all_models_blocked"
		}
	} else {
		return "unavailable", "no_models"
	}
	return "available", ""
}

func publicStatusError(err *codearts.Error) *StatusError {
	if err == nil {
		return nil
	}
	return &StatusError{Kind: publicFailureKind(err), HTTPStatus: safeHTTPStatus(err.HTTPStatus), Scope: publicScope(err.Scope), Action: publicAction(err.Action)}
}

func publicFailureKind(err *codearts.Error) string {
	if err == nil {
		return "unknown"
	}
	switch err.Kind {
	case codearts.KindAuthExpired, codearts.KindReauthenticate, codearts.KindDPoPBinding,
		codearts.KindQueue, codearts.KindRateLimit, codearts.KindModelPermission,
		codearts.KindDailyQuota, codearts.KindFunds, codearts.KindForbidden,
		codearts.KindTransport, codearts.KindProtocol, codearts.KindTimeout,
		codearts.KindSignature, codearts.KindUpstream:
		return string(err.Kind)
	default:
		return "unknown"
	}
}

func safeHTTPStatus(status int) int {
	if status < 100 || status > 599 {
		return 0
	}
	return status
}

func publicScope(scope codearts.ErrorScope) string {
	switch scope {
	case codearts.ScopeAccount, codearts.ScopeAccountModel:
		return string(scope)
	default:
		return "request"
	}
}

func publicAction(action codearts.ErrorAction) string {
	switch action {
	case codearts.ActionRefresh, codearts.ActionReauthenticate, codearts.ActionWait,
		codearts.ActionFixRequest, codearts.ActionRecoverBinding, codearts.ActionUnknown:
		return string(action)
	default:
		return "none"
	}
}

// ClearCooldown removes only a transient queue/rate-limit admission delay.
// Authentication, quota, funds and model permission facts remain intact.
func (r *Runtime) ClearCooldown(ctx context.Context, id string) error {
	if err := r.start(); err != nil {
		return err
	}
	defer r.end()
	return r.update(ctx, func(s *runtimeState) error {
		record := s.Accounts[id]
		if record == nil || record.DeletedAt != nil {
			return ErrNotFound
		}
		if handoffBlocks(record) {
			return ErrHandoff
		}
		if record.LastFailure != nil && (record.LastFailure.Kind == codearts.KindQueue || record.LastFailure.Kind == codearts.KindRateLimit) {
			record.NextAllowed = time.Time{}
		}
		return nil
	})
}
