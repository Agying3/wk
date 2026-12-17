package collectionservice

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/collection"
)

func waitWorkBuddyGenerationJob(t *testing.T, s *Service, id string) collection.Job {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		j, ok := s.Manager.Job(id)
		if ok && j.Done == j.Total {
			return j
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("collection generation job did not complete")
	return collection.Job{}
}

func holdWorkBuddyGenerationQueue(t *testing.T, s *Service, uid string) func() {
	t.Helper()
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
	t.Cleanup(finish)
	_, err := s.Manager.EnqueueTask(t.Context(), collection.TaskRequest{UID: uid, Kind: "generation-block", Run: func(ctx context.Context) error {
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
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("account blocker did not start")
	}
	return finish
}

func TestWorkBuddyQueuedReplacementDoesNotMergeGrants(t *testing.T) {
	for _, mode := range []string{"pointer_same_credentials", "tokens_same_pointer", "authority_same_pointer", "verified_same_pointer"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			s, a := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				fmt.Fprint(w, `{"code":0,"data":{"tasks":[]}}`)
			})
			if mode == "verified_same_pointer" {
				a.FilePath = filepath.Join(t.TempDir(), "verified-replacement.json")
				if err := a.SaveAtomic(); err != nil {
					t.Fatal(err)
				}
			}
			release := holdWorkBuddyGenerationQueue(t, s, a.UID)
			request := collection.Request{UIDs: []string{a.UID}, Resources: []string{"tasks"}, Source: "manual"}
			old, err := s.Manager.Submit(request)
			if err != nil {
				t.Fatal(err)
			}
			oldGeneration := s.generation(a.UID)
			switch mode {
			case "pointer_same_credentials":
				s.Pool.Add(frozen(a.Snapshot()))
			case "tokens_same_pointer":
				a.ApplyRefresh("synthetic-import-access", "synthetic-import-refresh", "", time.Now().Add(time.Hour).Unix())
			case "verified_same_pointer":
				before := a.Snapshot()
				next := before
				next.AccessToken, next.RefreshToken = "synthetic-verified-access", "synthetic-verified-refresh"
				if err := s.Pool.ReplaceVerified(a, before, next); err != nil {
					t.Fatal(err)
				}
			case "authority_same_pointer":
				before := a.Snapshot()
				next := before
				next.IDP = "synthetic-import-authority"
				if !a.ApplyRefreshIfCurrent(before, next) {
					t.Fatal("synthetic authority replacement failed")
				}
			}
			if oldGeneration == s.generation(a.UID) {
				t.Fatal("replacement retained old grant identity")
			}
			current, err := s.Manager.Submit(request)
			if err != nil {
				t.Fatal(err)
			}
			duplicate, err := s.Manager.Submit(request)
			if err != nil {
				t.Fatal(err)
			}
			release()
			if got := waitWorkBuddyGenerationJob(t, s, old.ID); got.Skipped != 1 {
				t.Fatalf("old grant receipt=%+v", got)
			}
			for _, id := range []string{current.ID, duplicate.ID} {
				if got := waitWorkBuddyGenerationJob(t, s, id); got.Success != 1 {
					t.Fatalf("new grant receipt=%+v", got)
				}
			}
			if calls.Load() != 1 {
				t.Fatalf("new-generation duplicates were not coalesced: calls=%d", calls.Load())
			}
		})
	}
}

func TestWorkBuddyProactiveRefreshKeepsLineageAndQueuedSibling(t *testing.T) {
	var refreshes, reads atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	s, a := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/plugin/auth/token/refresh" {
			refreshes.Add(1)
			close(started)
			<-release
			fmt.Fprint(w, `{"code":0,"data":{"accessToken":"synthetic-proactive-access","refreshToken":"synthetic-proactive-refresh","expiresIn":3600}}`)
			return
		}
		reads.Add(1)
		if r.Header.Get("Authorization") != "Bearer synthetic-proactive-access" {
			t.Error("queued sibling used retired token")
		}
		fmt.Fprint(w, `{"code":0,"data":{"tasks":[]}}`)
	})
	a.FilePath = filepath.Join(t.TempDir(), "normal-refresh.json")
	a.ApplyRefresh("fake-access", "fake-refresh", "", time.Now().Add(-time.Hour).Unix())
	before := s.generation(a.UID)
	job, err := s.Manager.Submit(collection.Request{UIDs: []string{a.UID}, Resources: []string{"credential", "tasks"}, Source: "scheduled"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("proactive refresh did not start")
	}
	stopObserver, observerDone := make(chan struct{}), make(chan struct{})
	var changed atomic.Bool
	var stopOnce sync.Once
	finishObserver := func() { stopOnce.Do(func() { close(stopObserver) }); <-observerDone }
	t.Cleanup(finishObserver)
	go func() {
		defer close(observerDone)
		for {
			select {
			case <-stopObserver:
				return
			default:
			}
			if s.generation(a.UID) != before {
				changed.Store(true)
			}
			runtime.Gosched()
		}
	}()
	once.Do(func() { close(release) })
	result := waitWorkBuddyGenerationJob(t, s, job.ID)
	finishObserver()
	if result.Success != 2 || result.Skipped != 0 || refreshes.Load() != 1 || reads.Load() != 1 {
		t.Fatalf("refresh self-invalidated or replayed: receipt=%+v refresh=%d reads=%d", result, refreshes.Load(), reads.Load())
	}
	if changed.Load() || s.generation(a.UID) != before {
		t.Fatal("observer saw a new grant during owned refresh")
	}
	if a.Snapshot().DeviceProfile.Version == 0 {
		t.Fatal("fixture did not exercise normal device normalization during save")
	}
	if _, err := os.Stat(a.FilePath); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "synthetic-proactive-access") || strings.Contains(string(raw), "synthetic-proactive-refresh") || strings.Contains(string(raw), before) {
		t.Fatal("private credential identity escaped through receipt")
	}
}

