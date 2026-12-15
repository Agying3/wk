package reqproxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

type subscriptionErrorTransport struct{}

func (subscriptionErrorTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("transport rejected %s", r.URL.String())
}

func TestSubscriptionErrorsDoNotExposeCredentials(t *testing.T) {
	previous := subHTTPClient
	subHTTPClient = &http.Client{Transport: subscriptionErrorTransport{}}
	t.Cleanup(func() { subHTTPClient = previous })
	m := newTestManager(t)
	const secretURL = "https://fake-user:fake-password@subscription.invalid/opaque-fake-secret?token=fake-token"
	m.Update(func(st *State) {
		st.Subscriptions = append(st.Subscriptions, Subscription{ID: "secret", URL: secretURL})
	})
	err := m.RefreshSubscription("secret")
	if err == nil {
		t.Fatal("wanted fake transport error")
	}
	diagnostics := err.Error()
	m.View(func(st *State) { diagnostics += st.Subscriptions[0].LastError })
	for _, event := range m.EventsSince(0) {
		diagnostics += event.Msg
	}
	job := StartJob("diagnostic-test", "test")
	FinishJob(job, "", err.Error())
	for _, j := range RecentJobs(1000) {
		if j.ID == job {
			diagnostics += j.Note
		}
	}
	for _, value := range []string{"fake-user", "fake-password", "opaque-fake-secret", "fake-token"} {
		if strings.Contains(diagnostics, value) {
			t.Fatal("diagnostic exposed subscription credentials")
		}
	}
	for _, raw := range []string{
		"host:bad-port:fake-user:fake-password",
		"host:123:fake-user:fake-password:extra",
		"https://fake-user:fake-password@host:bad-port/path?token=fake-token",
		"vmess://bad%fake-password",
	} {
		_, errs := ParseText(raw, "manual")
		if len(errs) == 0 {
			t.Fatal("expected malformed node error")
		}
		for _, e := range errs {
			if strings.Contains(e.Error(), "fake-") {
				t.Fatal("parser exposed node credentials")
			}
		}
	}
}

func TestDiagnosticBoundaryRedactsLegacyErrors(t *testing.T) {
	text := `拉取订阅: Get "https://user:legacy-password@host/private-token?token=legacy-token": failed; 无法解析 "host:bad:user:legacy-password"`
	if got := RedactDiagnostic(text); strings.Contains(got, "legacy-") || strings.Contains(got, "private-token") {
		t.Fatal("legacy diagnostic still contains credentials")
	}
}

func TestConcurrentSubscriptionRefreshPreservesSources(t *testing.T) {
	m := newTestManager(t)
	<-m.initialized
	if _, err := m.ImportManualNodes("127.0.0.1:8080:fake-user:fake-password", ""); err != nil {
		t.Fatal(err)
	}
	const count = 12
	var arrived atomic.Int32
	ready := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if arrived.Add(1) == count {
			close(ready)
		}
		select {
		case <-ready:
		case <-r.Context().Done():
			return
		}
		fmt.Fprintf(w, "trojan://fake-password@127.0.0.1:443#%s", r.URL.Path[1:])
	}))
	defer srv.Close()
	m.Update(func(st *State) {
		for i := 0; i < count; i++ {
			id := fmt.Sprintf("sub-%d", i)
			st.Subscriptions = append(st.Subscriptions, Subscription{ID: id, URL: srv.URL + "/" + id})
		}
	})
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := m.RefreshSubscription(fmt.Sprintf("sub-%d", i)); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	sources := map[string]int{}
	for _, n := range m.NodesSnapshot() {
		sources[n.Source]++
	}
	if sources["manual"] != 1 || len(sources) != count+1 {
		t.Fatalf("lost concurrent sources: %v", sources)
	}
	for i := 0; i < count; i++ {
		if sources[fmt.Sprintf("sub-%d", i)] != 1 {
			t.Fatal("missing subscription")
		}
	}
}

