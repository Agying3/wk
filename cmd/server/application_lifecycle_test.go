package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/lifecycle"
	"workbuddy2api/internal/pool"
)

type lifecyclePoolPersister struct {
	mu      sync.Mutex
	rows    map[string][]byte
	closed  bool
	failure error
}

func (s *lifecyclePoolPersister) UpsertPoolAccounts(rows map[string][]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("write after database close")
	}
	if s.failure != nil {
		return s.failure
	}
	for id, raw := range rows {
		s.rows[id] = append([]byte(nil), raw...)
	}
	return nil
}
func (s *lifecyclePoolPersister) DeletePoolAccounts(ids []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		delete(s.rows, id)
	}
	return nil
}
func (s *lifecyclePoolPersister) LoadPoolAccounts() (map[string][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := map[string][]byte{}
	for id, raw := range s.rows {
		rows[id] = append([]byte(nil), raw...)
	}
	return rows, nil
}

func (s *lifecyclePoolPersister) credits(id string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var row struct {
		Credits int64 `json:"credits"`
	}
	_ = json.Unmarshal(s.rows[id], &row)
	return row.Credits
}

type lifecycleTestListener struct {
	failure error
	closed  chan struct{}
	once    sync.Once
}

func (l *lifecycleTestListener) Accept() (net.Conn, error) {
	if l.failure != nil {
		return nil, l.failure
	}
	<-l.closed
	return nil, net.ErrClosed
}
func (l *lifecycleTestListener) Close() error { l.once.Do(func() { close(l.closed) }); return nil }
func (l *lifecycleTestListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}

func awaitLifecycle(t *testing.T, done <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", name)
	}
}

func TestStartupFailuresWaitForStartedWriterBeforeFlushAndMemberRelease(t *testing.T) {
	for _, fault := range []string{"control-listen", "tcp-listen", "http-serve", "control-serve"} {
		t.Run(fault, func(t *testing.T) {
			var cleanup lifecycle.Cleanup
			var loops processLoops
			var foreground lifecycle.Gate
			var serving atomic.Bool
			lifecycle.Default.Resume()
			defer lifecycle.Default.Resume()
			registerAdmission(&cleanup, &foreground, &serving)
			workerCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			started, stopping, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			defer releaseOnce.Do(func() { close(release) })
			var written, flushed atomic.Int32
			persister := &lifecyclePoolPersister{rows: map[string][]byte{}}
			p := pool.New("", persister) // No periodic loop: final FlushChecked owns this write.
			p.Add(&auth.Auth{UID: "synthetic-late-writer"})
			var databaseClosed, memberReleased atomic.Bool
			closeFailure := errors.New("injected database close failure")
			cleanup.Add(lifecycle.ReleaseMembership, "member", func() error {
				if !databaseClosed.Load() || flushed.Load() != 42 {
					t.Error("member released before final flush and dependency close")
				}
				memberReleased.Store(true)
				return nil
			})
			cleanup.Add(lifecycle.CloseResources, "database", func() error {
				if written.Load() != 42 || flushed.Load() != 42 || persister.credits("synthetic-late-writer") != 42 {
					t.Error("database closed before late write was flushed")
				}
				databaseClosed.Store(true)
				persister.mu.Lock()
				persister.closed = true
				persister.mu.Unlock()
				return closeFailure
			})
			cleanup.Add(lifecycle.FlushState, "pool", func() error {
				err := p.FlushChecked()
				flushed.Store(int32(persister.credits("synthetic-late-writer")))
				return err
			})
			cleanup.Add(lifecycle.WaitProducers, "started loops", loops.Wait)
			cleanup.Add(lifecycle.StopProducers, "cancel loops", func() error { cancel(); return nil })
			loops.Start(func() {
				close(started)
				<-workerCtx.Done()
				close(stopping)
				<-release
				if databaseClosed.Load() || memberReleased.Load() {
					t.Error("late writer lost a dependency or its membership")
				}
				written.Store(42)
				p.SetCredits("synthetic-late-writer", 42)
			})
			awaitLifecycle(t, started, "writer start")
			failure := errors.New("injected listener failure")
			var startErr error
			switch fault {
			case "control-listen":
				_, _, startErr = lifecycle.ListenControlWithErrors(filepath.Join(t.TempDir(), "missing", "control.sock"), http.NotFoundHandler())
			case "tcp-listen":
				startErr = serveApplication(context.Background(), &cleanup, &http.Server{}, &serving, nil, func(string, string) (net.Listener, error) { return nil, failure })
			case "http-serve":
				l := &lifecycleTestListener{failure: failure, closed: make(chan struct{})}
				startErr = serveApplication(context.Background(), &cleanup, &http.Server{}, &serving, nil, func(string, string) (net.Listener, error) { return l, nil })
			case "control-serve":
				controlDone := make(chan error, 1)
				controlDone <- failure
				l := &lifecycleTestListener{closed: make(chan struct{})}
				startErr = serveApplication(context.Background(), &cleanup, &http.Server{}, &serving, controlDone, func(string, string) (net.Listener, error) { return l, nil })
			}
			if startErr == nil || fault != "control-listen" && !errors.Is(startErr, failure) {
				t.Fatalf("startup fault was not returned: %v", startErr)
			}
			finished := make(chan struct{})
			var shutdownErr error
			go func() { shutdownErr = errors.Join(startErr, cleanup.Run()); close(finished) }()
			defer func() { releaseOnce.Do(func() { close(release) }); <-finished }()
			awaitLifecycle(t, stopping, "writer cancellation")
			if flushed.Load() != 0 || databaseClosed.Load() || memberReleased.Load() {
				t.Fatal("cleanup passed a still-running writer")
			}
			releaseOnce.Do(func() { close(release) })
			awaitLifecycle(t, finished, "cleanup")
			if !errors.Is(shutdownErr, closeFailure) || !memberReleased.Load() {
				t.Fatalf("cleanup error/release lost: %v", shutdownErr)
			}
		})
	}
}