func TestWorkBuddyUnauthorizedRefreshKeepsFinalReceipt(t *testing.T) {
	var refreshes, reads atomic.Int32
	s, a := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/plugin/auth/token/refresh" {
			refreshes.Add(1)
			fmt.Fprint(w, `{"code":0,"data":{"accessToken":"synthetic-recovered","refreshToken":"synthetic-recovered-refresh","expiresIn":3600}}`)
			return
		}
		reads.Add(1)
		if r.Header.Get("Authorization") == "Bearer fake-access" {
			w.WriteHeader(401)
			fmt.Fprint(w, `{"msg":"synthetic expired"}`)
			return
		}
		fmt.Fprint(w, `{"code":0,"data":{"tasks":[]}}`)
	})
	before := s.generation(a.UID)
	job, err := s.Manager.Submit(collection.Request{UIDs: []string{a.UID}, Resources: []string{"tasks"}, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	result := waitWorkBuddyGenerationJob(t, s, job.ID)
	if result.Success != 1 || result.Items[0].Attempts != 1 || refreshes.Load() != 1 || reads.Load() != 2 {
		t.Fatalf("401 recovery receipt=%+v refresh=%d reads=%d", result, refreshes.Load(), reads.Load())
	}
	if s.generation(a.UID) != before || s.Manager.Snapshot(a.UID, "tasks").LastSuccess == 0 {
		t.Fatal("owned 401 refresh lost final snapshot")
	}
}

func TestWorkBuddyReplacementDuringRefreshRejectsLatePublication(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	s, a := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/plugin/auth/token/refresh" {
			t.Error("unexpected resource request")
		}
		close(started)
		<-release
		fmt.Fprint(w, `{"code":0,"data":{"accessToken":"synthetic-late-refresh","refreshToken":"synthetic-late-refresh-pair","expiresIn":3600}}`)
	})
	a.ApplyRefresh("fake-access", "fake-refresh", "", time.Now().Add(-time.Hour).Unix())
	job, err := s.Manager.Submit(collection.Request{UIDs: []string{a.UID}, Resources: []string{"credential"}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("refresh did not start")
	}
	a.ApplyRefresh("synthetic-import-wins", "synthetic-import-wins-pair", "", time.Now().Add(time.Hour).Unix())
	once.Do(func() { close(release) })
	result := waitWorkBuddyGenerationJob(t, s, job.ID)
	if result.Skipped != 1 || a.Snapshot().AccessToken != "synthetic-import-wins" {
		t.Fatal("late refresh replaced imported grant", result)
	}
	if s.Manager.Snapshot(a.UID, "credential").LastSuccess != 0 {
		t.Fatal("retired refresh published a successful snapshot")
	}
}

func TestWorkBuddyRemovedLineageIsSweptWithoutRetainingAccount(t *testing.T) {
	s, a := fixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream") })
	uid := a.UID
	_ = s.generation(uid)
	s.Pool.Remove(uid)
	for i := 0; i < 128; i++ {
		_ = s.generation("other-uid")
	}
	s.wbMu.Lock()
	_, retained := s.wbLineages[uid]
	s.wbMu.Unlock()
	if retained {
		t.Fatal("removed account lineage retained after sweep")
	}
	if got := s.generation(uid); got != "workbuddy/missing" {
		t.Fatal("deleted grant remained dispatchable")
	}
}

func TestWorkBuddyGenerationFencesReplacementDuringPacing(t *testing.T) {
	s, a := fixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream") })
	cfg := s.Manager.Settings()
	cfg.RequestsPerSecond = 1
	if err := s.Manager.Configure(cfg); err != nil {
		t.Fatal(err)
	}
	before := a.Snapshot()
	ctx := context.WithValue(t.Context(), workBuddyLineageKey{}, s.generation(a.UID))
	if err := s.Manager.WaitRequest(t.Context()); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	var calls atomic.Int32
	go func() { result <- s.readAccount(ctx, a, before, func() error { calls.Add(1); return nil }) }()
	a.ApplyRefresh("synthetic-pacing-replacement", "synthetic-pacing-refresh", "", time.Now().Add(time.Hour).Unix())
	select {
	case err := <-result:
		if err == nil || calls.Load() != 0 {
			t.Fatal("paced old grant dispatched after replacement")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("paced read did not complete")
	}
}

func TestWorkBuddyGenerationDigestMatchesEffectiveGrantFields(t *testing.T) {
	s, a := fixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream") })
	baseline := a.Snapshot()
	for _, field := range []string{"uid", "enterprise", "domain", "access", "refresh", "expires", "authority"} {
		changed := baseline
		switch field {
		case "uid":
			changed.UID = "different"
		case "enterprise":
			changed.EnterpriseID = "different"
		case "domain":
			changed.Domain = "different"
		case "access":
			changed.AccessToken = "different"
		case "refresh":
			changed.RefreshToken = "different"
		case "expires":
			changed.ExpiresAt++
		case "authority":
			changed.TokenType = "different"
		}
		if same(baseline, changed) {
			t.Fatalf("effective grant field omitted: %s", field)
		}
	}
	before := s.generation(a.UID)
	a.Nickname = "cosmetic update"
	if !same(baseline, a.Snapshot()) || s.generation(a.UID) != before {
		t.Fatal("cosmetic label replaced grant lineage")
	}
}
