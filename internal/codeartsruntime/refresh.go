package codeartsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/providers/codearts"
)

func decodeCredential(record credentialstore.Record) (codearts.Credential, error) {
	var c codearts.Credential
	if json.Unmarshal(record.Payload, &c) != nil || c.AccessKey == "" || c.SecretKey == "" || c.SecurityToken == "" || c.ExpiresAt.IsZero() {
		return c, ErrCredential
	}
	return c, nil
}

// credentials shares a bounded, lifecycle-tracked worker among local waiters.
// Cancelling a waiter never cancels an exchange that may consume a refresh token.
func (r *Runtime) credentials(ctx context.Context, id string) (codearts.Credential, error) {
	c, _, err := r.credentialsSnapshot(ctx, id)
	return c, err
}

// credentialsSnapshot returns the exact publication checked after the OS read.
// Callers recheck that publication immediately before sending a signed request.
func (r *Runtime) credentialsSnapshot(ctx context.Context, id string) (codearts.Credential, *accountRecord, error) {
	return r.credentialsSnapshotMode(ctx, id, false)
}

// allowDisabled is private and used only by explicit model discovery after a
// successful login or administrator request. It never changes Enabled.
func (r *Runtime) credentialsSnapshotMode(ctx context.Context, id string, allowDisabled bool) (codearts.Credential, *accountRecord, error) {
	for {
		r.mu.Lock()
		if err := ctx.Err(); err != nil {
			r.mu.Unlock()
			return codearts.Credential{}, nil, err
		}
		// Only already admitted chat/discovery work reaches this private entry.
		// Shutdown blocks new work but allows its credential commits to finish.
		flightID := id
		if allowDisabled {
			flightID += "/explicit-models"
		}
		f := r.flights[flightID]
		if f == nil {
			f = &flight{done: make(chan struct{})}
			r.flights[flightID] = f
			r.wg.Add(1)
			trackDone := r.opts.Track()
			go func() {
				defer r.end()
				defer trackDone()
				worker, cancel := context.WithTimeout(context.Background(), r.opts.RefreshTimeout+20*time.Second)
				defer cancel()
				f.err = r.refreshMode(worker, id, allowDisabled)
				r.mu.Lock()
				delete(r.flights, flightID)
				close(f.done)
				r.mu.Unlock()
			}()
		}
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return codearts.Credential{}, nil, ctx.Err()
		case <-f.done:
			if f.err != nil {
				return codearts.Credential{}, nil, f.err
			}
		}
		// Re-read after the shared worker and compare the authority's current
		// generation; a stale in-memory snapshot is never returned to a new request.
		s, e := r.view(ctx)
		if e != nil {
			return codearts.Credential{}, nil, e
		}
		a := s.Accounts[id]
		if a == nil || a.DeletedAt != nil || handoffBlocks(a) || !allowDisabled && !a.Enabled {
			return codearts.Credential{}, nil, ErrUnavailable
		}
		if allowDisabled && (a.State == "refresh_uncertain" || a.Refresh != nil && a.Refresh.Phase == "uncertain") {
			return codearts.Credential{}, nil, ErrRefreshUncertain
		}
		if a.Refresh == nil && a.RefreshRequired == a.Generation {
			continue
		}
		record, loadErr := r.opts.Secrets.Load(ctx, a.CredentialRef)
		// Even an unsuccessful slow read may have raced a newer publication. Only
		// report its result after checking the authority again, without recursion.
		latest, e := r.view(ctx)
		if e != nil {
			return codearts.Credential{}, nil, e
		}
		current := latest.Accounts[id]
		if current == nil || current.DeletedAt != nil || handoffBlocks(current) || !allowDisabled && !current.Enabled {
			return codearts.Credential{}, nil, ErrUnavailable
		}
		if allowDisabled && (current.State == "refresh_uncertain" || current.Refresh != nil && current.Refresh.Phase == "uncertain") {
			return codearts.Credential{}, nil, ErrRefreshUncertain
		}
		if !samePublication(current, a) || current.Refresh == nil && current.RefreshRequired == current.Generation {
			continue
		}
		if loadErr != nil || !matchesCommitted(current, record) {
			return codearts.Credential{}, nil, ErrCredential
		}
		c, e := decodeCredential(record)
		if e != nil {
			return c, nil, e
		}
		if !r.now().Before(c.ExpiresAt) {
			return codearts.Credential{}, nil, ErrCredential
		}
		return c, current, nil
	}
}

func (r *Runtime) refresh(ctx context.Context, id string) error {
	return r.refreshMode(ctx, id, false)
}

