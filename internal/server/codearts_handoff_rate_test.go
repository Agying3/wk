package server

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCodeArtsHandoffPeerRateLimitsIgnoreForwardedIPsAndRefill(t *testing.T) {
	h := &Handler{}
	// Freeze refill while exercising the HTTP wrapper, independent of a slow
	// test runner; the separate admission below advances this clock explicitly.
	now := time.Now().Add(time.Hour)
	h.handoffPeerRates = handoffPeerRateState{
		global: handoffPeerBucket{tokens: 60, at: now},
		ips:    map[string]handoffPeerBucket{"127.0.0.1": {tokens: 24, at: now}},
	}
	for i := 0; i < 24; i++ {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "127.0.0.1:4321"
		r.Header.Set("X-Forwarded-For", fmt.Sprintf("192.0.2.%d", i))
		if !h.allowCodeArtsHandoffPeer(httptest.NewRecorder(), r) {
			t.Fatal("legitimate peer burst was not admitted")
		}
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "127.0.0.1:4322"
	r.Header.Set("X-Forwarded-For", "198.51.100.1")
	w := httptest.NewRecorder()
	if h.allowCodeArtsHandoffPeer(w, r) || w.Code != 429 || w.Header().Get("Retry-After") != "1" {
		t.Fatal("forwarded address or a new source port bypassed rate limit")
	}
	if !h.takeCodeArtsHandoffPeer(now.Add(time.Second), "127.0.0.1") {
		t.Fatal("peer rate bucket did not refill")
	}
}

func TestCodeArtsHandoffPeerRateStateHasGlobalAndMemoryBounds(t *testing.T) {
	h := &Handler{}
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 60; i++ {
		if !h.takeCodeArtsHandoffPeer(now, fmt.Sprintf("192.0.2.%d", i)) {
			t.Fatal("global burst rejected too early")
		}
	}
	if h.takeCodeArtsHandoffPeer(now, "198.51.100.1") {
		t.Fatal("transport IP rotation bypassed global rate limit")
	}
	h = &Handler{}
	for i := 0; i < handoffPeerMaxIPs+1; i++ {
		allowed := h.takeCodeArtsHandoffPeer(now.Add(time.Duration(i)*time.Millisecond*125), fmt.Sprintf("ip-%d", i))
		if !allowed {
			t.Fatal("expired peer buckets were not reclaimed")
		}
	}
	if len(h.handoffPeerRates.ips) > handoffPeerMaxIPs {
		t.Fatal("peer rate memory bound exceeded")
	}
}
