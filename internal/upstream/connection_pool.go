package upstream

import (
	"crypto/sha256"
	"net/http"
	"net/url"
	"sync"
	"time"

	"workbuddy2api/internal/auth"
)

const (
	defaultConnectionPoolLimit = 512
	defaultConnectionPoolIdle  = 300 * time.Second
	accountMaxIdleConns        = 4
	accountMaxIdleConnsPerHost = 2
)

// The base pointer is part of the key: clients and replacement transports must
// never borrow a pool carrying another dialer, TLS configuration or proxy policy.
// Account keys deliberately exclude access tokens, which rotate on refresh.
type connectionPoolKey struct {
	base          *http.Transport
	account       [sha256.Size]byte
	proxy         [sha256.Size]byte
	overrideProxy bool
	fingerprint   bool
}

type connectionPoolEntry struct {
	transport http.RoundTripper
	used      time.Time
}

// Zero value is enabled with finite defaults. A Client owns this cache; no
// account transports are shared between independently configured Clients.
type connectionPoolCache struct {
	mu         sync.Mutex
	entries    map[connectionPoolKey]*connectionPoolEntry
	configured bool
	enabled    bool
	max        int
	idle       time.Duration
}

func accountConnectionKey(a *auth.Auth) ([sha256.Size]byte, bool) {
	if a == nil {
		return [sha256.Size]byte{}, false
	}
	s := a.Snapshot()
	if s.UID == "" {
		return [sha256.Size]byte{}, false
	}
	// Region() applies the same cn/global normalization as routing. Refreshes
	// within that region retain their key even when access tokens change.
	return sha256.Sum256([]byte(authFromCredentials(s).Region() + "\x00" + s.UID)), true
}

func (p *connectionPoolCache) settingsLocked() (bool, int, time.Duration) {
	if !p.configured {
		return true, defaultConnectionPoolLimit, defaultConnectionPoolIdle
	}
	return p.enabled, p.max, p.idle
}

func (p *connectionPoolCache) isEnabled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	enabled, _, _ := p.settingsLocked()
	return enabled
}

// ConfigureConnPool is safe during requests. Nonpositive limits retain finite
// defaults; disabling retires derived pools without cancelling active requests.
func (c *Client) ConfigureConnPool(enabled bool, maxIdentities, idleSeconds int) {
	if maxIdentities <= 0 {
		maxIdentities = defaultConnectionPoolLimit
	}
	idle := time.Duration(idleSeconds) * time.Second
	if idleSeconds <= 0 || idle <= 0 {
		idle = defaultConnectionPoolIdle
	}
	p := &c.connectionPools
	p.mu.Lock()
	wasEnabled, oldMax, oldIdle := p.settingsLocked()
	if wasEnabled == enabled && oldMax == maxIdentities && oldIdle == idle {
		p.mu.Unlock()
		return
	}
	p.configured, p.enabled, p.max, p.idle = true, enabled, maxIdentities, idle
	var retired []http.RoundTripper
	// Rebuild on configuration changes so existing pools also receive a reduced
	// idle-connection timeout. CloseIdleConnections leaves in-flight bodies alone.
	for key, entry := range p.entries {
		retired = append(retired, entry.transport)
		delete(p.entries, key)
	}
	p.mu.Unlock()
	closePoolIdle(retired)
}

