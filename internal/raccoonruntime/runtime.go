// Package raccoonruntime keeps Raccoon state separate from Tencent credentials.
// Every state transition is serialized by the same authority in overlap mode.
package raccoonruntime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/pool"
	rc "workbuddy2api/internal/providers/raccoon"
)

const StateKey = "raccoon/accounts/v1"

var accountIDPattern = regexp.MustCompile("^rc_[a-f0-9]{32}$")

func ValidID(id string) bool { return accountIDPattern.MatchString(id) }

// A metadata import is inert until the administrator supplies an authorization
// for the exact same subject. It never installs a credential reference.
func (r *Runtime) StageMetadata(ctx context.Context, id, label string) error {
	return r.StagePolicy(ctx, id, label, "", Scheduling{}, nil)
}
func (r *Runtime) StagePolicy(ctx context.Context, id, label, uid string, policy Scheduling, groups []string) error {
	if !ValidID(id) || len(label) > 200 {
		return rc.Fail(400, "invalid_metadata_account")
	}
	return r.change(ctx, func(s *state) error {
		if s.Accounts[id] != nil {
			return rc.Fail(409, "account_exists")
		}
		s.Accounts[id] = &Account{ID: id, Label: label, AuthFailed: true, ExportUID: uid, Scheduling: policy, PendingGroups: groups}
		return nil
	})
}

type Authority interface {
	Update(context.Context, string, func(json.RawMessage) (json.RawMessage, error)) error
	View(context.Context, string) (json.RawMessage, error)
}
type Runtime struct {
	CollectBills, CollectClaim, CheckSession bool
	Authority                                Authority
	Secrets                                  credentialstore.Store
	Transport                                func(context.Context, string, string) (*http.Client, error)
	MaxInFlight                              int
	IdlePerHour, IdleMax                     float64
	AutoInterval, RecoveryInterval           time.Duration
	BreakerThreshold                         int
	BreakerCooldown, BreakerMax, BindingTTL  time.Duration
	// Native model -> uncached input, cached input and output points per 1K.
	Rates map[string][]float64
}

// Scheduling is local policy, independent of a credential revision.
type Scheduling struct {
	Weight         float64  `json:"weight,omitempty"`
	ReserveCredits *float64 `json:"reserve_credits,omitempty"`
	DisabledModels []string `json:"disabled_models,omitempty"`
}

func (s Scheduling) WeightFactor() float64 {
	if s.Weight > 0 {
		return s.Weight
	}
	return 1
}

func (s Scheduling) custom() bool {
	return s.WeightFactor() != 1 || s.ReserveCredits != nil || len(s.DisabledModels) > 0
}

type Account struct {
	// A session probe or a partial collection cannot postpone other resources.
	ResourceAttempts                                                         map[string]int64 `json:",omitempty"`
	Bills                                                                    []rc.Bill        `json:",omitempty"`
	Claim                                                                    *rc.Claim        `json:",omitempty"`
	Trusted                                                                  *bool            `json:",omitempty"`
	BillsAt, ClaimAt, SessionAt                                              int64
	Spent                                                                    float64
	UnknownCharges, Backoff                                                  int
	LastSuccess, LastFailure                                                 int64
	ChargeRevision                                                           uint64
	PendingGroups                                                            []string
	ExportUID                                                                string     `json:"export_uid,omitempty"`
	Scheduling                                                               Scheduling `json:"scheduling,omitempty"`
	AuthRevision                                                             uint64
	PendingCleanup                                                           []string
	ID, Label, Ref                                                           string
	Version                                                                  uint64
	Enabled, Deleted, AuthFailed, Exhausted                                  bool
	LegacyRestricted                                                         bool   `json:"Restricted,omitempty"` // read old snapshots only
	DisabledReason                                                           string `json:",omitempty"`
	DisabledAt                                                               int64  `json:",omitempty"`
	RestrictionCode                                                          string `json:",omitempty"`
	RecoveryCheckedAt                                                        int64  `json:",omitempty"`
	RecoveryError                                                            string `json:",omitempty"`
	NextRecoveryAt                                                           int64  `json:"-"`
	Expires, ModelsAt, BalanceAt, Cooling, LimitUntil, LastUsed, LastAttempt int64
	LastError, RefreshError                                                  string
	RefreshErrors                                                            map[string]string
	Models                                                                   []rc.Model
	Balance                                                                  *float64
	Blocked                                                                  map[string]int64
	Leases                                                                   map[string]int64
	Success, Failures, Consecutive                                           int
}
type binding struct {
	ID    string
	Until int64
}
type state struct {
	Turns    map[string]pool.QueueTurn `json:",omitempty"`
	Hot      map[string]hotSession     `json:",omitempty"`
	Active   map[string]activeSession  `json:",omitempty"`
	Backend  string
	Accounts map[string]*Account
	Bindings map[string]binding
	Queue    []waiter `json:",omitempty"`
}

