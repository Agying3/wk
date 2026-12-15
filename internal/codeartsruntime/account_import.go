package codeartsruntime

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/providers/codearts"
)

// ImportAccount accepts an external credential generation, never an external
// account identity or permission snapshot. Preview parsing is entirely offline;
// this explicit action verifies the signed STS identity before reserving state.
// Existing accounts are never reauthorized or overwritten by a file import.
func (r *Runtime) ImportAccount(ctx context.Context, raw []byte) (Account, error) {
	input, err := codearts.ParseAccountImport(raw, r.now())
	if err != nil {
		return Account{}, err
	}
	if err := r.start(); err != nil {
		return Account{}, err
	}
	defer r.end()
	work, cancel := context.WithTimeout(ctx, r.opts.RefreshTimeout+15*time.Second)
	defer cancel()
	id, err := randomID("ca_")
	if err != nil {
		return Account{}, err
	}
	p, err := r.protocol(work, id, "import")
	if err != nil {
		return Account{}, err
	}
	subject, err := p.VerifySubject(work, input.Credential)
	if err != nil || strings.TrimSpace(subject.Subject) == "" || strings.TrimSpace(subject.Tenant) == "" || strings.TrimSpace(subject.Scope) == "" || len(subject.Subject) > 512 || len(subject.Tenant) > 512 || len(subject.Scope) > 512 {
		if work.Err() != nil {
			return Account{}, work.Err()
		}
		return Account{}, ErrLogin
	}
	if !r.now().Before(input.Credential.ExpiresAt) {
		return Account{}, ErrCredential
	}
	// Recover an acknowledged-but-unpublished secure save. Only an identical,
	// still disabled import publication is idempotent; a normal login, rotation
	// or administrator-enabled account can never be replaced by this file.
	snapshot, err := r.view(work)
	if err != nil {
		return Account{}, err
	}
	for _, current := range snapshot.Accounts {
		if current.DeletedAt != nil || current.Subject != subject.Subject || current.Tenant != subject.Tenant || current.Scope != subject.Scope {
			continue
		}
		if strings.HasPrefix(current.InstallAttempt, "import_") {
			_, _ = r.reconcileInstall(work, current.ID)
		}
		updated, viewErr := r.view(work)
		if viewErr != nil {
			return Account{}, viewErr
		}
		current = updated.Accounts[current.ID]
		if current != nil && !current.Enabled && !handoffBlocks(current) && current.Generation == 1 && current.InstallAttempt == "" && strings.HasPrefix(current.CommittedAttempt, "import_") {
			record, loadErr := r.opts.Secrets.Load(work, current.CredentialRef)
			credential, decodeErr := decodeCredential(record)
			left, _ := json.Marshal(credential)
			right, _ := json.Marshal(input.Credential)
			if loadErr == nil && decodeErr == nil && matchesCommitted(current, record) && string(left) == string(right) {
				latest, checkErr := r.view(work)
				if checkErr != nil {
					return Account{}, checkErr
				}
				fresh := latest.Accounts[current.ID]
				if !samePublication(fresh, current) || fresh.Enabled || fresh.State != "ready" || handoffBlocks(fresh) {
					return Account{}, ErrDuplicate
				}
				return cloneAccount(fresh.Account), nil
			}
		}
		if current != nil && current.InstallAttempt != "" && strings.HasPrefix(current.InstallAttempt, "import_") {
			return cloneAccount(current.Account), ErrCredential
		}
		return Account{}, ErrDuplicate
	}
	attempt, err := randomID("import_")
	if err != nil {
		return Account{}, err
	}
	a := Account{ID: id, Provider: "codearts", Subject: subject.Subject, Tenant: subject.Tenant, Scope: subject.Scope,
		Label: input.Label, Region: "cn-north-4", CredentialRef: credentialRef(id, attempt), Enabled: false,
		Models: []string{}, ManualModels: []string{}, DiscoveredModels: []codearts.ModelInfo{}, State: "pending_credential",
		ExpiresAt: input.Credential.ExpiresAt, Generation: 1, CreatedAt: r.now(), Capabilities: Capabilities{Chat: true, Tools: true, Images: true}}
	err = r.update(work, func(s *runtimeState) error {
		for _, current := range s.Accounts {
			if current.DeletedAt == nil && current.Subject == a.Subject && current.Tenant == a.Tenant && current.Scope == a.Scope {
				return ErrDuplicate
			}
		}
		if s.Accounts[id] != nil || len(s.Accounts) >= maxRuntimeAccounts {
			return ErrUnavailable
		}
		created := &accountRecord{Account: a, InstallAttempt: attempt, InstallDeadline: r.now().Add(r.opts.RefreshTimeout + 10*time.Second), SecretRefs: []string{a.CredentialRef}}
		if err := inheritDeletedEntitlements(s, created, r.now()); err != nil {
			return err
		}
		s.Accounts[id] = created
		return nil
	})
	if err != nil {
		return Account{}, err
	}
	payload, err := json.Marshal(input.Credential)
	if err != nil {
		return Account{}, ErrCredential
	}
	secretErr := r.opts.Secrets.Save(work, a.CredentialRef, credentialstore.Record{Version: 1, Generation: 1, AttemptID: attempt, Payload: payload})
	// An OS save may finish after cancellation or return an ambiguous error.
	// Keep its immutable target and reservation so reconcileInstall can recover;
	// never publish an assumed success or erase the only saved credential.
	commit, cancelCommit := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelCommit()
	err = r.update(commit, func(s *runtimeState) error {
		current := s.Accounts[id]
		if current == nil || current.DeletedAt != nil || current.Generation != a.Generation || current.CredentialRef != a.CredentialRef {
			return ErrUnavailable
		}
		if current.CommittedAttempt == attempt && current.InstallAttempt == "" {
			a = cloneAccount(current.Account)
			return nil
		}
		if current.InstallAttempt != attempt {
			return ErrUnavailable
		}
		if secretErr != nil {
			current.State = "credential_error"
		} else {
			current.State = "ready"
			current.CommittedAttempt = attempt
			current.InstallAttempt = ""
			current.InstallDeadline = time.Time{}
		}
		// Installation cannot activate a new account, including after a
		// concurrent manual update or an uncertain-save reconciliation.
		current.Enabled, current.InstallResume = false, false
		a = cloneAccount(current.Account)
		return nil
	})
	if err != nil {
		r.cleanupSuperseded(id, a.CredentialRef)
		return a, err
	}
	if secretErr != nil {
		return a, ErrCredential
	}
	// Discovery is best effort after the credential has committed. A failure
	// leaves the disabled account available for an explicit model refresh.
	discovery, cancelDiscovery := context.WithTimeout(ctx, r.opts.ModelRefreshTimeout+15*time.Second)
	defer cancelDiscovery()
	if refreshed, refreshErr := r.refreshModels(discovery, id, "login", true); refreshErr == nil {
		a = refreshed
	}
	return cloneAccount(a), nil
}
