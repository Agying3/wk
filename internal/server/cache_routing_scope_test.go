package server

import (
	"context"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/cacheroute"
)

func TestCacheRouteScopeChangeReselectsWithoutResettingBudget(t *testing.T) {
	p := routingPool()
	p.SetMaxInFlight(1)
	p.Acquire("A")
	defer p.Release("A")
	sess := routingSession(p)
	sess.Bind(testScopedChatKey("c", "glm-5.2"), "A")
	h := newTestHandler(t, Config{Pool: p, Session: sess, CacheRouting: cacheroute.Config{WaitTimeout: time.Second}})
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil).WithContext(context.WithValue(context.Background(), scopeKey{}, requestScope{kind: "admin"}))
	route := h.beginChatRoute(req, "c", "explicit", "glm-5.2", map[string]any{}, map[string]bool{"A": true})
	route.wait = 500 * time.Millisecond
	var changed atomic.Bool
	route.recheck = func() (map[string]bool, error) {
		if changed.Load() {
			return map[string]bool{"B": true}, nil
		}
		return map[string]bool{"A": true}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	type result struct {
		uid string
		err error
	}
	done := make(chan result, 1)
	tried := map[string]bool{}
	go func() {
		a, err := route.acquire(ctx, tried, map[string]bool{"A": true})
		uid := ""
		if a != nil {
			uid = a.UID
		}
		done <- result{uid, err}
	}()
	awaitRouteQueue(t, p, "A", 1)
	changed.Store(true)
	select {
	case got := <-done:
		if got.err != nil || got.uid != "B" {
			t.Fatalf("reselect = %+v", got)
		}
		route.release(got.uid)
	case <-ctx.Done():
		t.Fatal("did not reselect newly granted account")
	}
	if route.wait <= 500*time.Millisecond || route.wait >= time.Second {
		t.Fatalf("wait budget not retained: %v", route.wait)
	}
	if len(tried) != 0 {
		t.Fatal("scope change consumed inference attempt")
	}
	awaitRouteQueue(t, p, "A", 0)
}
