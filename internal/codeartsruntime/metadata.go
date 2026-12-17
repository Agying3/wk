package codeartsruntime

import (
	"context"
	"slices"
	"strings"

	"workbuddy2api/internal/providers/codearts"
)

func validateMetadata(label string, manualModels []string, sourceRef string) ([]string, error) {
	if !validLabel(label) || strings.TrimSpace(sourceRef) == "" || len(sourceRef) > 200 || strings.ContainsAny(sourceRef, "\r\n\x00") {
		return nil, ErrUnavailable
	}
	return normalizeModels(manualModels)
}

func matchingMetadata(s *runtimeState, label string, models []string, sourceRef string) (*accountRecord, error) {
	for _, a := range s.Accounts {
		if a.SourceRef != sourceRef {
			continue
		}
		if stagedMetadata(a) && a.Label == label && slices.Equal(a.ManualModels, models) {
			return a, nil
		}
		return nil, ErrDuplicate
	}
	if len(s.Accounts) >= maxRuntimeAccounts {
		return nil, ErrUnavailable
	}
	return nil, nil
}

// PreviewMetadata checks the exact staging rules without allocating an ID,
// reading secrets, or changing authority state. Tombstones retain provenance.
func (r *Runtime) PreviewMetadata(ctx context.Context, label string, manualModels []string, sourceRef string) (Account, error) {
	models, err := validateMetadata(label, manualModels, sourceRef)
	if err != nil {
		return Account{}, err
	}
	s, err := r.view(ctx)
	if err != nil {
		return Account{}, err
	}
	a, err := matchingMetadata(&s, label, models, sourceRef)
	if err != nil || a == nil {
		return Account{}, err
	}
	return cloneAccount(a.Account), nil
}

// StageMetadata creates a disabled, unverified local identity without secrets.
// Its source reference is provenance only, never an authenticated subject.
func (r *Runtime) StageMetadata(ctx context.Context, label string, manualModels []string, sourceRef string) (Account, error) {
	account, _, err := r.StageMetadataWithReceipt(ctx, label, manualModels, sourceRef)
	return account, err
}

// StageMetadataWithReceipt distinguishes creation from reuse within the
// transaction. A preview alone cannot prove this caller owns the group write.
func (r *Runtime) StageMetadataWithReceipt(ctx context.Context, label string, manualModels []string, sourceRef string) (Account, bool, error) {
	models, err := validateMetadata(label, manualModels, sourceRef)
	if err != nil {
		return Account{}, false, err
	}
	if err = r.start(); err != nil {
		return Account{}, false, err
	}
	defer r.end()
	id, err := randomID("ca_")
	if err != nil {
		return Account{}, false, err
	}
	candidate := Account{ID: id, Provider: "codearts", SourceRef: sourceRef, Label: label, Region: "cn-north-4", Models: models, ManualModels: models, DiscoveredModels: []codearts.ModelInfo{}, CredentialRef: legacyCredentialRef(id), State: "pending_credential", Generation: 1, CreatedAt: r.now(), Capabilities: Capabilities{Chat: true, Tools: true, Images: true}}
	account := candidate
	created := false
	err = r.update(ctx, func(s *runtimeState) error {
		account, created = candidate, false
		existing, matchErr := matchingMetadata(s, label, models, sourceRef)
		if matchErr != nil {
			return matchErr
		}
		if existing != nil {
			account = cloneAccount(existing.Account)
			return nil
		}
		s.Accounts[id] = &accountRecord{Account: account}
		created = true
		return nil
	})
	if err != nil {
		return Account{}, false, err
	}
	return cloneAccount(account), created, nil
}
func stagedMetadata(a *accountRecord) bool {
	return a != nil && a.DeletedAt == nil && !a.Enabled && a.Subject == "" && a.Tenant == "" && a.Scope == "" && a.State == "pending_credential" && a.SourceRef != "" && a.InstallAttempt == "" && !handoffBlocks(a)
}

func (r *Runtime) BeginMetadataLogin(ctx context.Context, id, redirectURI string) (Login, error) {
	s, err := r.view(ctx)
	if err != nil {
		return Login{}, err
	}
	if !stagedMetadata(s.Accounts[id]) {
		return Login{}, ErrUnavailable
	}
	login, err := r.BeginLogin(ctx, redirectURI)
	if err != nil {
		return Login{}, err
	}
	r.mu.Lock()
	if session := r.logins[login.SessionID]; session != nil {
		session.metadataID = id
	}
	r.mu.Unlock()
	return login, nil
}
