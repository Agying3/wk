package codeartsruntime

import (
	"context"
	"errors"
	"strconv"
	"time"
	"workbuddy2api/internal/providers/codearts"
)

var ErrEntitlements = errors.New("CodeArts entitlement operation requires verification")

var errEntitlementsInactive = errors.New("CodeArts automatic entitlement operation is no longer enabled")

type EntitlementSettings struct {
	Enabled         bool `json:"enabled"`
	IntervalSeconds int  `json:"interval_seconds"`
	AutoClaim       bool `json:"auto_claim"`
}
type RewardTask struct {
	Kind               string                  `json:"kind"`
	CampaignID         int64                   `json:"campaign_id,omitempty"`
	Status             string                  `json:"status"`
	AttemptID          string                  `json:"attempt_id"`
	UpdatedAt          time.Time               `json:"updated_at"`
	NextClaimNotBefore time.Time               `json:"next_claim_not_before,omitempty"`
	ErrorCode          string                  `json:"error_code,omitempty"`
	Claim              *codearts.ActivityClaim `json:"claim,omitempty"`
}
type EntitlementState struct {
	Status      string                    `json:"status"`
	LastAttempt time.Time                 `json:"last_attempt"`
	LastSuccess time.Time                 `json:"last_success"`
	NextRefresh time.Time                 `json:"next_refresh"`
	ErrorCode   string                    `json:"error_code"`
	Snapshot    *codearts.AccountSnapshot `json:"snapshot"`
	Activities  *codearts.ActivityCatalog `json:"activities"`
	Settings    EntitlementSettings       `json:"settings"`
	LastTask    *RewardTask               `json:"last_task,omitempty"`
	Tasks       map[string]RewardTask     `json:"tasks,omitempty"`
}
type entitlementIntent struct {
	AttemptID  string    `json:"attempt_id"`
	Kind       string    `json:"kind"`
	CampaignID int64     `json:"campaign_id"`
	Phase      string    `json:"phase"`
	Deadline   time.Time `json:"deadline"`
}
type entitlementProtocol interface {
	FetchAccountSnapshot(context.Context, codearts.Credential) (codearts.AccountSnapshot, error)
	ListActivities(context.Context, codearts.Credential) (codearts.ActivityCatalog, error)
	ClaimActivity(context.Context, codearts.Credential, int64) (codearts.ActivityClaim, error)
	ConfirmActivity(context.Context, codearts.Credential, int64) (codearts.ActivityConfirmation, error)
	ClaimBenefit(context.Context, codearts.Credential) (codearts.BenefitClaim, error)
}

func entitlementView(a *accountRecord) EntitlementState {
	out := a.Entitlements
	if out.Status == "" {
		out.Status = "unknown"
	}
	if out.Settings.IntervalSeconds == 0 {
		out.Settings.IntervalSeconds = 3600
	}
	if a.EntitlementTask != nil {
		out.Status = "running"
	}
	return out
}
func (r *Runtime) Entitlements(ctx context.Context, id string) (EntitlementState, error) {
	s, err := r.view(ctx)
	if err != nil {
		return EntitlementState{}, err
	}
	a := s.Accounts[id]
	if a == nil || a.DeletedAt != nil {
		return EntitlementState{}, ErrNotFound
	}
	return entitlementView(a), nil
}
func (r *Runtime) ConfigureEntitlements(ctx context.Context, id string, settings EntitlementSettings) error {
	if settings.IntervalSeconds < 60 || settings.IntervalSeconds > 86400 {
		return ErrEntitlements
	}
	if err := r.start(); err != nil {
		return err
	}
	defer r.end()
	return r.update(ctx, func(s *runtimeState) error {
		a := s.Accounts[id]
		if a == nil || a.DeletedAt != nil {
			return ErrNotFound
		}
		if handoffBlocks(a) {
			return ErrHandoff
		}
		a.Entitlements.Settings = settings
		a.Entitlements.NextRefresh = time.Time{}
		return nil
	})
}
func rewardKey(kind string, id int64) string {
	if kind == "confirm" {
		kind = "claim"
	}
	return kind + "/" + strconv.FormatInt(id, 10)
}