func TestStaleSubscriptionResultCannotResurrectDeletedSource(t *testing.T) {
	m := newTestManager(t)
	<-m.initialized
	m.Update(func(st *State) { st.Subscriptions = []Subscription{{ID: "s", URL: "https://old.invalid"}} })
	result := &SubscriptionResult{Nodes: []NodeSpec{{Name: "node"}}}
	m.Update(func(st *State) { st.Subscriptions[0].URL = "https://new.invalid" })
	if _, err := m.replaceSubscriptionNodes("s", "https://old.invalid", result); err == nil {
		t.Fatal("accepted obsolete URL")
	}
	m.Update(func(st *State) { st.Subscriptions = nil })
	if _, err := m.replaceSubscriptionNodes("s", "https://new.invalid", result); err == nil {
		t.Fatal("resurrected deleted subscription")
	}
	if len(m.NodesSnapshot()) != 0 {
		t.Fatal("obsolete nodes entered pool")
	}
}

func TestTryStartJobAdmitsOneConcurrentCaller(t *testing.T) {
	kind := newID("test-kind")
	var started atomic.Int32
	var wg sync.WaitGroup
	ids := make(chan string, 64)
	for i := 0; i < cap(ids); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, accepted := TryStartJob(kind, "test")
			if accepted {
				started.Add(1)
			}
			ids <- id
		}()
	}
	wg.Wait()
	close(ids)
	var first string
	for id := range ids {
		if first == "" {
			first = id
		}
		if id != first {
			t.Fatal("busy caller received another job")
		}
	}
	defer FinishJob(first, "", "")
	if started.Load() != 1 {
		t.Fatalf("admitted %d jobs", started.Load())
	}
}

func TestJobHistoryNeverEvictsActiveJobs(t *testing.T) {
	// Keep this tracker local so the >100 history case cannot affect other tests.
	local := &jobTracker{jobs: map[string]*Job{}}
	var active []string
	for i := 0; i < 130; i++ {
		active = append(active, local.startLocked("test", "active"))
	}
	for i := 0; i < 140; i++ {
		id := local.startLocked("history", "done")
		local.jobs[id].State = "done"
		local.jobs[id].EndedAt = time.Unix(int64(i), 0)
		local.pruneLocked()
	}
	if len(local.jobs) != len(active)+100 {
		t.Fatalf("history size %d", len(local.jobs))
	}
	for _, id := range active {
		if local.jobs[id] == nil {
			t.Fatal("lost active job")
		}
	}
	for _, j := range local.jobs {
		if j.State != "running" && j.EndedAt.Before(time.Unix(40, 0)) {
			t.Fatal("evicted newer history before older history")
		}
	}
}