// The old reader requires top-level Accounts and Backend. When any account
// needs policy enforcement, wrap the entire state in the same atomic commit.
// Legacy processes then reject the pool instead of dropping unknown fields or
// serving a disabled model. Default-only pools keep their legacy wire format.
type policyState struct {
	Schema int    `json:"schema"`
	Pool   *state `json:"pool"`
}

func encodeState(s *state) (json.RawMessage, error) {
	s.pruneRoutes(time.Now())
	for _, a := range s.Accounts {
		if a.Scheduling.custom() {
			return json.Marshal(policyState{Schema: 2, Pool: s})
		}
	}
	return json.Marshal(s)
}

func nonce() string { var b [16]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }
func (r *Runtime) decode(raw json.RawMessage) (*state, error) {
	var s state
	if len(raw) > 0 && string(raw) != "null" {
		var wire struct {
			state
			policyState
		}
		if json.Unmarshal(raw, &wire) != nil {
			return nil, rc.Fail(503, "invalid_raccoon_state")
		}
		switch {
		case wire.Schema == 0 && wire.Pool == nil:
			s = wire.state
		case wire.Schema == 2 && wire.Pool != nil && wire.Accounts == nil && wire.Backend == "" && wire.Bindings == nil:
			s = *wire.Pool
		default:
			return nil, rc.Fail(503, "invalid_raccoon_state")
		}
		if s.Accounts == nil || s.Backend != r.Secrets.Kind()+":"+r.Secrets.Identity() {
			return nil, rc.Fail(503, "raccoon_store_unavailable")
		}
	} else {
		s.Backend = r.Secrets.Kind() + ":" + r.Secrets.Identity()
		s.Accounts = map[string]*Account{}
	}
	if s.Bindings == nil {
		s.Bindings = map[string]binding{}
	}
	now := time.Now().Unix()
	s.Queue = slices.DeleteFunc(s.Queue, func(w waiter) bool { return w.Until <= time.Now().UnixNano() })
	for k, b := range s.Bindings {
		if b.Until <= now {
			delete(s.Bindings, k)
		}
	}
	for id, a := range s.Accounts {
		if a == nil || a.ID != id || !ValidID(id) || (a.Version == 0 && (a.Ref != "" || a.Enabled)) || (a.Version != 0 && !strings.HasPrefix(a.Ref, "workbuddy2api/raccoon/"+id+"/")) {
			return nil, rc.Fail(503, "invalid_raccoon_state")
		}
		if a.LegacyRestricted {
			a.LegacyRestricted = false
			// Never opt a previously manually disabled account into recovery.
			if a.Enabled {
				a.Enabled = false
				a.DisabledReason = "account_restricted"
				a.DisabledAt = a.LastFailure
			} else {
				a.DisabledReason = "manual"
			}
		}
		a.NextRecoveryAt = r.nextRecovery(a)
		for _, ref := range a.PendingCleanup {
			if strings.EqualFold(ref, a.Ref) || !validRetiredRef(id, ref) {
				return nil, rc.Fail(503, "invalid_raccoon_state")
			}
		}
		if a.Leases == nil {
			a.Leases = map[string]int64{}
		}
		if a.Blocked == nil {
			a.Blocked = map[string]int64{}
		}
		for key, until := range a.Leases {
			if until <= now {
				delete(a.Leases, key)
			}
		}
		for model, until := range a.Blocked {
			if until <= now {
				delete(a.Blocked, model)
			}
		}
	}
	s.pruneRoutes(time.Now())
	return &s, nil
}
func (r *Runtime) change(ctx context.Context, fn func(*state) error) error {
	return r.Authority.Update(ctx, StateKey, func(raw json.RawMessage) (json.RawMessage, error) {
		s, err := r.decode(raw)
		if err != nil {
			return nil, err
		}
		if err = fn(s); err != nil {
			return nil, err
		}
		return encodeState(s)
	})
}
func (r *Runtime) List(ctx context.Context) (map[string]*Account, error) {
	raw, err := r.Authority.View(ctx, StateKey)
	if err != nil {
		return nil, err
	}
	s, err := r.decode(raw)
	if err != nil {
		return nil, err
	}
	return s.Accounts, nil
}
func (r *Runtime) Get(ctx context.Context, id string) (*Account, error) {
	accounts, err := r.List(ctx)
	if err != nil {
		return nil, err
	}
	if a := accounts[id]; a != nil {
		return a, nil
	}
	return nil, rc.Fail(404, "account_not_found")
}
func (r *Runtime) edit(ctx context.Context, id string, fn func(*Account) error) error {
	return r.change(ctx, func(s *state) error {
		a := s.Accounts[id]
		if a == nil || a.Deleted {
			return rc.Fail(404, "account_not_found")
		}
		return fn(a)
	})
}
func (r *Runtime) Import(ctx context.Context, c rc.Credential, label, replace string) (string, error) {
	return r.ImportWithScheduling(ctx, c, label, replace, Scheduling{})
}