func automaticEntitlementAllowed(a *accountRecord, reward bool) bool {
	return a != nil && a.DeletedAt == nil && a.Enabled && a.Entitlements.Settings.Enabled && (!reward || a.Entitlements.Settings.AutoClaim)
}

// recoverExpiredEntitlementIntent must run in the authority transaction that
// retires the intent. Credential changes and handoffs must preserve the same
// uncertain-write guard as a subsequent entitlement operation.
func recoverExpiredEntitlementIntent(a *accountRecord, now time.Time) error {
	old := a.EntitlementTask
	if old == nil {
		return nil
	}
	if now.Before(old.Deadline) {
		return ErrBusy
	}
	if old.Phase != "checking" {
		if old.Kind != "claim" && old.Kind != "confirm" && old.Kind != "benefit" {
			return ErrEntitlements
		}
		key := rewardKey(old.Kind, old.CampaignID)
		task, exists := a.Entitlements.Tasks[key]
		if !exists && len(a.Entitlements.Tasks) >= 1000 {
			return ErrEntitlements
		}
		if !exists && a.Entitlements.LastTask != nil && rewardKey(a.Entitlements.LastTask.Kind, a.Entitlements.LastTask.CampaignID) == key {
			task = *a.Entitlements.LastTask
		}
		task.Kind = old.Kind
		task.CampaignID = old.CampaignID
		task.Status = "unknown"
		task.AttemptID = old.AttemptID
		task.UpdatedAt = now
		task.NextClaimNotBefore = time.Time{}
		task.ErrorCode = "outcome_uncertain"
		if a.Entitlements.Tasks == nil {
			a.Entitlements.Tasks = map[string]RewardTask{}
		}
		a.Entitlements.Tasks[key] = task
		a.Entitlements.LastTask = &task
	}
	a.EntitlementTask = nil
	return nil
}

func rewardAwaitingConfirmation(task RewardTask) bool {
	return task.Status == "awaiting_confirmation" && task.Claim != nil && task.Claim.RequiresConfirmation != nil && *task.Claim.RequiresConfirmation
}

func activityAllowsClaim(activity codearts.Activity) bool {
	// Lifecycle fields are independent of claimable and may be more current.
	return activity.Status != "CLAIMED" && activity.Status != "CONFIRMED" && activity.Status != "CONSUMED" && activity.Claimable != nil && *activity.Claimable
}

func automaticActivityOperation(state EntitlementState, activity codearts.Activity, now time.Time) string {
	if activity.Type != codearts.ActivityTypeDailyLogin {
		return ""
	}
	task := state.Tasks[rewardKey("claim", activity.CampaignID)]
	if rewardAwaitingConfirmation(task) {
		return "confirm"
	}
	if task.Status == "unknown" || task.Status == "verification_required" || task.Status == "awaiting_confirmation" || now.Before(task.NextClaimNotBefore) {
		return ""
	}
	if task.Status == "claimed" && task.NextClaimNotBefore.IsZero() {
		return ""
	}
	if !activityAllowsClaim(activity) {
		return ""
	}
	return "claim"
}

