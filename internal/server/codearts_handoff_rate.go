package server

import (
	"net"
	"net/http"
	"time"
)

// Limit all peer requests before reading the shared account authority. Keys are
// actual transport IPs only; neither tokens nor forwarded headers enter them.
const handoffPeerMaxIPs = 1024

type handoffPeerBucket struct {
	tokens float64
	at     time.Time
}

type handoffPeerRateState struct {
	global handoffPeerBucket
	ips    map[string]handoffPeerBucket
}

func refillHandoffBucket(b handoffPeerBucket, now time.Time, burst, rate float64) handoffPeerBucket {
	if b.at.IsZero() {
		return handoffPeerBucket{tokens: burst, at: now}
	}
	if elapsed := now.Sub(b.at).Seconds(); elapsed > 0 {
		b.tokens += elapsed * rate
		if b.tokens > burst {
			b.tokens = burst
		}
		b.at = now
	}
	return b
}

func (h *Handler) takeCodeArtsHandoffPeer(now time.Time, ip string) bool {
	h.handoffPeerRateMu.Lock()
	defer h.handoffPeerRateMu.Unlock()
	s := &h.handoffPeerRates
	s.global = refillHandoffBucket(s.global, now, 60, 20)
	if s.global.tokens < 1 {
		return false
	}
	// A global admission is consumed even for an exhausted/new IP bucket, so
	// rotating transport IPs cannot bypass the shared per-process ceiling.
	s.global.tokens--
	if s.ips == nil {
		s.ips = map[string]handoffPeerBucket{}
	}
	if _, exists := s.ips[ip]; !exists && len(s.ips) >= handoffPeerMaxIPs {
		for key, bucket := range s.ips {
			if now.Sub(bucket.at) > time.Minute {
				delete(s.ips, key)
			}
		}
		if len(s.ips) >= handoffPeerMaxIPs {
			return false
		}
	}
	bucket := refillHandoffBucket(s.ips[ip], now, 24, 8)
	allowed := bucket.tokens >= 1
	if allowed {
		bucket.tokens--
	}
	s.ips[ip] = bucket
	return allowed
}

func (h *Handler) allowCodeArtsHandoffPeer(w http.ResponseWriter, r *http.Request) bool {
	ip := "unknown"
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		if address := net.ParseIP(host); address != nil {
			ip = address.String()
		}
	}
	if h.takeCodeArtsHandoffPeer(time.Now(), ip) {
		return true
	}
	w.Header().Set("Retry-After", "1")
	writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "codearts_handoff_rate_limited"})
	return false
}