func TestHealthJobConcurrentRequestsShareAdmission(t *testing.T) {
	pool := newTestPool(t)
	m := &Manager{health: NewHealth(HealthConfig{}, pool, nil)}
	// Block the admitted worker before it can finish, without any network probes.
	m.health.roundMu.Lock()
	start := make(chan struct{})
	ids := make(chan string, 32)
	var wg sync.WaitGroup
	for i := 0; i < cap(ids); i++ {
		wg.Add(1)
		go func() { defer wg.Done(); <-start; ids <- m.RunHealthOnce() }()
	}
	close(start)
	wg.Wait()
	close(ids)
	var accepted []string
	for id := range ids {
		if id != "" {
			accepted = append(accepted, id)
		}
	}
	m.health.roundMu.Unlock()
	if len(accepted) != 1 {
		t.Fatalf("admitted %d complete health rounds", len(accepted))
	}
	deadline := time.Now().Add(2 * time.Second)
	for RunningJob("health-run") != nil {
		if time.Now().After(deadline) {
			t.Fatal("health job did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	for _, j := range RecentJobs(1000) {
		if j.ID == accepted[0] && j.State == "done" {
			return
		}
	}
	t.Fatal("admitted health result was lost")
}

type blockingProbeRefresher struct {
	entered chan struct{}
	unblock chan struct{}
	once    sync.Once
	stop    sync.Once
}

func (r *blockingProbeRefresher) release() { r.stop.Do(func() { close(r.unblock) }) }

func (r *blockingProbeRefresher) EnsureFresh(*auth.Auth) error {
	r.once.Do(func() { close(r.entered) })
	<-r.unblock
	return errors.New("fake account unavailable")
}

func TestTTFBAutomaticAndManualShareAdmission(t *testing.T) {
	p := NewTTFBProber(newTestPool(t), nil)
	accounts := []TTFBAccount{{Auth: &auth.Auth{UID: "fake-account"}}}
	p.SetAccountSource(&fakeScanSource{groups: map[string][]TTFBAccount{"g": accounts}})
	blocker := &blockingProbeRefresher{entered: make(chan struct{}), unblock: make(chan struct{})}
	t.Cleanup(blocker.release)
	p.SetTokenRefresher(blocker)
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.ProbeBatch([]Node{{NodeSpec: NodeSpec{ID: "n"}}}, accounts, "", time.Second)
	}()
	<-blocker.entered
	if !p.Running() {
		t.Fatal("automatic batch did not acquire lease")
	}
	if _, _, err := p.Run("g", "", 1, time.Second); err == nil {
		t.Fatal("manual run overlapped automatic batch")
	}
	if p.ProbeBatch([]Node{{}}, accounts, "", time.Second) != nil {
		t.Fatal("another automatic batch overlapped")
	}
	blocker.release()
	<-done
	if p.Running() {
		t.Fatal("automatic lease leaked")
	}
	if _, _, err := p.Run("g", "", 1, time.Second); err != nil {
		t.Fatal("manual run remained blocked")
	}
}

func TestTTFBCancellationReleasesAdmission(t *testing.T) {
	p := NewTTFBProber(newTestPool(t), nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := p.RunContext(ctx, "", "", 1, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatal("lost cancellation")
	}
	if p.Running() {
		t.Fatal("canceled Run leaked lease")
	}
	if got := p.ProbeBatchContext(ctx, []Node{{}}, []TTFBAccount{{}}, "", time.Second); got != nil {
		t.Fatal("canceled batch probed")
	}
	if p.Running() {
		t.Fatal("canceled batch leaked lease")
	}
	if _, _, err := p.Run("", "", 1, time.Second); err == nil {
		t.Fatal("missing source must fail")
	}
	if p.Running() {
		t.Fatal("validation failure leaked lease")
	}
}

func TestTTFBManualBlocksAutomaticAndCancelReleasesLease(t *testing.T) {
	pool := newTestPool(t)
	pool.SetNodes([]NodeSpec{{ID: "n", Name: "node"}})
	p := NewTTFBProber(pool, nil)
	accounts := []TTFBAccount{{Auth: &auth.Auth{UID: "fake-account"}}}
	p.SetAccountSource(&fakeScanSource{groups: map[string][]TTFBAccount{"g": accounts}})
	blocker := &blockingProbeRefresher{entered: make(chan struct{}), unblock: make(chan struct{})}
	t.Cleanup(blocker.release)
	p.SetTokenRefresher(blocker)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, _, err := p.RunContext(ctx, "g", "", 1, time.Second); done <- err }()
	<-blocker.entered
	if p.ProbeBatch([]Node{{}}, accounts, "", time.Second) != nil {
		t.Fatal("automatic batch overlapped manual run")
	}
	cancel()
	blocker.release()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal("manual run lost cancellation")
	}
	if p.Running() {
		t.Fatal("in-flight cancellation leaked lease")
	}
	if h := pool.HealthOf0("n"); h.FailStreak != 0 {
		t.Fatal("cancellation penalized node")
	}
}

func TestTempPortLeasesForSameNodeAreIndependent(t *testing.T) {
	if testing.Short() {
		t.Skip("uses a local Xray kernel and fake upstream")
	}
	k, err := NewKernel()
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	p := newTestPool(t)
	m := &Manager{store: p.store, pool: p, kernel: k}
	up := fakeUpstream(t, "leased-exit")
	defer up.Close()
	node := httpNodeSpec("same-node", strings.TrimPrefix(up.URL, "http://"))
	portA, releaseA, err := m.TempPort(node, "cn")
	if err != nil {
		t.Fatal(err)
	}
	defer releaseA()
	portB, releaseB, err := m.TempPort(node, "cn")
	if err != nil {
		t.Fatal(err)
	}
	defer releaseB()
	if portA == portB {
		t.Fatal("leases reused a reserved port")
	}
	releaseA()
	releaseA() // duplicate release must not remove or release another lease
	if got := proxyGet(t, portB, up.URL); got != "leased-exit" {
		t.Fatal("first lease release broke second lease")
	}
}