func TestFinalPoolFlushFailureIsReturnedAndOtherCleanupStillRuns(t *testing.T) {
	var cleanup lifecycle.Cleanup
	failure := errors.New("injected durable write failure")
	persister := &lifecyclePoolPersister{rows: map[string][]byte{}, failure: failure}
	p := pool.New("", persister)
	p.Add(&auth.Auth{UID: "synthetic-failed-flush"})
	p.SetCredits("synthetic-failed-flush", 73)
	var databaseClosed, memberReleased bool
	cleanup.Add(lifecycle.FlushState, "pool", p.FlushChecked)
	cleanup.Add(lifecycle.CloseResources, "database", func() error { databaseClosed = true; return nil })
	cleanup.Add(lifecycle.ReleaseMembership, "member", func() error { memberReleased = databaseClosed; return nil })
	if err := cleanup.Run(); err == nil || !databaseClosed || !memberReleased {
		t.Fatalf("failed final persistence reported clean exit or skipped cleanup: %v", err)
	}
	if persister.credits("synthetic-failed-flush") != 0 {
		t.Fatal("failed persistence was mistaken for a committed final state")
	}
}

func TestProcessLoopsStandbyAndRepeatedWait(t *testing.T) {
	var loops processLoops
	if err := loops.Wait(); err != nil {
		t.Fatal(err)
	}
	if loops.Start(func() { t.Error("started after shutdown") }) {
		t.Fatal("accepted a late component start")
	}
	if err := loops.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestOccupiedPortDoesNotWaitForUnstartedBackground(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var cleanup lifecycle.Cleanup
	var loops processLoops
	var serving atomic.Bool
	cleanup.Add(lifecycle.WaitProducers, "standby loops", loops.Wait)
	var memberReleased bool
	cleanup.Add(lifecycle.ReleaseMembership, "member", func() error { memberReleased = true; return nil })
	startErr := serveApplication(context.Background(), &cleanup, &http.Server{Addr: l.Addr().String()}, &serving, nil, net.Listen)
	if startErr == nil || serving.Load() {
		t.Fatal("occupied port was accepted")
	}
	finished := make(chan struct{})
	var result error
	go func() { result = finishApplication(&cleanup, nil, nil, startErr); close(finished) }()
	awaitLifecycle(t, finished, "unstarted standby cleanup")
	if result == nil || !memberReleased {
		t.Fatalf("standby failure skipped cleanup: %v", result)
	}
}

func TestSignalSubscriptionOutlivesDrainAndMemberRelease(t *testing.T) {
	var cleanup lifecycle.Cleanup
	var canceled, unsubscribed atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	cleanup.Add(lifecycle.WaitTasks, "late write", func() error {
		if !canceled.Load() {
			t.Error("producer context still live during drain")
		}
		close(entered)
		<-release
		return nil
	})
	cleanup.Add(lifecycle.ReleaseMembership, "member", func() error {
		if unsubscribed.Load() {
			t.Error("signal unsubscribed before member release")
		}
		return nil
	})
	failure := errors.New("startup failed")
	finished := make(chan struct{})
	var result error
	go func() {
		result = finishApplication(&cleanup, func() { canceled.Store(true) }, func() { unsubscribed.Store(true) }, failure)
		close(finished)
	}()
	defer func() { once.Do(func() { close(release) }); <-finished }()
	awaitLifecycle(t, entered, "drain")
	if unsubscribed.Load() {
		t.Fatal("signal subscription removed during drain")
	}
	once.Do(func() { close(release) })
	awaitLifecycle(t, finished, "signal release")
	if !unsubscribed.Load() || !errors.Is(result, failure) {
		t.Fatalf("subscription/error cleanup incomplete: %v", result)
	}
}

func TestHTTPDrainKeepsLongStreamAndLateChildDependenciesAlive(t *testing.T) {
	lifecycle.Default.Resume()
	defer lifecycle.Default.Resume()
	var cleanup lifecycle.Cleanup
	var foreground lifecycle.Gate
	var serving atomic.Bool
	registerAdmission(&cleanup, &foreground, &serving)
	streamRelease, childRelease, childStarted := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var streamOnce, childOnce sync.Once
	defer streamOnce.Do(func() { close(streamRelease) })
	defer childOnce.Do(func() { close(childRelease) })
	var databaseClosed, memberReleased atomic.Bool
	var written, flushed atomic.Int32
	cleanup.Add(lifecycle.ReleaseMembership, "member", func() error { memberReleased.Store(true); return nil })
	cleanup.Add(lifecycle.CloseResources, "database", func() error { databaseClosed.Store(true); return nil })
	cleanup.Add(lifecycle.FlushState, "pool", func() error { flushed.Store(written.Load()); return nil })
	srv := &http.Server{Handler: foreground.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: started\n\n")
		w.(http.Flusher).Flush()
		<-streamRelease
		// Reserve before launching, while the HTTP handler is still admitted.
		done := lifecycle.Default.Track()
		go func() {
			defer done()
			close(childStarted)
			<-childRelease
			if databaseClosed.Load() || memberReleased.Load() {
				t.Error("HTTP child lost its dependency before final write")
			}
			written.Store(73)
		}()
	}))}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	address := make(chan string, 1)
	serveDone := make(chan struct{})
	var serveErr error
	go func() {
		serveErr = serveApplication(ctx, &cleanup, srv, &serving, nil, func(_, _ string) (net.Listener, error) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err == nil {
				address <- l.Addr().String()
			}
			return l, err
		})
		close(serveDone)
	}()
	defer func() {
		streamOnce.Do(func() { close(streamRelease) })
		childOnce.Do(func() { close(childRelease) })
		cancel()
		<-serveDone
		_ = cleanup.Run()
	}()
	var addr string
	select {
	case addr = <-address:
	case <-time.After(3 * time.Second):
		t.Fatal("listener did not start")
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	cancel()
	awaitLifecycle(t, serveDone, "server supervision")
	if serveErr != nil {
		t.Fatal(serveErr)
	}
	finished := make(chan struct{})
	var shutdownErr error
	go func() { shutdownErr = cleanup.Run(); close(finished) }()
	select {
	case <-finished:
		t.Fatal("shutdown truncated an active SSE")
	default:
	}
	streamOnce.Do(func() { close(streamRelease) })
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
	awaitLifecycle(t, childStarted, "late child")
	if databaseClosed.Load() || memberReleased.Load() || flushed.Load() != 0 {
		t.Fatal("final flush/close passed an admitted child")
	}
	childOnce.Do(func() { close(childRelease) })
	awaitLifecycle(t, finished, "complete HTTP cleanup")
	if shutdownErr != nil || flushed.Load() != 73 || !databaseClosed.Load() || !memberReleased.Load() {
		t.Fatalf("last write not preserved: flush=%d, err=%v", flushed.Load(), shutdownErr)
	}
}
