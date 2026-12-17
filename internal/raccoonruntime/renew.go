package raccoonruntime

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"time"
	"workbuddy2api/internal/accountpolicy"

	"workbuddy2api/internal/credentialstore"
	rc "workbuddy2api/internal/providers/raccoon"
)

// Only the secure store receives this envelope. Never expose retired token
// fingerprints in previews, exports, logs or shared account metadata.
type storedAuthorization struct {
	rc.Credential
	Retired   []string `json:"retired_refresh,omitempty"`
	Unchanged bool     `json:"unchanged_access,omitempty"`
}

// Keep revocation history bounded inside the encrypted record. Even for
// a legacy record near the store's 64 KiB limit, the next write is compact.
const maxRetiredRefresh = 64

func tokenFingerprint(token string) string {
	sum := sha256.Sum256([]byte(token))
	return base64.RawStdEncoding.EncodeToString(sum[:])
}

func (old storedAuthorization) replace(next rc.Credential) (storedAuthorization, error) {
	if next.RefreshToken != "" && slices.Contains(old.Retired, tokenFingerprint(next.RefreshToken)) {
		return storedAuthorization{}, rc.Fail(409, "refresh_retired")
	}
	if old.RefreshToken != "" && old.RefreshToken != next.RefreshToken {
		old.Retired = append(old.Retired, tokenFingerprint(old.RefreshToken))
	}
	if n := len(old.Retired); n > maxRetiredRefresh {
		old.Retired = slices.Clone(old.Retired[n-maxRetiredRefresh:])
	}
	old.Credential = next
	old.Unchanged = false
	return old, nil
}

func (r *Runtime) loadAuthorization(ctx context.Context, a *Account) (storedAuthorization, error) {
	rec, err := r.Secrets.Load(ctx, a.Ref)
	if errors.Is(err, credentialstore.ErrNotFound) {
		return storedAuthorization{}, credentialstore.ErrNotFound
	}
	var old storedAuthorization
	if err != nil || rec.Generation != a.Version || json.Unmarshal(rec.Payload, &old) != nil || old.AccessToken == "" {
		return storedAuthorization{}, rc.Fail(503, "credential_unavailable")
	}
	return old, nil
}

func (a *Account) renewRef() string { return "workbuddy2api/raccoon/" + a.ID + "/" + a.RenewAttempt }

func (a *Account) CanRenew() bool {
	return a.Renewable && a.Enabled && !a.Deleted && a.Version > 0 && len(a.PendingGroups) == 0 &&
		a.RenewAttempt == "" && (!a.AuthFailed || a.RenewRequested) && (a.RenewError == "" || a.RenewError == "rate_limited")
}

// RenewalWindow returns the configured lead time. A negative window
// disables automatic renewal, including recovery after HTTP 401.
func (a *Account) RenewalWindow() time.Duration {
	if a.RenewBefore == 0 {
		return accountpolicy.DefaultRenewBefore
	}
	return a.RenewBefore
}

// A short token lifetime delays only proactive rotation. Never bypass a
// provider Retry-After or the short guard against repeated rejected sessions.
func (a *Account) RenewNotBefore(manual bool) int64 {
	if a.RenewError == "rate_limited" || (!manual && !a.RenewRequested) {
		return max(a.RenewAfter, a.AuthRetryAfter)
	}
	return a.AuthRetryAfter
}

func (a *Account) needsRenewal(now time.Time) bool {
	return a.RenewalWindow() > 0 && a.CanRenew() && a.RenewNotBefore(false) <= now.Unix() && a.LimitUntil <= now.Unix() &&
		(a.RenewRequested || !a.AuthFailed && accountpolicy.Due(a.Expires, now, a.RenewalWindow()))
}

// RenewDue is shared by the background owner, collection, and routing.
func (a *Account) RenewDue(now time.Time) bool {
	return len(a.Leases) == 0 && a.needsRenewal(now)
}

// Renew reserves one durable attempt across processes. Never hold the shared
// authority around I/O or replay a refresh whose result may have been lost.
func (r *Runtime) Renew(ctx context.Context, id string, manual bool) error {
	return r.RenewPaced(ctx, id, manual, nil)
}

// RenewPaced waits only for a new exchange, before claiming the durable
// intent. Reconciliation of an existing intent is local and uses no slot.
func (r *Runtime) RenewPaced(ctx context.Context, id string, manual bool, wait func(context.Context) error) error {
	return r.renewForPaced(ctx, id, manual, "", wait)
}

