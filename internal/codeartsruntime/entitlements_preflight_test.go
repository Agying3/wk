package codeartsruntime

import (
	"context"
	"errors"
	"testing"

	"workbuddy2api/internal/providers/codearts"
)

func TestCodeArtsPeriodicClaimHonorsFreshPreflightLifecycle(t *testing.T) {
	for _, status := range []string{"CLAIMED", "CONFIRMED", "CONSUMED"} {
		t.Run(status, func(t *testing.T) {
			ctx := context.Background()
			r, f := rightsRuntime(t)
			enableAutomaticRights(t, r)
			lists := 0
			f.beforeList = func() {
				lists++
				if lists == 2 {
					// Another client advanced the lifecycle after collection. The
					// claimable boolean has not caught up in the fresh preflight.
					f.activityStatus = status
				}
			}
			if err := r.RefreshDueEntitlements(ctx); !errors.Is(err, ErrEntitlements) {
				t.Fatal("fresh lifecycle did not reject the pending claim", err)
			}
			if lists != 2 || f.writes.Load() != 0 || f.confirms.Load() != 0 {
				t.Fatalf("fresh %s preflight sent a reward: lists=%d claim=%d confirm=%d", status, lists, f.writes.Load(), f.confirms.Load())
			}
			state, err := r.Entitlements(ctx, "ca_a")
			if err != nil || state.Tasks["claim/57"].Status != "failed" || state.Activities == nil || len(state.Activities.Activities) != 1 || state.Activities.Activities[0].Status != status {
				t.Fatal("rejected preflight did not retain its latest observed lifecycle", err)
			}
		})
	}
}

type rightsActivityTypeFixture struct {
	*rightsFixture
	activityType string
}

func TestCodeArtsPeriodicClaimRechecksFreshActivityType(t *testing.T) {
	ctx := context.Background()
	r, f := rightsRuntime(t)
	enableAutomaticRights(t, r)
	protocol := &rightsActivityTypeFixture{rightsFixture: f, activityType: codearts.ActivityTypeDailyLogin}
	lists := 0
	f.beforeList = func() {
		lists++
		if lists == 2 {
			protocol.activityType = "OTHER_ACTIVITY"
		}
	}
	r.opts.ProtocolFactory = func(context.Context, string, string) (Protocol, error) { return protocol, nil }
	if err := r.RefreshDueEntitlements(ctx); !errors.Is(err, ErrEntitlements) {
		t.Fatal("fresh non-daily activity was not rejected", err)
	}
	if lists != 2 || f.writes.Load() != 0 || f.confirms.Load() != 0 {
		t.Fatalf("automatic claim used an outdated activity type: lists=%d claim=%d confirm=%d", lists, f.writes.Load(), f.confirms.Load())
	}
}

func (f *rightsActivityTypeFixture) ListActivities(ctx context.Context, credential codearts.Credential) (codearts.ActivityCatalog, error) {
	catalog, err := f.rightsFixture.ListActivities(ctx, credential)
	for i := range catalog.Activities {
		catalog.Activities[i].Type = f.activityType
	}
	return catalog, err
}

func TestCodeArtsManualClaimPreflightPreservesOtherActivityTypes(t *testing.T) {
	for _, activityType := range []string{codearts.ActivityTypeDailyLogin, "OTHER_ACTIVITY"} {
		for _, tc := range []struct {
			status  string
			allowed bool
		}{
			{status: "CLAIMED"},
			{status: "CONFIRMED"},
			{status: "CONSUMED"},
			{status: "AVAILABLE", allowed: true},
			{status: "UNRECOGNIZED", allowed: true},
			{status: "", allowed: true},
		} {
			t.Run(activityType+"/"+tc.status, func(t *testing.T) {
				ctx := context.Background()
				r, f := rightsRuntime(t)
				f.activityStatus = tc.status
				protocol := &rightsActivityTypeFixture{rightsFixture: f, activityType: activityType}
				r.opts.ProtocolFactory = func(context.Context, string, string) (Protocol, error) { return protocol, nil }
				_, err := r.RunReward(ctx, "ca_a", "claim", 57)
				if tc.allowed {
					if err != nil || f.writes.Load() != 1 {
						t.Fatal("manual claim gained an automatic-only type restriction", err)
					}
				} else if !errors.Is(err, ErrEntitlements) || f.writes.Load() != 0 {
					t.Fatal("manual claim ignored an explicit pending/completed lifecycle", err)
				}
			})
		}
	}
}