// A persisted sending intent is never replayed after a crash or lost response.
func (r *Runtime) beginEntitlement(ctx context.Context, id, kind string, campaign int64, automatic bool) (string, error) {
	attempt, err := randomID("rights_")
	if err != nil {
		return "", err
	}
	var blocked error
	err = r.update(ctx, func(s *runtimeState) error {
		a := s.Accounts[id]
		if a == nil || a.DeletedAt != nil {
			return ErrNotFound
		}
		if handoffBlocks(a) {
			return ErrHandoff
		}
		if automatic && (!automaticEntitlementAllowed(a, kind != "refresh") || kind == "refresh" && r.now().Before(a.Entitlements.NextRefresh)) {
			return errEntitlementsInactive
		}
		if err := recoverExpiredEntitlementIntent(a, r.now()); err != nil {
			return err
		}
		if kind != "refresh" {
			if len(a.Entitlements.Tasks) >= 1000 {
				if _, exists := a.Entitlements.Tasks[rewardKey(kind, campaign)]; !exists {
					blocked = ErrEntitlements
					return nil
				}
			}
			old := a.Entitlements.Tasks[rewardKey(kind, campaign)]
			if old.Status == "unknown" || old.Status == "verification_required" {
				blocked = ErrEntitlements
				return nil
			}
			if kind == "confirm" {
				if !rewardAwaitingConfirmation(old) {
					blocked = ErrEntitlements
					return nil
				}
			}
			if kind == "claim" && (old.Status == "awaiting_confirmation" || r.now().Before(old.NextClaimNotBefore)) {
				blocked = ErrEntitlements
				return nil
			}
			if kind == "benefit" && old.Status == "claimed" {
				blocked = ErrEntitlements
				return nil
			}
		}
		a.EntitlementTask = &entitlementIntent{AttemptID: attempt, Kind: kind, CampaignID: campaign, Phase: "checking", Deadline: r.now().Add(2 * time.Minute)}
		a.Entitlements.LastAttempt = r.now()
		return nil
	})
	if err == nil && blocked != nil {
		err = blocked
	}
	return attempt, err
}
func (r *Runtime) entitlementContext(ctx context.Context, id, attempt string, automatic, reward bool) (entitlementProtocol, codearts.Credential, *accountRecord, error) {
	cred, pub, err := r.credentialsSnapshotMode(ctx, id, !automatic)
	if err != nil {
		return nil, cred, nil, err
	}
	p, err := r.protocol(ctx, id, "entitlements")
	if err != nil {
		return nil, cred, pub, err
	}
	rights, ok := p.(entitlementProtocol)
	if !ok {
		return nil, cred, pub, ErrEntitlements
	}
	if err := r.checkEntitlementSend(ctx, id, attempt, pub, automatic, reward); err != nil {
		return nil, cred, pub, err
	}
	return rights, cred, pub, nil
}

// Recheck after credential/protocol setup and before each upstream call. The
// final reward admission below also checks these settings in the transaction
// that persists the sending intent, directly before the POST.
func (r *Runtime) checkEntitlementSend(ctx context.Context, id, attempt string, pub *accountRecord, automatic, reward bool) error {
	current, err := r.view(ctx)
	if err != nil {
		return err
	}
	a := current.Accounts[id]
	if !samePublication(a, pub) || a.EntitlementTask == nil || a.EntitlementTask.AttemptID != attempt {
		return ErrUnavailable
	}
	if handoffBlocks(a) {
		return ErrHandoff
	}
	if automatic && !automaticEntitlementAllowed(a, reward) {
		return errEntitlementsInactive
	}
	return ctx.Err()
}

func (r *Runtime) RefreshEntitlements(ctx context.Context, id string) (EntitlementState, error) {
	return r.refreshEntitlements(ctx, id, false)
}

