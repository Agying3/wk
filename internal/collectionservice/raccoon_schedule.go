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
	run := func(paced bool, fn func() error) error {
		if paced && manager != nil {
			if err := manager.WaitRequest(ctx); err != nil {
				return err
			}
		}
		done, err := lifecycle.Default.EnterContext(ctx)
		if err != nil {
			return err
		}
		defer done()
		return fn()
	}
	if a.RenewAttempt != "" || a.RenewDue(now) {
		return run(a.RenewAttempt == "", func() error { return rt.Renew(ctx, a.ID, false) })
	}
	if a.NextRecoveryAt > 0 && a.NextRecoveryAt <= now.Unix() {
		return run(true, func() error { return rt.CheckRecovery(ctx, a.ID) })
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
		return run(false, func() error {
			if manager != nil {
				return rt.RefreshPaced(ctx, a.ID, name, false, manager.WaitRequest)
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
	_, err := manager.Submit(collection.Request{UIDs: []string{uid}, Resources: resources, Source: "scheduled"})
	return err
}
