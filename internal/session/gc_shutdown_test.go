package session

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestGCShutdownWaitsForStoreAndSealsRestarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(Config{TTL: time.Minute, GCInterval: time.Second, Salt: []byte("test")})
		r.StartGC()
		r.StopGC()
		r.setLocked("key", "uid", time.Now().Add(-time.Hour))
		entered, release := make(chan struct{}), make(chan struct{})
		r.onDelete = func(string) { close(entered); <-release }
		r.StartGC()
		r.StartGC()
		<-entered
		done := make(chan struct{})
		go func() { r.StopGCAndWait(); close(done) }()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("returned before the store write completed")
		default:
		}
		close(release)
		<-done
		r.StopGCAndWait()
		r.StartGC()
		if r.stop != nil || r.gcDone != nil || len(r.entries) != 0 {
			t.Fatal("GC leaked at shutdown")
		}
	})
}
