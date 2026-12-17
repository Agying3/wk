package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/collection"
	"workbuddy2api/internal/collectionservice"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

func waitRaccoonQueue(t *testing.T, manager *collection.Manager) []collection.Job {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		jobs, err := manager.List()
		if err != "" {
			t.Fatal(err)
		}
		finished := len(jobs) > 0
		for _, j := range jobs {
			if j.Status == "queued" || j.Status == "running" || j.Status == "cancelling" {
				finished = false
			}
		}
		if finished {
			return jobs
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("raccoon queue did not finish")
	return nil
}

func raccoonJobManager(t *testing.T, rt *rr.Runtime) *collection.Manager {
	t.Helper()
	manager, err := collectionservice.NewMaintenanceExecutor(rt, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	cfg := manager.Settings()
	cfg.RequestsPerSecond = 20
	if err := manager.Configure(cfg); err != nil {
		t.Fatal(err)
	}
	return manager
}

func TestRaccoonQueuedSessionStopsOnlyForRequiredConditions(t *testing.T) {
	for _, status := range []int{401, 429, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			rt, id, _ := raccoonRegressionFixture(t)
			rt.CheckSession, rt.AutoInterval = true, time.Minute
			var session, balance atomic.Int32
			rt.Transport = func(context.Context, string, string) (*http.Client, error) {
				return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case rc.UserInfoPath:
						session.Add(1)
						return mockRaccoonResponse(status, `{"error":"synthetic"}`)
					case rc.BalancePath:
						balance.Add(1)
						return mockRaccoonResponse(200, `{"data":{"available_points":1}}`)
					case rc.CatalogPath:
						return mockRaccoonResponse(200, testRaccoonCatalog)
					default:
						t.Errorf("unexpected path %s", req.URL.Path)
						return mockRaccoonResponse(500, `{}`)
					}
				})}, nil
			}
			manager := raccoonJobManager(t, rt)
			a, err := rt.Get(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if err := collectionservice.EnqueueRaccoon(t.Context(), rt, manager, a); err != nil {
				t.Fatal(err)
			}
			waitRaccoonQueue(t, manager)
			want := int32(0)
			if status == 500 {
				want = 1
			}
			if session.Load() != 1 || balance.Load() != want {
				t.Fatalf("session=%d balance=%d want=%d", session.Load(), balance.Load(), want)
			}
		})
	}
}

func TestRaccoonSlowSessionDoesNotBlockScanningOtherAccounts(t *testing.T) {
	rt, first, _ := raccoonRegressionFixture(t)
	second, err := rt.Import(t.Context(), fakeRaccoon("jobs-second"), "second", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Control(t.Context(), second, "enable", ""); err != nil {
		t.Fatal(err)
	}
	rt.CheckSession, rt.AutoInterval = true, time.Minute
	started := make(chan string, 5)
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	rt.Transport = func(_ context.Context, id, _ string) (*http.Client, error) {
		return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case rc.UserInfoPath:
				started <- id
				if id == first {
					select {
					case <-release:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				}
				return mockRaccoonResponse(200, `{"data":{"trusted_device":true}}`)
			case rc.CatalogPath:
				return mockRaccoonResponse(200, testRaccoonCatalog)
			case rc.BalancePath:
				return mockRaccoonResponse(200, `{"data":{"available_points":1}}`)
			}
			return mockRaccoonResponse(500, `{}`)
		})}, nil
	}
	manager := raccoonJobManager(t, rt)
	for _, id := range []string{first, second} {
		a, err := rt.Get(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if err := collectionservice.EnqueueRaccoon(t.Context(), rt, manager, a); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case id := <-started:
			seen[id] = true
		case <-time.After(2 * time.Second):
			t.Fatal("later account blocked behind slow session")
		}
	}
	once.Do(func() { close(release) })
	waitRaccoonQueue(t, manager)
}