func (c *Client) ConnPoolSize() int {
	p := &c.connectionPools
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

// CloseIdleFor retires only this account's cached routes. It is also safe while
// a response is streaming; the transport finishes the active body normally.
func (c *Client) CloseIdleFor(a *auth.Auth) {
	account, identified := accountConnectionKey(a)
	if !identified {
		return
	}
	p := &c.connectionPools
	p.mu.Lock()
	var retired []http.RoundTripper
	for key, entry := range p.entries {
		if key.account == account {
			retired = append(retired, entry.transport)
			delete(p.entries, key)
		}
	}
	p.mu.Unlock()
	closePoolIdle(retired)
}

func closePoolIdle(transports []http.RoundTripper) {
	for _, transport := range transports {
		if closer, ok := transport.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
	}
}

func cloneAccountTransport(base *http.Transport, proxy *url.URL, overrideProxy bool, idle time.Duration) *http.Transport {
	tr := base.Clone()
	if overrideProxy {
		// Snapshot the URL too: route selectors may retain their URL value.
		if proxy == nil {
			tr.Proxy = nil
		} else {
			frozen := *proxy
			tr.Proxy = http.ProxyURL(&frozen)
		}
	}
	// A previously global idle budget must not multiply by the account count.
	// Preserve stricter caller limits and every dial/TLS/header timeout.
	if tr.MaxIdleConns <= 0 || tr.MaxIdleConns > accountMaxIdleConns {
		tr.MaxIdleConns = accountMaxIdleConns
	}
	if tr.MaxIdleConnsPerHost == 0 || tr.MaxIdleConnsPerHost > accountMaxIdleConnsPerHost {
		tr.MaxIdleConnsPerHost = accountMaxIdleConnsPerHost
	}
	if tr.IdleConnTimeout <= 0 || tr.IdleConnTimeout > idle {
		tr.IdleConnTimeout = idle
	}
	return tr
}

func (p *connectionPoolCache) transport(key connectionPoolKey, proxy *url.URL) http.RoundTripper {
	now := time.Now()
	p.mu.Lock()
	enabled, max, idle := p.settingsLocked()
	if !enabled {
		if !key.overrideProxy {
			p.mu.Unlock()
			return key.base
		}
		key.account = [sha256.Size]byte{}
	}
	var retired []http.RoundTripper
	for k, entry := range p.entries {
		if now.Sub(entry.used) >= idle {
			retired = append(retired, entry.transport)
			delete(p.entries, k)
		}
	}
	if entry := p.entries[key]; entry != nil {
		entry.used = now
		transport := entry.transport
		p.mu.Unlock()
		closePoolIdle(retired)
		return transport
	}
	for len(p.entries) >= max {
		var oldestKey connectionPoolKey
		var oldest *connectionPoolEntry
		for k, entry := range p.entries {
			if oldest == nil || entry.used.Before(oldest.used) {
				oldestKey, oldest = k, entry
			}
		}
		retired = append(retired, oldest.transport)
		delete(p.entries, oldestKey)
	}
	tr := cloneAccountTransport(key.base, proxy, key.overrideProxy, idle)
	var transport http.RoundTripper = tr
	if key.fingerprint {
		// Own both standard and uTLS pools in this bounded entry. Caching this
		// derived transport again in fingerprintTransports would keep it forever.
		transport = newFingerprintTransport(tr)
	}
	if p.entries == nil {
		p.entries = make(map[connectionPoolKey]*connectionPoolEntry)
	}
	p.entries[key] = &connectionPoolEntry{transport: transport, used: now}
	p.mu.Unlock()
	// No network operations, idle-connection callbacks or cancellation occurs
	// under the cache mutex. Eviction never closes an active response body.
	closePoolIdle(retired)
	return transport
}

// accountClientFor snapshots client policies and changes only standard network
// transports. An injected RoundTripper remains authoritative for its own I/O.
// A nil proxy leaves the base route unchanged; callers already resolved routing.
func (c *Client) accountClientFor(base *http.Client, a *auth.Auth, proxy *url.URL) *http.Client {
	cli := c.httpClientSnapshot(base)
	rt := cli.Transport
	if rt == nil {
		rt = http.DefaultTransport
	}
	tr, standard := rt.(*http.Transport)
	if !standard {
		return c.protocolClient(cli)
	}
	account, identified := accountConnectionKey(a)
	if !identified || !c.connectionPools.isEnabled() {
		if proxy != nil {
			// Preserve routing when isolation is disabled or before identity exists.
			// This compatibility cache remains bounded and scoped to this Client.
			key := connectionPoolKey{base: tr, overrideProxy: true, fingerprint: c.TLSFingerprint}
			key.proxy = sha256.Sum256([]byte(proxy.String()))
			cli.Transport = c.connectionPools.transport(key, proxy)
		}
		return c.protocolClient(cli)
	}
	key := connectionPoolKey{base: tr, account: account, fingerprint: c.TLSFingerprint}
	if proxy != nil {
		key.overrideProxy = true
		key.proxy = sha256.Sum256([]byte(proxy.String()))
	}
	cli.Transport = c.connectionPools.transport(key, proxy)
	return c.protocolClient(cli)
}
