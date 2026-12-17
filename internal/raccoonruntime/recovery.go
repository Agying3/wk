package raccoonruntime

import (
	"context"
	"errors"
	"time"

	rc "workbuddy2api/internal/providers/raccoon"
)

const DefaultRecoveryInterval = 30 * time.Minute

// The normal enable switch is the only admission gate for disabled accounts.
// Only an upstream-initiated disable is eligible for an automatic check.
func (r *Runtime) nextRecovery(a *Account) int64 {
	if r.RecoveryInterval < 0 || a.Enabled || a.DisabledReason != "account_restricted" ||
		a.Deleted || a.RenewAttempt != "" || a.AuthFailed || a.Version == 0 || len(a.PendingGroups) != 0 {
		return 0
	}
	d := r.RecoveryInterval
	if d == 0 {
		d = DefaultRecoveryInterval
	}
	next := max(a.DisabledAt, a.RecoveryCheckedAt) + int64((d+time.Second-1)/time.Second)
	next = max(next, a.LimitUntil, a.Cooling)
	if a.Expires <= max(next, time.Now().Unix()) {
		return 0
	}
	return next
}

func (a *Account) enable() {
	a.Enabled = true
	a.DisabledAt, a.DisabledReason, a.RestrictionCode = 0, "", ""
	a.RecoveryCheckedAt, a.RecoveryError = 0, ""
	a.RecoveryModel, a.RecoveryStatus = "", 0
	a.Cooling, a.Consecutive, a.Backoff = 0, 0, 0
	if a.LastError == "account_restricted" {
		a.LastError = ""
	}
}

// Select from the account's own catalog, without enabling it for ordinary
// requests. Reuse the same reserve, model and rate-limit checks as admission.
func (a Account) recoveryModel() string {
	a.Enabled = true
	var model, fallback string
	var rate float64
	for _, m := range a.Models {
		if a.Reason(m.Name) != "" {
			continue
		}
		if m.Rate == nil {
			if fallback == "" || fallback == a.RecoveryModel && a.RecoveryError == "invalid_request" {
				fallback = m.Name
			}
			continue
		}
		if *m.Rate < 0 {
			continue
		}
		if model == "" || *m.Rate < rate || *m.Rate == rate && model == a.RecoveryModel && a.RecoveryError == "invalid_request" {
			model, rate = m.Name, *m.Rate
		}
	}
	if model == "" {
		return fallback
	}
	return model
}

var errNotDue = errors.New("raccoon recovery not due")

// CheckRecovery is called by the background owner. Claim a single attempt
// under the shared authority before doing any network I/O. A crash leaves a
// bounded lease and a persisted attempt time, never an enabled account.
func (r *Runtime) CheckRecovery(ctx context.Context, id string) error {
	return r.CheckRecoveryPaced(ctx, id, nil)
}

// CheckRecoveryPaced admits the catalog, model check and any follow-up
// balance request separately. Never hold an authority transaction while waiting.
func (r *Runtime) CheckRecoveryPaced(ctx context.Context, id string, wait func(context.Context) error) error {
	return r.checkRecovery(ctx, id, nil, wait)
}

// CheckRecoveryQueued reports the upstream outcome to the task receipt.
// Legacy callers keep their original persistence-only error contract.
func (r *Runtime) CheckRecoveryQueued(ctx context.Context, expected *Account, wait func(context.Context) error) error {
	return r.checkRecovery(ctx, expected.ID, expected, wait)
}