func TestRaccoonQueuedWorkRechecksDisableAndAutomaticSettings(t *testing.T) {
	for _, change := range []string{"disable", "automatic"} {
		t.Run(change, func(t *testing.T) {
			rt, id, _ := raccoonRegressionFixture(t)
			rt.AutoInterval = time.Minute
			var calls atomic.Int32
			rt.Transport = func(context.Context, string, string) (*http.Client, error) { calls.Add(1); return nil, nil }
			manager := raccoonJobManager(t, rt)
			started, release := make(chan struct{}), make(chan struct{})
			_, err := manager.EnqueueTask(t.Context(), collection.TaskRequest{UID: "raccoon/" + id, Kind: "block", Run: func(ctx context.Context) error {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			<-started
			a, err := rt.Get(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if err := collectionservice.EnqueueRaccoon(t.Context(), rt, manager, a); err != nil {
				t.Fatal(err)
			}
			if change == "disable" {
				if err := rt.Control(t.Context(), id, "disable", ""); err != nil {
					t.Fatal(err)
				}
			} else {
				cfg := manager.Settings()
				cfg.Automatic = false
				if err := manager.Configure(cfg); err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			waitRaccoonQueue(t, manager)
			if calls.Load() != 0 {
				t.Fatal("stale eligibility caused network admission")
			}
		})
	}
}

func TestRaccoonScheduledReadRetryKeepsDueResource(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	rt.AutoInterval = time.Minute
	var calls atomic.Int32
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != rc.BalancePath {
				t.Errorf("unexpected path %s", req.URL.Path)
			}
			if calls.Add(1) == 1 {
				return nil, errors.New("synthetic offline read")
			}
			return mockRaccoonResponse(200, `{"data":{"available_points":1}}`)
		})}, nil
	}
	manager := raccoonJobManager(t, rt)
	a, err := rt.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := collectionservice.EnqueueRaccoon(t.Context(), rt, manager, a); err != nil {
		t.Fatal(err)
	}
	jobs := waitRaccoonQueue(t, manager)
	if calls.Load() != 2 {
		t.Fatalf("scheduled read calls=%d", calls.Load())
	}
	found := false
	for _, j := range jobs {
		full, _ := manager.Job(j.ID)
		for _, item := range full.Items {
			if item.Resource == "balance" {
				found = true
				if item.Attempts != 2 || item.Status != "success" {
					t.Fatalf("read retry %+v", item)
				}
			}
		}
	}
	if !found {
		t.Fatal("missing ordinary resource receipt")
	}
}

func TestRaccoonManualQueuedRefreshRechecksDisabledState(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	var calls atomic.Int32
	rt.Transport = func(context.Context, string, string) (*http.Client, error) { calls.Add(1); return nil, nil }
	manager := raccoonJobManager(t, rt)
	started, release := make(chan struct{}), make(chan struct{})
	_, err := manager.EnqueueTask(t.Context(), collection.TaskRequest{UID: "raccoon/" + id, Kind: "block", Run: func(ctx context.Context) error {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	h := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: rt, RaccoonEnabled: true, Collection: manager})
	status := make(chan int, 1)
	go func() {
		w := codeArtsRequest(h, "POST", "/admin/providers/raccoon/accounts/"+id+"/refresh", testAPIKey, `{"resource":"balance"}`)
		status <- w.Code
	}()
	deadline := time.Now().Add(time.Second)
	for {
		jobs, _ := manager.List()
		if len(jobs) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("manual request was not queued")
		}
		time.Sleep(time.Millisecond)
	}
	if err := rt.Control(t.Context(), id, "disable", ""); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case code := <-status:
		if code != 409 {
			t.Fatalf("manual response=%d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("manual synchronous receipt missing")
	}
	if calls.Load() != 0 {
		t.Fatal("disabled queued manual request reached transport")
	}
}

func TestRaccoonQueuedReadOwnRotationPublishesAndKeepsSiblings(t *testing.T) {
	rt, id := renewableRaccoon(t)
	if err := rt.Control(t.Context(), id, "enable", ""); err != nil {
		t.Fatal(err)
	}
	var calls, renewals atomic.Int32
	next := fakeRaccoon("rotating").AccessToken + "new"
	renewalTransport(rt, func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return mockRaccoonResponse(401, "{}")
		}
		if r.URL.Path == rc.RefreshPath {
			renewals.Add(1)
			return mockRaccoonResponse(200, fmt.Sprintf(`{"data":{"access_token":%q,"refresh_token":"next"}}`, next))
		}
		if !strings.HasSuffix(r.Header.Get("Authorization"), "new") {
			t.Error("used old grant after renewal")
		}
		if r.URL.Path == rc.CatalogPath {
			return mockRaccoonResponse(200, testRaccoonCatalog)
		}
		if r.URL.Path != rc.BalancePath {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		return mockRaccoonResponse(200, `{"data":{"available_points":12}}`)
	})
	m := raccoonJobManager(t, rt)
	uid := "raccoon/" + id
	job, err := m.Submit(collection.Request{Source: "manual", UIDs: []string{uid}, Resources: []string{"balance", "models"}})
	if err != nil {
		t.Fatal(err)
	}
	waitRaccoonQueue(t, m)
	got, ok := m.Job(job.ID)
	if !ok || got.Success != 2 || got.Skipped != 0 || calls.Load() != 4 || renewals.Load() != 1 {
		t.Fatalf("receipt=%+v calls=%d renewals=%d", got, calls.Load(), renewals.Load())
	}
	for _, name := range []string{"models", "balance"} {
		if s := m.Snapshot(uid, name); s.LastSuccess == 0 || s.Invalidated {
			t.Fatalf("missing snapshot: %s", name)
		}
	}
}
