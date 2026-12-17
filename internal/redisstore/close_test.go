package redisstore

import (
	"context"
	"runtime"
	"testing"
)

func TestMirrorCloseDrainsAndRejectsLaterWrites(t *testing.T) {
	u := &Upstash{}
	entered, release := make(chan struct{}), make(chan struct{})
	var order []string
	u.scheduleWrite("k", "first", func(context.Context) error {
		close(entered)
		<-release
		order = append(order, "first")
		return nil
	})
	<-entered
	write := func(value string) {
		u.scheduleWrite("k", value, func(context.Context) error {
			order = append(order, value)
			return nil
		})
	}
	write("obsolete")
	write("latest")
	ended := make(chan error, 2)
	for range 2 {
		go func() { ended <- Close(u) }()
	}
	// sync.Mutex waiters on the serialized writer are not durably
	// blocked in synctest. Observe admission closing under its real lock.
	for {
		u.versionMu.Lock()
		sealed := u.closed
		u.versionMu.Unlock()
		if sealed {
			break
		}
		runtime.Gosched()
	}
	if len(ended) != 0 {
		t.Fatal("close returned before mirror writes completed")
	}
	write("late")
	close(release)
	if <-ended != nil || <-ended != nil || Close(Noop{}) != nil || Close(nil) != nil {
		t.Fatal("close failed")
	}
	if len(order) != 2 || order[0] != "first" || order[1] != "latest" || len(u.versions) != 0 {
		t.Fatalf("order %v", order)
	}
}

func TestMirrorGenerationSurvivesKeyEviction(t *testing.T) {
	u := &Upstash{}
	var previous uint64
	for range 2 {
		entered, release := make(chan struct{}), make(chan struct{})
		u.scheduleWrite("k", "barrier", func(context.Context) error { close(entered); <-release; return nil })
		<-entered
		version := u.versions["k"]
		close(release)
		u.writes.Wait()
		if version <= previous || len(u.versions) != 0 {
			t.Fatal("completed generation reused")
		}
		previous = version
	}
}