func (r *Runtime) checkRecovery(ctx context.Context, id string, expected *Account, wait func(context.Context) error) error {
	var snapshot Account
	var model string
	key := "recovery/" + nonce()
	err := r.edit(ctx, id, func(a *Account) error {
		now := time.Now().Unix()
		if expected != nil && (a.Ref != expected.Ref || a.Version != expected.Version) {
			return rc.Fail(409, "account_changed")
		}
		if a.NextRecoveryAt == 0 || a.NextRecoveryAt > now || len(a.Leases) != 0 {
			return errNotDue
		}
		a.RecoveryCheckedAt = now
		model = a.recoveryModel()
		if model == "" && len(a.Models) != 0 && a.RecoveryError != "invalid_request" {
			a.RecoveryError = "no_eligible_model"
			return nil
		}
		a.Leases[key] = now + 120
		snapshot = *a
		return nil
	})
	if errors.Is(err, errNotDue) {
		return nil
	}
	if expected != nil && err == nil && snapshot.ID == "" {
		return rc.Fail(409, "no_eligible_model")
	}
	if err != nil || snapshot.ID == "" {
		return err
	}

	check, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	client, err := r.Client(check, &snapshot, "chat")
	var admissionErr error
	admit := func() error {
		if wait != nil {
			if admissionErr = wait(check); admissionErr != nil {
				return admissionErr
			}
		}
		// A manual decision during credential loading or pacing takes precedence.
		current, e := r.Get(check, id)
		if e != nil {
			return e
		}
		if !current.sameRecovery(&snapshot, key) || current.Expires <= time.Now().Unix() {
			return rc.Fail(409, "account_changed")
		}
		return check.Err()
	}
	// An account may have been restricted during its very first catalog fetch.
	// A directory response alone can never re-enable it.
	var catalog []rc.Model
	if err == nil && (len(snapshot.Models) == 0 || snapshot.RecoveryError == "invalid_request") {
		if err = admit(); err == nil {
			catalog, err = client.Catalog(check)
		}
		if err == nil {
			snapshot.Models = catalog
			model = snapshot.recoveryModel()
			if model == "" {
				err = rc.Fail(409, "no_eligible_model")
			}
		}
	}
	if err == nil {
		if err = admit(); err == nil {
			err = client.CheckChat(check, model)
		}
	}

	end, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	paid := false
	commit := r.edit(end, id, func(a *Account) error {
		current := a.sameRecovery(&snapshot, key)
		delete(a.Leases, key)
		if a.Ref == snapshot.Ref && err == nil && !snapshot.Free(model) {
			// Do not assume a price for a real paid check.
			a.ChargeRevision++
			a.UnknownCharges++
			paid = true
		}
		if !current {
			return nil
		}
		if len(catalog) != 0 && a.ModelsAt == snapshot.ModelsAt {
			a.Models, a.ModelsAt = catalog, time.Now().Unix()
			a.clearRefreshError("models")
		}
		if err == nil && check.Err() == nil && a.Expires > time.Now().Unix() {
			a.enable()
			a.RecoveryCheckedAt = snapshot.RecoveryCheckedAt
			return nil
		}
		if err == nil || check.Err() != nil || admissionErr != nil {
			a.RecoveryError = "check_cancelled"
			return nil
		}
		f := Failure(err)
		a.RecoveryError = f.Code
		a.RecoveryModel, a.RecoveryStatus = "", 0
		if f.Code == "invalid_request" {
			a.RecoveryModel, a.RecoveryStatus = model, f.Status
		}
		if f.Code != "model_rate_limited" {
			a.LimitUntil = max(a.LimitUntil, f.RetryAt)
		}
		switch f.Code {
		case "account_restricted":
			a.RestrictionCode = f.RestrictionCode
		case "authorization_required":
			a.rejectAuthorization(f)
		case "model_rate_limited":
			if model != "" {
				a.Blocked[model] = max(a.Blocked[model], time.Now().Unix()+60, f.RetryAt)
			}
		}
		return nil
	})
	if commit == nil && paid && ctx.Err() == nil {
		// Refresh rechecks Enabled and protects concurrent debits. If unavailable,
		// the unknown charge stays visible until a later balance refresh.
		_, _ = r.RefreshQueued(ctx, &snapshot, "balance", false, wait)
	}
	if commit != nil {
		return commit
	}
	if expected != nil && err != nil {
		return err
	}
	return admissionErr
}

func (a *Account) sameRecovery(snapshot *Account, key string) bool {
	return a.Leases[key] != 0 && a.Ref == snapshot.Ref && !a.Enabled &&
		a.DisabledReason == "account_restricted" && a.DisabledAt == snapshot.DisabledAt &&
		a.RecoveryCheckedAt == snapshot.RecoveryCheckedAt && a.PolicyRevision() == snapshot.PolicyRevision() &&
		!a.AuthFailed && !a.Deleted && len(a.PendingGroups) == 0
}
