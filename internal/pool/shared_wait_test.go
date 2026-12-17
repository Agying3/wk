package pool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestSharedWaitCommitNotificationWakesWithoutPoll(t *testing.T) {
	p, waiter, _, _ := sharedTestPools(t)
	p.SetMaxInFlight(1)
	_, held, err := p.AcquireShared("m", RouteRequest{}, nil, nil, "A", false)
	if err != nil || held.ID == "" {
		t.Fatal("hold", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type result struct {
		lease Lease
		err   error
	}
	done := make(chan result, 1)
	go func() {
		_, lease, err := waiter.waitAcquireShared(ctx, "A", "m", 1, 1, RouteRequest{}, nil, nil, sharedWaitStrategy{notices: true, fallback: time.Hour})
		done <- result{lease, err}
	}()
	awaitQueue(t, p, 1)
	if err := p.ReleaseLease(held); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.err != nil || got.lease.ID == "" {
			t.Fatal("notification admission", got.err)
		}
		if err := waiter.ReleaseLease(got.lease); err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("committed release did not wake the other member without polling")
	}
	awaitQueue(t, p, 0)
}

func TestSharedWaitOldWriterWithoutNotificationUsesFallback(t *testing.T) {
	p, waiter, store, _ := sharedTestPools(t)
	p.SetMaxInFlight(1)
	_, held, err := p.AcquireShared("m", RouteRequest{}, nil, nil, "A", false)
	if err != nil || held.ID == "" {
		t.Fatal("hold", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type result struct {
		lease Lease
		err   error
	}
	done := make(chan result, 1)
	go func() {
		// Drop the registration's own hint too. A late registration notice
		// must not accidentally make the old-writer fallback test pass.
		silent := make(chan struct{})
		strategy := sharedWaitStrategy{notices: true, fallback: time.Second, changes: func(context.Context) (<-chan struct{}, error) { return silent, nil }}
		_, lease, err := waiter.waitAcquireShared(ctx, "A", "m", 1, 1, RouteRequest{}, nil, nil, strategy)
		done <- result{lease, err}
	}()
	awaitQueue(t, p, 1)
	// Serialize like the old writer, but deliberately issue its UPDATE directly
	// without pg_notify. The new member must not depend on every writer changing.
	tx, err := store.Begin(ctx, "pool/runtime")
	if err != nil {
		t.Fatal(err)
	}
	var state sharedState
	if err := json.Unmarshal(tx.Value(), &state); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	delete(state.Leases, held.ID)
	raw, err := json.Marshal(state)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("pgx", os.Getenv("WB2API_TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// No competing mutation runs in this gap: the only new waiter can perform
	// unchanged rechecks while the slot remains occupied, preserving its ticket.
	if _, err := db.ExecContext(ctx, `UPDATE wb2api_coordination_state SET value=$3::jsonb,revision=revision+1 WHERE domain=$1 AND key=$2`, store.Domain(), "pool/runtime", string(raw)); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.err != nil || got.lease.ID == "" {
			t.Fatal("fallback admission", got.err)
		}
		if err := waiter.ReleaseLease(got.lease); err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("old writer's unnotified release was never rechecked")
	}
	awaitQueue(t, p, 0)
}

func TestSharedWaitNotificationFailureIsBoundedAndCancelable(t *testing.T) {
	p, waiter, _, _ := sharedTestPools(t)
	p.SetMaxInFlight(1)
	_, held, err := p.AcquireShared("m", RouteRequest{}, nil, nil, "A", false)
	if err != nil || held.ID == "" {
		t.Fatal("hold", err)
	}
	defer p.ReleaseLease(held)
	failed := make(chan struct{})
	close(failed)
	var attempts atomic.Int64
	strategy := sharedWaitStrategy{notices: true, fallback: 30 * time.Millisecond, changes: func(context.Context) (<-chan struct{}, error) {
		attempts.Add(1)
		return failed, errors.New("listener disconnected")
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Millisecond)
	defer cancel()
	_, lease, err := waiter.waitAcquireShared(ctx, "A", "m", 1, 1, RouteRequest{}, nil, nil, strategy)
	if !errors.Is(err, context.DeadlineExceeded) || lease.ID != "" {
		t.Fatalf("failed hint bypassed cancellation: %v", err)
	}
	if got := attempts.Load(); got < 1 || got > 8 {
		t.Fatalf("failed listener bypassed the 30ms fallback: %d attempts", got)
	}
	awaitQueue(t, p, 0)
}
