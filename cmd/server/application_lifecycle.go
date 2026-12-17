package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"workbuddy2api/internal/lifecycle"
)

// processLoops has one registered waiter, including when standby never starts.
// Start and Wait cannot race: Wait seals the set before observing its WaitGroup.
type processLoops struct {
	mu     sync.Mutex
	closed bool
	active int
	wg     sync.WaitGroup
}

func finishApplication(cleanup *lifecycle.Cleanup, stopWork, stopSignals context.CancelFunc, cause error) error {
	if stopWork != nil {
		stopWork()
	}
	closeErr := cleanup.Run()
	// NotifyContext's stop also unsubscribes. Keep subsequent signals handled
	// while long streams and their last writes are still draining.
	if stopSignals != nil {
		stopSignals()
	}
	return errors.Join(cause, closeErr)
}

func registerAdmission(cleanup *lifecycle.Cleanup, foreground *lifecycle.Gate, serving *atomic.Bool) {
	cleanup.Add(lifecycle.StopAdmission, "public admission", func() error { serving.Store(false); foreground.Pause(); return nil })
	cleanup.AddWithActive(lifecycle.DrainRequests, "foreground operations", func() error { return foreground.Wait(context.Background()) }, func() int { _, n := foreground.Status(); return n })
	cleanup.AddWithActive(lifecycle.WaitTasks, "admitted background work", func() error { return lifecycle.Default.Wait(context.Background()) }, func() int { _, n := lifecycle.Default.Status(); return n })
	cleanup.Add(lifecycle.PauseBackground, "background admission", func() error { lifecycle.Default.Pause(); return nil })
}

func startDiagnostics(cleanup *lifecycle.Cleanup, address string) error {
	l, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: address, ReadHeaderTimeout: 30 * time.Second}
	done := make(chan error, 1)
	cleanup.Add(lifecycle.DrainRequests, "pprof", func() error {
		err := srv.Shutdown(context.Background())
		serveErr := <-done
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
		return errors.Join(err, serveErr)
	})
	go func() {
		log.Printf("pprof listening on http://%s/debug/pprof/", address)
		done <- srv.Serve(l)
	}()
	return nil
}

func (p *processLoops) Start(run func()) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.wg.Add(1)
	p.active++
	go func() {
		defer p.wg.Done()
		defer func() { p.mu.Lock(); p.active--; p.mu.Unlock() }()
		run()
	}()
	return true
}

func (p *processLoops) Active() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active
}

func (p *processLoops) Wait() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.wg.Wait()
	return nil
}

// serveApplication registers its drain before publishing the acquired listener.
// The caller always runs the common plan, including after listen fails.
func serveApplication(ctx context.Context, cleanup *lifecycle.Cleanup, srv *http.Server, serving *atomic.Bool, controlDone <-chan error, listen func(string, string) (net.Listener, error), activity ...func() int) error {
	listener, err := listen("tcp", srv.Addr)
	if err != nil {
		return fmt.Errorf("HTTP listen: %w", err)
	}
	done := make(chan error, 1)
	var active func() int
	if len(activity) != 0 {
		active = activity[0]
	}
	cleanup.AddWithActive(lifecycle.DrainRequests, "HTTP", func() error {
		// Final history/metrics writes may outlive response headers. No deadline
		// or shared request-context cancellation truncates a streaming response.
		err := srv.Shutdown(context.Background())
		serveErr := <-done
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
		return errors.Join(err, serveErr)
	}, active)
	serving.Store(true)
	go func() { done <- srv.Serve(listener) }()
	select {
	case <-ctx.Done():
		return nil
	case err := <-done:
		// Retain the result for the registered joiner.
		done <- err
		if ctx.Err() != nil && errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		if err == nil {
			err = errors.New("server stopped unexpectedly")
		}
		return fmt.Errorf("HTTP serve: %w", err)
	case err := <-controlDone:
		if ctx.Err() != nil && err == nil {
			return nil
		}
		if err == nil {
			err = errors.New("control server stopped unexpectedly")
		}
		return fmt.Errorf("control serve: %w", err)
	}
}
