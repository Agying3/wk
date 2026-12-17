package collectionservice

import (
	"context"
	"time"

	"workbuddy2api/internal/collection"
	"workbuddy2api/internal/lifecycle"
	rr "workbuddy2api/internal/raccoonruntime"
)

// ScheduleRaccoon runs on the background owner. Only an actual refresh
// advances the resource clock, so a rejected job is due on the next tick.
func ScheduleRaccoon(ctx context.Context, rt *rr.Runtime, manager *collection.Manager, a *rr.Account, now time.Time) error {
	run := func(fn func() error) error {
		if collection.TaskAdmitted(ctx) {
			return fn()
		}
		done, err := lifecycle.Default.EnterContext(ctx)
		if err != nil {
			return err
		}
		defer done()
		return fn()
	}
	if a.RenewAttempt != "" || a.RenewDue(now) {
		return run(func() error { return rt.RenewQueued(ctx, a, false, requestPacer(manager)) })
	}
	if a.NextRecoveryAt > 0 && a.NextRecoveryAt <= now.Unix() {
		return run(func() error {
			if collection.TaskAdmitted(ctx) {
				return rt.CheckRecoveryQueued(ctx, a, requestPacer(manager))
			}
			return rt.CheckRecoveryPaced(ctx, a.ID, requestPacer(manager))
		})
	}
	settings := collection.DefaultSettings()
	if manager != nil {
		settings = manager.Settings()
	}
	if !settings.Automatic || settings.RaccoonMode == "off" || (settings.RaccoonMode != "shared" && rt.AutoInterval <= 0) ||
		!a.Enabled || a.Deleted || a.AuthFailed || a.Expires <= now.Unix() || a.LimitUntil > now.Unix() {
		return nil
	}
	due := func(name string) bool {
		interval := rt.AutoInterval
		if settings.RaccoonMode == "shared" && name != "session" {
			interval = time.Duration(settings.Intervals[name]) * time.Second
		}
		last := a.ResourceAttempts[name]
		// Older snapshots only stored the most recent account-wide attempt.
		if a.ResourceAttempts == nil {
			last = a.LastAttempt
		}
		return interval > 0 && a.Leases["refresh/"+name] == 0 && (last == 0 || now.Sub(time.Unix(last, 0)) >= interval)
	}
	refresh := func(name string) error {
		return run(func() error {
			if manager != nil {
				_, err := rt.RefreshQueued(ctx, a, name, false, manager.WaitRequest)
				return err
			}
			return rt.Refresh(ctx, a.ID, name, false)
		})
	}
	stop := func(err error) bool {
		if err == nil {
			return false
		}
		f := rr.Failure(err)
		return ctx.Err() != nil || f.Code == "authorization_required" || f.Status == 429
	}
	if rt.CheckSession && due("session") && stop(refresh("session")) {
		return nil
	}
	uid := "raccoon/" + a.ID
	var resources []string
	for _, name := range []string{"models", "balance", "usage", "tasks"} {
		if name == "usage" && !rt.CollectBills || name == "tasks" && !rt.CollectClaim || !due(name) {
			continue
		}
		if manager == nil {
			if stop(refresh(name)) {
				break
			}
			continue
		}
		if !manager.Snapshot(uid, name).CanSchedule() {
			continue
		}
		resources = append(resources, name)
	}
	if len(resources) == 0 {
		return nil
	}
	_, err := manager.SubmitContext(ctx, collection.Request{UIDs: []string{uid}, Resources: resources, Source: "scheduled"})
	return err
}

func requestPacer(manager *collection.Manager) func(context.Context) error {
	if manager == nil {
		return nil
	}
	return manager.WaitRequest
}

// EnqueueRaccoon keeps the scan free of network operations. Snapshot identity
// only fences replacement; all eligibility, intent and clocks are read again.
func EnqueueRaccoon(ctx context.Context, rt *rr.Runtime, manager *collection.Manager, a *rr.Account) error {
	if manager == nil {
		return ScheduleRaccoon(ctx, rt, nil, a, time.Now())
	}
	if a == nil {
		return nil
	}
	now := time.Now()
	settings := manager.Settings()
	needed := a.RenewAttempt != "" || a.RenewDue(now) || a.NextRecoveryAt > 0 && a.NextRecoveryAt <= now.Unix()
	if !needed {
		for _, resource := range []string{"models", "balance", "usage", "tasks"} {
			if raccoonResourceDue(rt, settings, a, resource, now) && manager.Snapshot("raccoon/"+a.ID, resource).CanSchedule() {
				needed = true
				break
			}
		}
		if rt.CheckSession && raccoonResourceDue(rt, settings, a, "session", now) {
			needed = true
		}
	}
	if !needed {
		return nil
	}
	id, ref, version := a.ID, a.Ref, a.Version
	_, err := manager.EnqueueTask(ctx, collection.TaskRequest{UID: "raccoon/" + id, Kind: "schedule", Timeout: 2 * time.Minute, Run: func(work context.Context) error {
		current, err := rt.Get(work, id)
		if err != nil {
			return err
		}
		if current.Ref != ref || current.Version != version {
			return nil
		}
		return ScheduleRaccoon(work, rt, manager, current, time.Now())
	}})
	return err
}

// Recheck at resource dispatch, after any account queue wait. New renewal and
// recovery work wins over ordinary resources even if it appeared after scanning.
func raccoonResourceDue(rt *rr.Runtime, settings collection.Settings, a *rr.Account, name string, now time.Time) bool {
	if !settings.Automatic || settings.RaccoonMode == "off" || !a.Enabled || a.Deleted || a.AuthFailed || a.Expires <= now.Unix() || a.LimitUntil > now.Unix() || a.RenewAttempt != "" || a.RenewDue(now) || a.NextRecoveryAt > 0 && a.NextRecoveryAt <= now.Unix() {
		return false
	}
	if name == "usage" && !rt.CollectBills || name == "tasks" && !rt.CollectClaim {
		return false
	}
	interval := rt.AutoInterval
	if settings.RaccoonMode == "shared" && name != "session" {
		interval = time.Duration(settings.Intervals[name]) * time.Second
	}
	last := a.ResourceAttempts[name]
	if a.ResourceAttempts == nil {
		last = a.LastAttempt
	}
	return interval > 0 && a.Leases["refresh/"+name] == 0 && (last == 0 || now.Sub(time.Unix(last, 0)) >= interval)
}