func (r *Runtime) refreshEntitlements(ctx context.Context, id string, automatic bool) (EntitlementState, error) {
	if err := r.start(); err != nil {
		return EntitlementState{}, err
	}
	defer r.end()
	attempt, err := r.beginEntitlement(ctx, id, "refresh", 0, automatic)
	if err != nil {
		return EntitlementState{}, err
	}
	p, cred, pub, opErr := r.entitlementContext(ctx, id, attempt, automatic, false)
	var snapshot codearts.AccountSnapshot
	var catalog codearts.ActivityCatalog
	var snapshotErr, catalogErr error
	if opErr == nil {
		snapshot, snapshotErr = p.FetchAccountSnapshot(ctx, cred)
		if e := r.checkEntitlementSend(ctx, id, attempt, pub, automatic, false); e != nil {
			catalogErr = e
		} else {
			catalog, catalogErr = p.ListActivities(ctx, cred)
		}
		opErr = errors.Join(snapshotErr, catalogErr)
	}
	commit, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = r.update(commit, func(s *runtimeState) error {
		a := s.Accounts[id]
		if a == nil || a.DeletedAt != nil {
			return ErrNotFound
		}
		if a.EntitlementTask == nil || a.EntitlementTask.AttemptID != attempt {
			return ErrUnavailable
		}
		a.EntitlementTask = nil
		if pub != nil && !samePublication(a, pub) {
			opErr = ErrUnavailable
			return nil
		}
		if errors.Is(opErr, errEntitlementsInactive) {
			return nil
		}
		a.Entitlements.NextRefresh = r.now().Add(time.Duration(entitlementView(a).Settings.IntervalSeconds) * time.Second)
		if p != nil && snapshotErr == nil {
			a.Entitlements.Snapshot = &snapshot
		}
		if p != nil && catalogErr == nil {
			a.Entitlements.Activities = &catalog
			// Explicit activity states can resolve a lost reply. CLAIMED still
			// needs confirmation; only CONFIRMED/CONSUMED finish the reward. Mere
			// claimable=true never proves an unknown POST failed.
			for _, activity := range catalog.Activities {
				key := rewardKey("claim", activity.CampaignID)
				old, ok := a.Entitlements.Tasks[key]
				if !ok || old.Status != "unknown" && old.Status != "verification_required" && old.Status != "awaiting_confirmation" {
					continue
				}
				switch activity.Status {
				case "CLAIMED":
					// A pending claim proves that a lost claim POST took effect,
					// but cannot prove that a lost confirmation POST failed.
					if old.Kind == "confirm" && (old.Status == "unknown" || old.Status == "verification_required") {
						continue
					}
					old.Status = "awaiting_confirmation"
					claim := codearts.ActivityClaim{CampaignID: activity.CampaignID, Status: activity.Status, FetchedAt: catalog.FetchedAt}
					if old.Claim != nil {
						claim = *old.Claim
					}
					required := true
					claim.RequiresConfirmation = &required
					old.Claim = &claim
					old.NextClaimNotBefore = time.Time{}
				case "CONFIRMED", "CONSUMED":
					old.Status = "claimed"
					old.NextClaimNotBefore = r.now().Add(24 * time.Hour)
				default:
					continue
				}
				old.ErrorCode = ""
				old.UpdatedAt = r.now()
				a.Entitlements.Tasks[key] = old
				a.Entitlements.LastTask = &old
			}
		}
		if opErr != nil {
			a.Entitlements.Status = "stale"
			a.Entitlements.ErrorCode = "collection_failed"
		} else {
			a.Entitlements.Status = "ready"
			a.Entitlements.ErrorCode = ""
			a.Entitlements.LastSuccess = r.now()
		}
		return nil
	})
	if err != nil {
		return EntitlementState{}, err
	}
	out, readErr := r.Entitlements(commit, id)
	if readErr != nil {
		return out, readErr
	}
	return out, opErr
}

func (r *Runtime) RunReward(ctx context.Context, id, kind string, campaign int64) (RewardTask, error) {
	return r.runReward(ctx, id, kind, campaign, false)
}