func (r *Runtime) refreshMode(ctx context.Context, id string, allowDisabled bool) error {
	for {
		s, e := r.view(ctx)
		if e != nil {
			return e
		}
		a := s.Accounts[id]
		if a == nil || a.DeletedAt != nil || handoffBlocks(a) || !allowDisabled && !a.Enabled {
			return ErrUnavailable
		}
		if a.Refresh != nil {
			published, err := r.reconcileRefresh(ctx, id, a)
			if err != nil {
				return err
			}
			if published {
				continue
			}
		}
		if a.RefreshFailure != nil {
			return a.RefreshFailure
		}
		if allowDisabled && (a.State == "refresh_uncertain" || a.Refresh != nil && a.Refresh.Phase == "uncertain") {
			return ErrRefreshUncertain
		}
		record, loadErr := r.opts.Secrets.Load(ctx, a.CredentialRef)
		latest, e := r.view(ctx)
		if e != nil {
			return e
		}
		current := latest.Accounts[id]
		if current == nil || current.DeletedAt != nil || handoffBlocks(current) || !allowDisabled && !current.Enabled {
			return ErrUnavailable
		}
		if !samePublication(current, a) {
			continue
		}
		if loadErr != nil || !matchesCommitted(a, record) {
			return ErrCredential
		}
		cred, e := decodeCredential(record)
		if e != nil {
			return e
		}
		attempt, e := randomID("refresh_")
		if e != nil {
			return e
		}
		var chosen *refreshIntent
		var wait bool
		var ready bool
		var uncertain bool
		var retry bool
		e = r.update(ctx, func(state *runtimeState) error {
			current := state.Accounts[id]
			if current == nil || current.DeletedAt != nil || handoffBlocks(current) || !allowDisabled && !current.Enabled {
				return ErrUnavailable
			}
			if !samePublication(current, a) {
				retry = true
				return nil
			}
			if current.RefreshFailure != nil {
				return current.RefreshFailure
			}
			if intent := current.Refresh; intent != nil {
				if intent.Phase == "pending" && r.now().Before(intent.Deadline) {
					wait = true
					return nil
				}
				intent.Phase = "uncertain"
				current.State = "refresh_uncertain"
				uncertain = true
				return nil
			}
			if current.State == "pending_credential" || current.State == "credential_error" {
				return ErrCredential
			}
			if current.RefreshRequired != current.Generation && r.now().Add(2*time.Minute).Before(cred.ExpiresAt) {
				ready = true
				return nil
			}
			if cred.RefreshToken == "" || cred.ClientID == "" || cred.PKCEVerifier == "" {
				return ErrCredential
			}
			intent := &refreshIntent{AttemptID: attempt, TargetRef: credentialRef(id, attempt), From: current.Generation, To: current.Generation + 1, Deadline: r.now().Add(r.opts.RefreshTimeout + 10*time.Second), Phase: "pending"}
			current.Refresh = intent
			rememberSecret(current, current.CredentialRef)
			rememberSecret(current, intent.TargetRef)
			current.State = "refreshing"
			copy := *intent
			chosen = &copy
			return nil
		})
		if e != nil {
			return e
		}
		if retry {
			continue
		}
		if uncertain {
			// An uncertain refresh never retries the old one-time token. The
			// already-issued temporary credential may serve until its expiry.
			if r.now().Add(5 * time.Second).Before(cred.ExpiresAt) {
				return nil
			}
			return ErrRefreshUncertain
		}
		if ready {
			return nil
		}
		if wait {
			select {
			case <-ctx.Done():
				return ErrBusy
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		if chosen == nil {
			return ErrCredential
		}
		return r.performRefresh(ctx, id, *chosen, cred)
	}
}

// performRefresh is called only after a separate, successful intent commit.
// Every exchange writes only its immutable unique target outside the database
// transaction. A canceled PostgreSQL transaction cannot unfence an OS write:
// even a late write cannot overwrite a newer OAuth bundle's distinct target.
func (r *Runtime) performRefresh(ctx context.Context, id string, intent refreshIntent, old codearts.Credential) error {
	refreshCtx, cancel := context.WithTimeout(ctx, r.opts.RefreshTimeout)
	defer cancel()
	p, e := r.protocol(refreshCtx, id, "refresh")
	if e != nil {
		// No protocol method ran and no rotating token was sent. Clearing this
		// reservation is safe; a later request may retry once the exit is fixed.
		if err := r.clearUnsentRefresh(id, intent.AttemptID); err != nil {
			return err
		}
		return e
	}
	next, e := p.Refresh(refreshCtx, old)
	if e != nil {
		class := codearts.Classify(e)
		var known *codearts.Error
		if errors.As(e, &known) && !class.UnknownResult && class.Kind != codearts.KindTransport && class.Kind != codearts.KindTimeout && class.Kind != codearts.KindCanceled {
			if err := r.blockRejectedRefresh(id, intent.AttemptID, class); err != nil {
				return err
			}
			return &codearts.Error{Kind: class.Kind, HTTPStatus: class.HTTPStatus, Code: class.Code, Action: class.Action, Scope: class.Scope}
		}
	}
	if e != nil || next.ExpiresAt.IsZero() || !r.now().Before(next.ExpiresAt) {
		r.markUncertain(id, intent.AttemptID)
		if r.now().Add(5 * time.Second).Before(old.ExpiresAt) {
			return nil
		}
		return ErrRefreshUncertain
	}
	// A refreshed bundle inherits the import's identity requirement even when
	// a protocol implementation constructs a new value rather than copying old.
	next.VerifyRefreshIdentity = old.VerifyRefreshIdentity
	raw, e := json.Marshal(next)
	if e != nil {
		r.markUncertain(id, intent.AttemptID)
		return ErrRefreshUncertain
	}
	commit, cancelCommit := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelCommit()
	// Save is deliberately outside authority.Update. Pass/GPG, fsync/rename and
	// CredWrite may finish after cancellation; their unique target is harmless.
	if r.opts.Secrets.Save(commit, intent.TargetRef, credentialstore.Record{Version: 1, Generation: intent.To, AttemptID: intent.AttemptID, Payload: raw}) != nil {
		r.markUncertain(id, intent.AttemptID)
		r.cleanupSuperseded(id, intent.TargetRef)
		return ErrRefreshUncertain
	}
	// Preserve the rotated token before any fallible identity lookup. Recovery
	// applies the same check and can never publish an unchecked saved target.
	state, e := r.view(commit)
	if e != nil {
		r.markUncertain(id, intent.AttemptID)
		return ErrRefreshUncertain
	}
	if e = r.verifyRefreshIdentity(commit, id, state.Accounts[id], next); e != nil {
		r.markUncertain(id, intent.AttemptID)
		return e
	}
	e = r.update(commit, func(s *runtimeState) error {
		a := s.Accounts[id]
		if a != nil && a.DeletedAt == nil && a.CredentialRef == intent.TargetRef && a.CommittedAttempt == intent.AttemptID && a.Generation == intent.To {
			return nil
		}
		if a == nil || a.DeletedAt != nil || a.Refresh == nil || a.Refresh.AttemptID != intent.AttemptID || a.Refresh.TargetRef != intent.TargetRef || a.Generation != intent.From {
			return ErrUnavailable
		}
		a.CredentialRef = intent.TargetRef
		a.CommittedAttempt = intent.AttemptID
		a.Generation = intent.To
		a.ExpiresAt = next.ExpiresAt
		a.Refresh = nil
		a.RefreshRequired = 0
		a.RefreshFailure = nil
		a.State = "ready"
		return nil
	})
	if e != nil {
		r.cleanupSuperseded(id, intent.TargetRef)
		return e
	}
	return nil
}

func (r *Runtime) clearUnsentRefresh(id, attempt string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return r.update(ctx, func(s *runtimeState) error {
		a := s.Accounts[id]
		if a != nil && a.DeletedAt == nil && a.Refresh != nil && a.Refresh.AttemptID == attempt {
			a.Refresh = nil
			a.State = "ready"
		}
		return nil
	})
}

func (r *Runtime) blockRejectedRefresh(id, attempt string, class codearts.ErrorClass) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return r.update(ctx, func(s *runtimeState) error {
		a := s.Accounts[id]
		if a != nil && a.DeletedAt == nil && a.Refresh != nil && a.Refresh.AttemptID == attempt {
			a.Refresh = nil
			a.RefreshFailure = &codearts.Error{Kind: class.Kind, HTTPStatus: class.HTTPStatus, Code: class.Code, Action: class.Action, Scope: class.Scope}
			a.State = "refresh_rejected"
		}
		return nil
	})
}

func (r *Runtime) markUncertain(id, attempt string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = r.update(ctx, func(s *runtimeState) error {
		a := s.Accounts[id]
		if a == nil || a.DeletedAt != nil {
			return nil
		}
		if a.Refresh != nil && a.Refresh.AttemptID == attempt {
			a.Refresh.Phase = "uncertain"
			a.State = "refresh_uncertain"
		}
		return nil
	})
	// If this commit fails, the previously committed intent remains pending.
	// Its deadline makes recovery enter uncertain without repeating the exchange.
}
