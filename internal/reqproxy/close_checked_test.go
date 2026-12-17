package reqproxy

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

type shutdownAccounts struct{}

func (shutdownAccounts) UIDs() []string         { return nil }
func (shutdownAccounts) RegionOf(string) string { return "" }

func TestProxyCloseCheckedReturnsFinalFlushFailure(t *testing.T) {
	cfg := DefaultConfig()
	cfg.StateFile = filepath.Join(t.TempDir(), "parent", "state.json")
	m, err := newManager(cfg, nil, nil, "127.0.0.1", false)
	if err != nil {
		t.Fatal(err)
	}
	m.store.Update(func(*State) {})
	if err := os.WriteFile(filepath.Dir(cfg.StateFile), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = m.CloseChecked(); err == nil || m.CloseChecked() != err {
		t.Fatal("final flush failure lost")
	}
	m.Close()
	if m.ActivateBackground() == nil {
		t.Fatal("reactivated closed standby")
	}
}

func TestProxyCloseCheckedJoinsActivation(t *testing.T) {
	cfg := DefaultConfig()
	cfg.StateFile = filepath.Join(t.TempDir(), "state.json")
	m, err := newManager(cfg, nil, nil, "127.0.0.1", false)
	if err != nil {
		t.Fatal(err)
	}
	<-m.initialized
	if err = m.ActivateBackground(); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			for range 64 {
				m.SetAccounts(shutdownAccounts{})
				m.PrewarmAll()
				m.SetAccounts(nil)
			}
		})
		wg.Go(func() {
			if err := m.CloseChecked(); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() { _ = m.ActivateBackground() })
	}
	wg.Wait()
	for _, done := range []chan struct{}{m.warmDone, m.subDone, m.scanDone, m.health.done, m.store.done} {
		select {
		case <-done:
		default:
			t.Fatal("background worker still active after close")
		}
	}
	if m.ActivateBackground() == nil {
		t.Fatal("restarted closed owner")
	}
}
