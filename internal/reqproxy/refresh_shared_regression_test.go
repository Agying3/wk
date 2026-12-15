package reqproxy

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"

	"workbuddy2api/internal/coordination"
)

func TestSharedConcurrentSubscriptionMergePreservesLatestAuthority(t *testing.T) {
	coordinator := proxyCoordinator(t)
	state := DefaultState()
	state.Subscriptions = []Subscription{{ID: "a", URL: "https://a.invalid"}, {ID: "b", URL: "https://b.invalid"}}
	state.ManualNodes = []ManualNode{{ID: "manual-1", Name: "manual", Raw: "127.0.0.1:8080:fake-user:fake-password", GroupID: DefaultProxyGroupID}}
	if err := coordinator.Update(context.Background(), "reqproxy/runtime", func(json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(sharedSnapshot{State: state, Nodes: map[string]*Node{}})
	}); err != nil {
		t.Fatal(err)
	}
	newManager := func(shared *coordination.Store) *Manager {
		t.Helper()
		cfg := DefaultConfig()
		cfg.StateFile = filepath.Join(t.TempDir(), "state.json")
		m, err := NewSharedManager(cfg, nil, shared, "127.0.0.1", false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Close)
		return m
	}
	a, b := newManager(coordinator), newManager(coordinator)
	var wg sync.WaitGroup
	for _, item := range []struct {
		manager *Manager
		id, url string
	}{{a, "a", "https://a.invalid"}, {b, "b", "https://b.invalid"}} {
		wg.Add(1)
		go func(m *Manager, id, url string) {
			defer wg.Done()
			for i := 0; i < 12; i++ {
				if _, err := m.replaceSubscriptionNodes(id, url, &SubscriptionResult{Nodes: []NodeSpec{{Name: id, Protocol: "http"}}}); err != nil {
					t.Error(err)
					return
				}
			}
		}(item.manager, item.id, item.url)
	}
	wg.Wait()
	for _, m := range []*Manager{a, b} {
		sources := map[string]int{}
		for _, n := range m.NodesSnapshot() {
			sources[n.Source]++
		}
		if len(sources) != 3 || sources["a"] != 1 || sources["b"] != 1 || sources["manual"] != 1 {
			t.Fatalf("shared transaction lost a source: %v", sources)
		}
	}
}
