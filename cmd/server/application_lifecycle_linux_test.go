//go:build linux

package main

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"workbuddy2api/internal/lifecycle"
)

func TestMemberOwnerLockSurvivesLateWriteAndDependencyClose(t *testing.T) {
	dir := t.TempDir()
	coord := filepath.Join(dir, "members")
	if err := os.Mkdir(coord, 0700); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(dir, "writer.lock")
	member, err := lifecycle.JoinOverlap(lock, coord)
	if err != nil {
		t.Fatal(err)
	}
	defer member.Close()
	if owner, err := member.ClaimOwner(); err != nil || !owner {
		t.Fatalf("initial owner: %v, %v", owner, err)
	}
	next, err := lifecycle.JoinOverlap(lock, coord)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	var cleanup lifecycle.Cleanup
	var tasks lifecycle.Gate
	var databaseClosed, written atomic.Bool
	cleanup.Add(lifecycle.ReleaseMembership, "member", member.Close)
	cleanup.Add(lifecycle.CloseResources, "database", func() error {
		if !written.Load() {
			t.Error("database closed before late write")
		}
		if owner, err := next.ClaimOwner(); err != nil || owner {
			t.Errorf("owner released before database close: %v, %v", owner, err)
		}
		databaseClosed.Store(true)
		return nil
	})
	cleanup.Add(lifecycle.FlushState, "pool", func() error {
		if !written.Load() || databaseClosed.Load() {
			t.Error("final flush lost its writer/dependency")
		}
		return nil
	})
	waiting := make(chan struct{})
	cleanup.Add(lifecycle.WaitTasks, "late writer", func() error { close(waiting); return tasks.Wait(context.Background()) })
	done := tasks.Track()
	release, writerDone := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	go func() {
		defer close(writerDone)
		defer done()
		<-release
		if owner, err := next.ClaimOwner(); err != nil || owner {
			t.Errorf("owner released before late write: %v, %v", owner, err)
		}
		written.Store(true)
	}()
	finished := make(chan struct{})
	var closeErr error
	go func() { closeErr = cleanup.Run(); close(finished) }()
	defer func() { once.Do(func() { close(release) }); <-finished }()
	awaitLifecycle(t, waiting, "late write barrier")
	if owner, err := next.ClaimOwner(); err != nil || owner {
		t.Fatalf("owner stolen during drain: %v, %v", owner, err)
	}
	if databaseClosed.Load() {
		t.Fatal("closed dependency while late writer was blocked")
	}
	once.Do(func() { close(release) })
	awaitLifecycle(t, writerDone, "late write")
	awaitLifecycle(t, finished, "member release")
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	if owner, err := next.ClaimOwner(); err != nil || !owner {
		t.Fatalf("owner not handed off after all dependencies closed: %v, %v", owner, err)
	}
	if err := cleanup.Run(); err != nil {
		t.Fatal(err)
	}
}
