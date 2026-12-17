package server

import (
	"context"
	"testing"
	"testing/synctest"

	"workbuddy2api/internal/haozhumah5"
)

func TestWatcherShutdownJoinsAndSealsHotStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := WatchConfig{Enabled: true, Projects: []WatchProject{{Enabled: true}}}
		w := NewUIDWatcher(cfg, &haozhumah5.Client{}, &AutoEnroller{}, "")
		entered, release := make(chan struct{}), make(chan struct{})
		w.SetLogf(func(string, ...any) { close(entered); <-release })
		for range 8 {
			go w.Start()
		}
		<-entered
		stopped := make(chan struct{}, 2)
		for range 2 {
			go func() { w.StopAndWait(); stopped <- struct{}{} }()
		}
		synctest.Wait()
		if len(stopped) != 0 {
			t.Fatal("returned before running watcher exited")
		}
		close(release)
		<-stopped
		<-stopped
		w.Reconfigure(WatchConfig{})
		w.Reconfigure(cfg)
		w.Start()
		if w.reserveLoop(context.Background()) != nil || w.loopRunning || w.loopDone != nil {
			t.Fatal("watcher restarted during shutdown")
		}
	})
}

func TestWatcherShutdownBeforeLaunch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := NewUIDWatcher(WatchConfig{}, &haozhumah5.Client{}, &AutoEnroller{}, "")
		run := w.reserveLoop(context.Background())
		done := make(chan struct{})
		go func() { w.StopAndWait(); close(done) }()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("reserved start was lost")
		default:
		}
		run()
		<-done
	})
}
