package server

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	rc "workbuddy2api/internal/providers/raccoon"
)

func TestRaccoonPacedRenewalCancelledBeforeIntent(t *testing.T) {
	rt, id := renewableRaccoon(t)
	ctx := t.Context()
	if err := rt.Control(ctx, id, "enable", ""); err != nil {
		t.Fatal(err)
	}
	sends, waits := 0, 0
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		return &http.Client{Transport: raccoonStub(func(*http.Request) (*http.Response, error) { sends++; return nil, errors.New("unexpected dispatch") })}, nil
	}
	old, err := rt.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	err = rt.RenewPaced(ctx, id, true, func(context.Context) error { waits++; return context.Canceled })
	if !errors.Is(err, context.Canceled) {
		t.Fatal("wait failure was lost", err)
	}
	current, err := rt.Get(ctx, id)
	if err != nil || waits != 1 || sends != 0 || current.Ref != old.Ref || current.Version != old.Version || current.RenewAttempt != "" || current.RenewError != "" {
		t.Fatal("cancelled pacing spent an intent or dispatched")
	}
}

func TestRaccoonPacedRecoveryRechecksAfterWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rt, id, _ := raccoonRegressionFixture(t)
		rt.RecoveryInterval = time.Minute
		restrictRaccoon(t, rt, id, "")
		waits, sends := 0, 0
		rt.Transport = func(context.Context, string, string) (*http.Client, error) {
			return &http.Client{Transport: raccoonStub(func(*http.Request) (*http.Response, error) {
				sends++
				return mockRaccoonResponse(200, recoveryStream("free"))
			})}, nil
		}
		time.Sleep(time.Minute)
		err := rt.CheckRecoveryPaced(ctx, id, func(context.Context) error {
			waits++
			return rt.Control(ctx, id, "disable", "operator")
		})
		if err != nil {
			t.Fatal(err)
		}
		a, err := rt.Get(ctx, id)
		if err != nil || a.Enabled || len(a.Leases) != 0 || sends != 0 || waits != 1 {
			t.Fatal("changed account checked or enabled")
		}
	})
}

func TestRaccoonQueuedRenewalIsNeverOrdinaryRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rt, id := renewableRaccoon(t)
		if err := rt.Control(ctx, id, "enable", ""); err != nil {
			t.Fatal(err)
		}
		before, err := rt.Get(ctx, id)
		if err != nil || before.RenewDue(time.Now()) {
			t.Fatal("initial snapshot", err)
		}
		time.Sleep(51 * time.Minute)
		calls := 0
		rt.Transport = func(context.Context, string, string) (*http.Client, error) {
			calls++
			return nil, errors.New("synthetic proxy unavailable")
		}
		read, err := rt.RefreshQueued(ctx, before, "balance", false, nil)
		if err == nil || read.Ordinary || calls != 1 {
			t.Fatalf("exchange retried as ordinary read: %v %d %v", read.Ordinary, calls, err)
		}
		before.Version++
		if read, err = rt.RefreshQueued(ctx, before, "balance", false, nil); err == nil || read.Ordinary || calls != 1 {
			t.Fatal("replacement was not fenced")
		}
	})
}

func TestRaccoonQueuedRecoveryRetainsFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rt, id, _ := raccoonRegressionFixture(t)
		rt.RecoveryInterval = time.Minute
		restrictRaccoon(t, rt, id, "")
		time.Sleep(time.Minute)
		a, err := rt.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		rt.Transport = func(context.Context, string, string) (*http.Client, error) {
			return nil, errors.New("synthetic proxy unavailable")
		}
		if err := rt.CheckRecoveryQueued(ctx, a, nil); err == nil {
			t.Fatal("failed recovery reported success")
		}
		after, err := rt.Get(ctx, id)
		if err != nil || after.Enabled || after.RecoveryError == "" || len(after.Leases) > 0 {
			t.Fatal("recovery state not persisted", err)
		}
	})
}

func TestRaccoonPacedRecoveryCatalogAndChat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rt, id, _ := raccoonRegressionFixture(t)
		rt.RecoveryInterval = time.Minute
		restrictRaccoon(t, rt, id, "")
		waits, sends := 0, 0
		rt.Transport = func(context.Context, string, string) (*http.Client, error) {
			return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
				sends++
				if waits != sends {
					t.Fatal("requests not individually paced")
				}
				if sends == 1 {
					return mockRaccoonResponse(422, "{}")
				}
				if req.URL.Path == rc.CatalogPath {
					return mockRaccoonResponse(200, testRaccoonCatalog)
				}
				return mockRaccoonResponse(200, recoveryStream("free"))
			})}, nil
		}
		for range 2 {
			time.Sleep(time.Minute)
			if err := rt.CheckRecoveryPaced(ctx, id, func(context.Context) error { waits++; return nil }); err != nil {
				t.Fatal(err)
			}
		}
		a, err := rt.Get(ctx, id)
		if err != nil || !a.Enabled || len(a.Leases) != 0 || sends != 3 || waits != 3 {
			t.Fatalf("invalid recovery waits=%d sends=%d err=%v", waits, sends, err)
		}
	})
}