// RecoverUnauthorized is bound to the rejected credential, so a delayed
// worker cannot rotate a replacement credential.
func (r *Runtime) RecoverUnauthorized(ctx context.Context, rejected Account) error {
	return r.RecoverUnauthorizedPaced(ctx, rejected, nil)
}

func (r *Runtime) RecoverUnauthorizedPaced(ctx context.Context, rejected Account, wait func(context.Context) error) error {
	a, err := r.Get(ctx, rejected.ID)
	if err != nil {
		return err
	}
	if a.Ref != rejected.Ref || !a.RenewRequested {
		return nil
	}
	return r.renewForPaced(ctx, a.ID, false, a.Ref, wait)
}

func (r *Runtime) renewFor(ctx context.Context, id string, manual bool, expectedRef string) error {
	return r.renewForPaced(ctx, id, manual, expectedRef, nil)
}

// RenewQueued fences a delayed task against replacement. Credential refs are
// unique for every import and rotation, even after account recreation.
func (r *Runtime) RenewQueued(ctx context.Context, expected *Account, manual bool, wait func(context.Context) error) error {
	if expected.Version == 0 || expected.Ref == "" {
		return rc.Fail(409, "refresh_unavailable")
	}
	return r.renewForPaced(ctx, expected.ID, manual, expected.Ref, wait)
}

func (r *Runtime) renewForPaced(ctx context.Context, id string, manual bool, expectedRef string, wait func(context.Context) error) error {
	return r.renewAttempt(ctx, id, manual, expectedRef, wait, nil)
}

func (r *Runtime) renewAttempt(ctx context.Context, id string, manual bool, expectedRef string, wait func(context.Context) error, successor *string) error {
	a, err := r.Get(ctx, id)
	if err != nil {
		return err
	}
	if expectedRef != "" && a.Ref != expectedRef {
		return rc.Fail(409, "account_changed")
	}
	now := time.Now()
	if a.RenewAttempt != "" {
		if a.RenewUntil > now.Unix() {
			if manual {
				return rc.Fail(409, "account_busy")
			}
			return nil
		}
		if successor != nil {
			*successor = a.renewRef()
		}
		return r.reconcileRenewal(ctx, a)
	}
	if !manual && !a.RenewDue(now) {
		if expectedRef != "" && len(a.Leases) > 0 && a.needsRenewal(now) {
			return rc.Fail(409, "account_busy")
		}
		return nil
	}
	if !a.CanRenew() {
		return rc.Fail(409, "refresh_unavailable")
	}
	if len(a.Leases) != 0 || a.LimitUntil > now.Unix() || a.RenewNotBefore(manual) > now.Unix() {
		return rc.Fail(409, "account_busy")
	}
	work, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	old, err := r.loadAuthorization(work, a)
	if err != nil || old.RefreshToken == "" {
		return rc.Fail(503, "credential_unavailable")
	}
	subject, _, e := old.Identity(time.Now())
	if subject != id || e != nil && !errors.Is(e, rc.ErrExpired) {
		return rc.Fail(409, "identity_mismatch")
	}
	httpClient, err := r.Transport(work, id, "collection")
	if err != nil || httpClient == nil {
		return rc.Fail(503, "proxy_unavailable")
	}
	if wait != nil {
		if err := wait(work); err != nil {
			return err
		}
	}
	if err := work.Err(); err != nil {
		return err
	}
	tag := nonce()
	err = r.edit(work, id, func(current *Account) error {
		t := time.Now()
		if current.Ref != a.Ref || current.Version != a.Version || !current.CanRenew() ||
			len(current.Leases) != 0 || current.LimitUntil > t.Unix() || current.RenewNotBefore(manual) > t.Unix() ||
			!manual && !current.RenewDue(t) {
			return rc.Fail(409, "account_busy")
		}
		current.RenewAttempt = tag
		current.RenewUntil = t.Add(2 * time.Minute).Unix()
		*a = *current
		return nil
	})
	if err != nil {
		return err
	}
	if successor != nil {
		*successor = a.renewRef()
	}
	// Before claiming the intent we obey caller cancellation. After the
	// commit the single-use exchange belongs to the runtime. Keep it bounded
	// and synchronous so shutdown also waits for the durable result.
	exchangeTimeout := 30 * time.Second
	if a.RenewRequested {
		exchangeTimeout = 15 * time.Second
	}
	exchange, finish := context.WithTimeout(context.WithoutCancel(work), exchangeTimeout)
	next, err := (rc.Client{HTTP: httpClient, Credential: old.Credential}).Renew(exchange, id)
	finish()
	// The caller disconnecting after the exchange must not discard a new pair.
	end, stop := context.WithTimeout(context.Background(), 25*time.Second)
	defer stop()
	if err != nil {
		f := Failure(err)
		switch f.Code {
		case "refresh_rejected", "refresh_unchanged", "rate_limited", "account_restricted":
		default:
			f = rc.Fail(409, "refresh_uncertain")
		}
		return r.endRenewal(end, a, nil, f)
	}
	saved, err := old.replace(next)
	if err != nil {
		return r.endRenewal(end, a, nil, rc.Fail(409, "refresh_uncertain"))
	}
	saved.Unchanged = next.AccessToken == old.AccessToken
	payload, _ := json.Marshal(saved)
	record := credentialstore.Record{Version: 1, Generation: a.Version + 1, AttemptID: tag, Payload: payload}
	if err = r.Secrets.Save(end, a.renewRef(), record); err != nil {
		// A write error may have happened after the secure store committed.
		// Leave the intent for the owner to check before deciding its outcome.
		return rc.Fail(503, "refresh_uncertain")
	}
	return r.endRenewal(end, a, &saved, nil)
}