// ImportWithScheduling installs policy only when creating a disabled account.
// Credential replacement must retain the local operator's existing settings.
func (r *Runtime) ImportWithScheduling(ctx context.Context, c rc.Credential, label, replace string, policy Scheduling) (string, error) {
	return r.ImportWithMetadata(ctx, c, label, replace, policy, nil)
}

// ImportWithMetadata validates the original UID again at commit. A profile
// number never selects an account or permits replacement of another subject.
func (r *Runtime) ImportWithMetadata(ctx context.Context, c rc.Credential, label, replace string, policy Scheduling, exported json.RawMessage) (string, error) {
	return r.ImportPending(ctx, c, label, replace, policy, exported, nil)
}
func (r *Runtime) ImportPending(ctx context.Context, c rc.Credential, label, replace string, policy Scheduling, exported json.RawMessage, groups []string) (string, error) {
	id, exp, uid, err := c.ImportIdentity(time.Now(), exported)
	if err != nil {
		return "", err
	}
	if replace != "" && replace != id {
		return "", rc.Fail(409, "identity_mismatch")
	}
	if len(label) > 200 {
		return "", rc.Fail(400, "invalid_label")
	}
	accounts, err := r.List(ctx)
	if err != nil {
		return "", err
	}
	var version uint64
	var validated []rc.Model
	var priorRef string
	if a := accounts[id]; a != nil {
		if replace == "" || a.Deleted {
			return id, rc.Fail(409, "account_exists")
		}
		if a.ExportUID != "" && uid != "" && uid != a.ExportUID {
			return id, rc.Fail(409, "identity_mismatch")
		}
		version, priorRef = a.Version, a.Ref
		if len(a.Leases) > 0 {
			return id, rc.Fail(409, "account_busy")
		}
		// Verify the candidate outside the state transaction. A locally valid
		// JWT alone must never displace a working credential.
		check, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		httpClient, e := r.Transport(check, id, "collection")
		if e != nil || httpClient == nil {
			return id, rc.Fail(503, "proxy_unavailable")
		}
		validated, e = (rc.Client{HTTP: httpClient, Credential: c}).Catalog(check)
		if e != nil {
			return id, e
		}
		if exp <= time.Now().Unix() {
			return id, rc.ErrExpired
		}
	} else if replace != "" {
		return "", rc.Fail(404, "account_not_found")
	}
	tag := nonce()
	ref := "workbuddy2api/raccoon/" + id + "/" + tag
	payload, _ := json.Marshal(c)
	if err = r.Secrets.Save(ctx, ref, credentialstore.Record{Version: 1, Generation: version + 1, AttemptID: tag, Payload: payload}); err != nil {
		return "", rc.Fail(503, "credential_store_unavailable")
	}
	var previous string
	err = r.change(ctx, func(s *state) error {
		a := s.Accounts[id]
		if replace == "" {
			if a != nil {
				return rc.Fail(409, "account_exists")
			}
			a = &Account{ID: id, Label: label, Scheduling: policy, PendingGroups: groups}
			s.Accounts[id] = a
		} else {
			if a == nil || a.Deleted || a.Version != version || a.Ref != priorRef {
				return rc.Fail(409, "account_changed")
			}
			if len(a.Leases) > 0 {
				return rc.Fail(409, "account_busy")
			}
			previous = a.Ref
			if previous != "" {
				a.PendingCleanup = append(a.PendingCleanup, previous)
			}
		}
		if uid != "" {
			a.ExportUID = uid
		}
		a.Ref = ref
		a.Expires = exp
		a.Version = version + 1
		a.AuthFailed = false
		a.Models = validated
		a.ModelsAt = 0
		if len(validated) > 0 {
			a.ModelsAt = time.Now().Unix()
		}
		a.Balance, a.BalanceAt, a.Exhausted = nil, 0, false
		a.Spent, a.UnknownCharges = 0, 0
		a.Bills, a.Claim, a.Trusted = nil, nil, nil
		a.BillsAt, a.ClaimAt, a.SessionAt = 0, 0, 0
		a.RefreshErrors = nil
		a.LastAttempt = 0
		a.ResourceAttempts = nil
		a.RefreshError = ""
		return nil
	})
	if err != nil {
		// A disconnected commit may have succeeded. Never erase the active secret.
		if fresh, e := r.List(context.Background()); e == nil && (fresh[id] == nil || fresh[id].Ref != ref) {
			_ = r.Secrets.Delete(context.Background(), ref)
		}
		return id, err
	}
	if previous != "" {
		if err = r.RetryCleanup(ctx, id); err != nil {
			return id, rc.Fail(503, "previous_credential_cleanup_failed")
		}
	}
	return id, nil
}