func (r *Runtime) runReward(ctx context.Context, id, kind string, campaign int64, automatic bool) (RewardTask, error) {
	if kind != "claim" && kind != "confirm" && kind != "benefit" || kind != "benefit" && campaign <= 0 {
		return RewardTask{}, ErrEntitlements
	}
	if err := r.start(); err != nil {
		return RewardTask{}, err
	}
	defer r.end()
	attempt, err := r.beginEntitlement(ctx, id, kind, campaign, automatic)
	if err != nil {
		return RewardTask{}, err
	}
	task := RewardTask{Kind: kind, CampaignID: campaign, Status: "failed", AttemptID: attempt, UpdatedAt: r.now()}
	p, cred, pub, opErr := r.entitlementContext(ctx, id, attempt, automatic, true)
	var catalog *codearts.ActivityCatalog
	if opErr == nil && kind == "claim" {
		list, e := p.ListActivities(ctx, cred)
		opErr = e
		if e == nil {
			catalog = &list
			eligible := false
			for _, a := range list.Activities {
				if a.CampaignID == campaign && activityAllowsClaim(a) && (!automatic || a.Type == codearts.ActivityTypeDailyLogin) {
					eligible = true
				}
			}
			if !eligible {
				opErr = ErrEntitlements
			}
		}
	}
	sending := false
	if opErr == nil {
		opErr = r.update(ctx, func(s *runtimeState) error {
			a := s.Accounts[id]
			if !samePublication(a, pub) || handoffBlocks(a) || a.EntitlementTask == nil || a.EntitlementTask.AttemptID != attempt {
				return ErrUnavailable
			}
			if automatic && !automaticEntitlementAllowed(a, true) {
				return errEntitlementsInactive
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			a.EntitlementTask.Phase = "sending"
			// Credential setup can outlive the original checking deadline. The
			// bounded POST and its commit need their own recovery window.
			a.EntitlementTask.Deadline = r.now().Add(2 * time.Minute)
			return nil
		})
		if opErr == nil {
			sending = true
			switch kind {
			case "claim":
				var claim codearts.ActivityClaim
				claim, opErr = p.ClaimActivity(ctx, cred, campaign)
				if opErr == nil {
					task.Claim = &claim
					task.Status = "verification_required"
					if claim.RequiresConfirmation != nil {
						if *claim.RequiresConfirmation {
							task.Status = "awaiting_confirmation"
						} else {
							task.Status = "claimed"
							task.NextClaimNotBefore = r.now().Add(24 * time.Hour)
						}
					}
				}
			case "confirm":
				_, opErr = p.ConfirmActivity(ctx, cred, campaign)
				if opErr == nil {
					task.Status = "claimed"
					task.NextClaimNotBefore = r.now().Add(24 * time.Hour)
				}
			case "benefit":
				_, opErr = p.ClaimBenefit(ctx, cred)
				if opErr == nil {
					task.Status = "claimed"
				}
			}
		}
	}
	if opErr != nil {
		task.ErrorCode = "operation_failed"
		// The protocol marks uncertain writes explicitly. Definite rejections
		// stay retryable; unclassified errors remain conservative after a send.
		var protocolError *codearts.Error
		if sending && (!errors.As(opErr, &protocolError) || protocolError.UnknownResult) {
			task.Status = "unknown"
			task.ErrorCode = "outcome_uncertain"
		} else if kind == "confirm" {
			task.Status = "awaiting_confirmation"
		}
	}
	commit, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = r.update(commit, func(s *runtimeState) error {
		a := s.Accounts[id]
		if a == nil || a.DeletedAt != nil {
			return ErrNotFound
		}
		if a.EntitlementTask == nil || a.EntitlementTask.AttemptID != attempt {
			return ErrUnavailable
		}
		a.EntitlementTask = nil
		if pub != nil && !samePublication(a, pub) {
			return ErrUnavailable
		}
		if errors.Is(opErr, errEntitlementsInactive) {
			return nil
		}
		if a.Entitlements.Tasks == nil {
			a.Entitlements.Tasks = map[string]RewardTask{}
		}
		if kind == "confirm" && task.Claim == nil {
			task.Claim = a.Entitlements.Tasks[rewardKey(kind, campaign)].Claim
		}
		if len(a.Entitlements.Tasks) >= 1000 {
			if _, exists := a.Entitlements.Tasks[rewardKey(kind, campaign)]; !exists {
				return ErrEntitlements
			}
		}
		if catalog != nil {
			a.Entitlements.Activities = catalog
		}
		a.Entitlements.Tasks[rewardKey(kind, campaign)] = task
		a.Entitlements.LastTask = &task
		return nil
	})
	if err != nil {
		return task, err
	}
	return task, opErr
}

func (r *Runtime) RefreshDueEntitlements(ctx context.Context) error {
	if err := r.start(); err != nil {
		return err
	}
	defer r.end()
	s, err := r.view(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for id, a := range s.Accounts {
		if a.DeletedAt != nil || handoffBlocks(a) || !a.Enabled || !a.Entitlements.Settings.Enabled || r.now().Before(a.Entitlements.NextRefresh) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		done := func() {}
		if r.opts.ModelRefreshAdmission != nil {
			var ok bool
			done, ok = r.opts.ModelRefreshAdmission()
			if !ok {
				break
			}
			if done == nil {
				done = func() {}
			}
		}
		result, e := r.refreshEntitlements(ctx, id, true)
		if e == nil && result.Settings.AutoClaim && result.Activities != nil {
			for _, activity := range result.Activities.Activities {
				kind := automaticActivityOperation(result, activity, r.now())
				if kind == "" {
					continue
				}
				task, claimErr := r.runReward(ctx, id, kind, activity.CampaignID, true)
				if kind == "claim" && claimErr == nil && rewardAwaitingConfirmation(task) {
					_, claimErr = r.runReward(ctx, id, "confirm", activity.CampaignID, true)
				}
				if claimErr != nil && !errors.Is(claimErr, errEntitlementsInactive) {
					failures = append(failures, claimErr)
				}
			}
		}
		done()
		if e != nil && !errors.Is(e, errEntitlementsInactive) {
			failures = append(failures, e)
		}
	}
	return errors.Join(failures...)
}