func (r *Runtime) reconcileRenewal(ctx context.Context, a *Account) error {
	rec, err := r.Secrets.Load(ctx, a.renewRef())
	if errors.Is(err, credentialstore.ErrNotFound) {
		return r.endRenewal(ctx, a, nil, rc.Fail(409, "refresh_uncertain"))
	}
	if err != nil {
		return rc.Fail(503, "credential_unavailable")
	}
	var next storedAuthorization
	if rec.Generation != a.Version+1 || rec.AttemptID != a.RenewAttempt || json.Unmarshal(rec.Payload, &next) != nil {
		return r.endRenewal(ctx, a, nil, rc.Fail(409, "refresh_uncertain"))
	}
	id, _, err := next.Identity(time.Now())
	if id != a.ID || err != nil && !errors.Is(err, rc.ErrExpired) {
		return r.endRenewal(ctx, a, nil, rc.Fail(409, "refresh_uncertain"))
	}
	return r.endRenewal(ctx, a, &next, nil)
}

func (r *Runtime) endRenewal(ctx context.Context, before *Account, saved *storedAuthorization, f *rc.Failure) error {
	err := r.edit(ctx, before.ID, func(a *Account) error {
		if a.Ref != before.Ref || a.Version != before.Version || a.RenewAttempt != before.RenewAttempt || a.RenewAttempt == "" {
			return rc.Fail(409, "account_changed")
		}
		now := time.Now().Unix()
		a.RenewAttempt, a.RenewUntil = "", 0
		a.RenewAfter = 0
		if f != nil {
			a.RenewError = f.Code
			switch f.Code {
			case "account_restricted":
				a.limit(f, now)
				a.RenewError = ""
			case "rate_limited":
				a.RenewAfter = max(now+60, f.RetryAt)
			case "refresh_uncertain":
				a.PendingCleanup = append(a.PendingCleanup, before.renewRef())
			}
			return nil
		}
		a.PendingCleanup = append(a.PendingCleanup, a.Ref)
		a.Ref = before.renewRef()
		a.Version++
		_, exp, _ := saved.Identity(time.Now())
		a.Expires = exp
		a.Renewable = saved.RefreshToken != ""
		a.AuthRevision++
		if saved.Unchanged {
			a.RenewError = "refresh_unchanged"
			a.RenewRequested = false
			return nil
		}
		if a.RenewRequested {
			a.AuthRetryAfter = now + 60
		}
		a.AuthFailed, a.RenewRequested = false, false
		a.LastRenewAt, a.RenewError = now, ""
		// Bound the rate for unusually short-lived tokens without blocking
		// normal manual keepalive on long-lived sessions.
		if exp <= now+int64(a.RenewalWindow()/time.Second) {
			a.RenewAfter = min(exp, now+max(30, (exp-now)/2))
		}
		if a.LastError == "authorization_required" {
			a.LastError = ""
		}
		for k, v := range a.RefreshErrors {
			if v == "authorization_required" {
				a.clearRefreshError(k)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if f != nil {
		return f
	}
	_ = r.RetryCleanup(ctx, before.ID)
	if saved.Unchanged {
		return rc.Fail(409, "refresh_unchanged")
	}
	return nil
}