// SetScheduling affects subsequent acquisitions only, including sticky sessions.
func (r *Runtime) SetScheduling(ctx context.Context, id string, policy Scheduling, expected string) error {
	return r.edit(ctx, id, func(a *Account) error {
		if expected == "" || expected != a.PolicyRevision() {
			return rc.Fail(409, "raccoon_policy_changed")
		}
		a.Scheduling = policy
		return nil
	})
}

func (a *Account) PolicyRevision() string {
	raw, _ := json.Marshal(a.Scheduling)
	sum := sha256.Sum256(append([]byte(a.ID+"/"+a.Ref+"/"), raw...))
	return hex.EncodeToString(sum[:])
}

func (r *Runtime) Control(ctx context.Context, id, action, label string) error {
	return r.edit(ctx, id, func(a *Account) error {
		switch action {
		case "groups-assigned":
			a.PendingGroups = nil
		case "enable", "clear-cooldown":
			if action == "enable" {
				if len(a.PendingGroups) > 0 {
					return rc.Fail(409, "group_required")
				}
				if a.Version == 0 {
					return rc.Fail(409, "authorization_required")
				}
				a.enable()
			} else {
				a.Cooling = 0
				a.Consecutive, a.Backoff = 0, 0
			}
		case "disable":
			a.Enabled = false
			a.DisabledReason, a.DisabledAt = "manual", time.Now().Unix()
			a.RecoveryCheckedAt, a.RecoveryError, a.RestrictionCode = 0, "", ""
		case "label":
			if len(label) > 200 {
				return rc.Fail(400, "invalid_label")
			}
			a.Label = label
		default:
			return rc.Fail(400, "unsupported_account_action")
		}
		return nil
	})
}
func (r *Runtime) Delete(ctx context.Context, id string, cleanup func() error) error {
	var ref string
	err := r.change(ctx, func(s *state) error {
		a := s.Accounts[id]
		if a == nil {
			return rc.Fail(404, "account_not_found")
		}
		if len(a.Leases) > 0 {
			return rc.Fail(409, "account_busy")
		}
		a.Enabled = false
		a.Deleted = true
		ref = a.Ref
		for k, b := range s.Bindings {
			if b.ID == id {
				delete(s.Bindings, k)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err = cleanup(); err != nil {
		return err
	}
	if err = r.RetryCleanup(ctx, id); err != nil {
		return rc.Fail(503, "credential_cleanup_failed")
	}
	if ref != "" {
		err = r.Secrets.Delete(ctx, ref)
	}
	if err != nil && !errors.Is(err, credentialstore.ErrNotFound) {
		return rc.Fail(503, "credential_cleanup_failed")
	}
	return r.change(ctx, func(s *state) error {
		if a := s.Accounts[id]; a != nil && a.Deleted && a.Ref == ref {
			delete(s.Accounts, id)
		}
		return nil
	})
}

// Keep ordinary rate limits separate. An in-flight rejection cannot opt an
// account into automatic recovery after the administrator manually stopped it.
func (a *Account) limit(f *rc.Failure, now int64) {
	if f.Code == "account_restricted" {
		if a.Enabled || a.DisabledReason == "account_restricted" {
			a.Enabled = false
			a.DisabledReason, a.DisabledAt = f.Code, now
			a.RestrictionCode = f.RestrictionCode
			a.RecoveryCheckedAt, a.RecoveryError = 0, ""
			a.LimitUntil = max(a.LimitUntil, f.RetryAt)
		}
		return
	}
	a.LimitUntil = max(a.LimitUntil, now+60, f.RetryAt)
}

func (a *Account) rejectAuthorization() {
	a.AuthFailed = true
	a.AuthRevision++
}

// EffectiveBalance is unavailable if a paid request has no reliable cost.
func (a *Account) EffectiveBalance() *float64 {
	if a.Balance == nil || a.UnknownCharges > 0 {
		return nil
	}
	v := max(0, *a.Balance-a.Spent)
	return &v
}

func (a *Account) Free(model string) bool {
	for _, m := range a.Models {
		if m.Name == model {
			return m.Rate != nil && *m.Rate == 0
		}
	}
	return false
}

func (a *Account) Reason(model string) string {
	now := time.Now().Unix()
	switch {
	case a.Deleted:
		return "deletion_pending"
	case len(a.PendingGroups) > 0:
		return "group_required"
	case !a.Enabled:
		return "disabled"
	case a.AuthFailed || a.Expires <= now:
		return "authorization_required"
	case a.LimitUntil > now:
		return "account_restricted"
	case a.Cooling > now:
		return "cooldown"
	case len(a.Models) == 0:
		return "catalog_required"
	}
	// The aggregate state must have at least one model that can actually
	// be served, including when only free models are affordable.
	balance := a.EffectiveBalance()
	reason := "model_not_found"
	for _, m := range a.Models {
		if model != "" && m.Name != model {
			continue
		}
		if slices.Contains(a.Scheduling.DisabledModels, m.Name) {
			if reason == "model_not_found" {
				reason = "model_disabled"
			}
			continue
		}
		reserve := a.Scheduling.ReserveCredits
		if (a.Exhausted || a.Balance != nil && *a.Balance <= a.Spent || reserve != nil && *reserve > 0 && (balance == nil || *balance <= *reserve)) && (m.Rate == nil || *m.Rate != 0) {
			if reason == "model_not_found" || reason == "model_disabled" {
				reason = "insufficient_balance"
				if !a.Exhausted && reserve != nil && *reserve > 0 {
					reason = "reserve_credits"
				}
			}
			continue
		}
		if a.Blocked[m.Name] > now {
			reason = "model_rate_limited"
			continue
		}
		return ""
	}
	return reason
}
func (r *Runtime) Client(ctx context.Context, a *Account, purpose string) (rc.Client, error) {
	rec, err := r.Secrets.Load(ctx, a.Ref)
	var c rc.Credential
	if err != nil || rec.Generation != a.Version || json.Unmarshal(rec.Payload, &c) != nil {
		return rc.Client{}, rc.Fail(503, "credential_unavailable")
	}
	if id, _, e := c.Identity(time.Now()); e != nil || id != a.ID {
		return rc.Client{}, rc.Fail(503, "authorization_required")
	}
	httpClient, err := r.Transport(ctx, a.ID, purpose)
	if err != nil || httpClient == nil {
		return rc.Client{}, rc.Fail(503, "proxy_unavailable")
	}
	return rc.Client{HTTP: httpClient, Credential: c}, nil
}

// Refresh does not hold an authority transaction during a network operation.
// Reauthorization or deletion invalidates stale callbacks.
func (r *Runtime) Refresh(ctx context.Context, id, resource string, includeDisabled bool) error {
	if !slices.Contains([]string{"models", "balance", "credential", "tasks", "usage", "session"}, resource) {
		return rc.Fail(400, "unsupported_resource")
	}
	var account Account
	refreshKey := "refresh/" + resource
	err := r.edit(ctx, id, func(a *Account) error {
		if a.Version == 0 {
			return rc.Fail(409, "authorization_required")
		}
		if !includeDisabled && !a.Enabled {
			return rc.Fail(409, "account_disabled")
		}
		if a.LimitUntil > time.Now().Unix() {
			return rc.Fail(429, "account_restricted")
		}
		if resource != "credential" && a.AuthFailed && (resource == "usage" || resource == "tasks" || resource == "session") {
			return rc.Fail(409, "authorization_required")
		}
		if a.Leases[refreshKey] > 0 || resource == "balance" && a.InFlight() > 0 {
			return rc.Fail(409, "account_busy")
		}
		a.LastAttempt = time.Now().Unix()
		if a.ResourceAttempts == nil {
			a.ResourceAttempts = make(map[string]int64)
		}
		a.ResourceAttempts[resource] = a.LastAttempt
		a.Leases[refreshKey] = a.LastAttempt + 120
		account = *a
		return nil
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	client, err := r.Client(ctx, &account, "collection")
	var models []rc.Model
	var balance float64
	var bills []rc.Bill
	var claim rc.Claim
	var trusted bool
	if err == nil {
		switch resource {
		case "balance":
			balance, err = client.Balance(ctx)
		case "usage":
			bills, err = client.Bills(ctx)
		case "tasks":
			claim, err = client.DailyClaim(ctx)
		case "session":
			trusted, err = client.CheckSession(ctx)
		default:
			models, err = client.Catalog(ctx)
		}
	}
	end, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	commit := r.edit(end, id, func(a *Account) error {
		if a.Ref != account.Ref || a.Leases[refreshKey] != account.Leases[refreshKey] {
			return rc.Fail(409, "account_changed")
		}
		delete(a.Leases, refreshKey)
		// Do not clear a debit which raced a balance fetch.
		if err == nil && resource == "balance" && (a.ChargeRevision != account.ChargeRevision || a.InFlight() > 0) {
			err = rc.Fail(409, "account_busy")
		}
		if a.RefreshErrors == nil {
			a.RefreshErrors = make(map[string]string)
		}
		if err != nil {
			f := Failure(err)
			a.RefreshError = f.Code
			a.RefreshErrors[resource] = f.Code
			if f.Code == "rate_limited" || f.Code == "account_restricted" {
				a.limit(f, time.Now().Unix())
			}
			if a.RefreshError == "authorization_required" {
				a.rejectAuthorization()
			}
			return nil
		}
		// A catalog read is not permission to undo a concurrent rejection.
		// Only an explicit credential check started after it can recover.
		if resource == "credential" && a.AuthRevision == account.AuthRevision {
			a.AuthFailed = false
		}
		a.clearRefreshError(resource)
		now := time.Now().Unix()
		switch resource {
		case "usage":
			a.Bills, a.BillsAt = bills, now
		case "tasks":
			a.Claim, a.ClaimAt = &claim, now
		case "session":
			a.Trusted, a.SessionAt = &trusted, now
		case "balance":
			a.Spent, a.UnknownCharges = 0, 0
			a.Balance = &balance
			a.BalanceAt = time.Now().Unix()
			a.Exhausted = balance <= 0
		default:
			a.Models = models
			a.ModelsAt = time.Now().Unix()
		}
		return nil
	})
	if commit != nil {
		return commit
	}
	return err
}
func (a *Account) clearRefreshError(resource string) {
	delete(a.RefreshErrors, resource)
	a.RefreshError = ""
	for _, k := range []string{"credential", "models", "balance", "usage", "tasks", "session"} {
		if a.RefreshErrors[k] != "" {
			a.RefreshError = a.RefreshErrors[k]
			break
		}
	}
}

func Failure(err error) *rc.Failure {
	var f *rc.Failure
	if errors.As(err, &f) {
		return f
	}
	if errors.Is(err, rc.ErrExpired) || errors.Is(err, rc.ErrCredential) {
		return rc.Fail(400, err.Error())
	}
	return rc.Fail(503, "raccoon_store_unavailable")
}
