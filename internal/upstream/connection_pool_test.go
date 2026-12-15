package upstream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

func accountPoolResponse(t *testing.T, client *http.Client, endpoint string) string {
	t.Helper()
	resp, err := client.Get(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func accountPoolClient(t *testing.T, c *Client, a *auth.Auth) *http.Client {
	t.Helper()
	client, err := c.proxyClientFor(a)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func cleanupAccountPools(t *testing.T, c *Client) {
	t.Helper()
	t.Cleanup(func() { c.ConfigureConnPool(false, 0, 0) })
}

func accountPoolBase() *http.Transport {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	return base
}

func TestAccountConnectionPoolHTTPIdentityBoundaries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.RemoteAddr)
	}))
	defer srv.Close()
	base := accountPoolBase()
	defer base.CloseIdleConnections()
	c := New()
	c.HTTP = &http.Client{Transport: base, Timeout: time.Second}
	cleanupAccountPools(t, c)
	a := &auth.Auth{UID: "same-user", Domain: "workbuddy.cn", AccessToken: "before"}
	aFirst := accountPoolResponse(t, accountPoolClient(t, c, a), srv.URL)
	a.ApplyRefresh("after", "refresh-after", "", 0)
	if got := accountPoolResponse(t, accountPoolClient(t, c, a), srv.URL); got != aFirst {
		t.Fatal("access-token refresh replaced the account connection")
	}
	alias := &auth.Auth{UID: a.UID, Domain: a.Domain, AccessToken: "different-token"}
	if got := accountPoolResponse(t, accountPoolClient(t, c, alias), srv.URL); got != aFirst {
		t.Fatal("same account snapshot did not reuse its connection")
	}
	other := &auth.Auth{UID: "other-user", Domain: a.Domain}
	otherConn := accountPoolResponse(t, accountPoolClient(t, c, other), srv.URL)
	global := &auth.Auth{UID: a.UID, Domain: "https://api.workbuddy.ai/"}
	globalConn := accountPoolResponse(t, accountPoolClient(t, c, global), srv.URL)
	if otherConn == aFirst || globalConn == aFirst || otherConn == globalConn {
		t.Fatal("distinct UID or region shared a TCP connection")
	}
	globalAlias := &auth.Auth{UID: a.UID, Domain: "www.codebuddy.ai"}
	if got := accountPoolResponse(t, accountPoolClient(t, c, globalAlias), srv.URL); got != globalConn {
		t.Fatal("equivalent normalized regions split the account pool")
	}
	if got := accountPoolResponse(t, accountPoolClient(t, c, a), srv.URL); got != aFirst {
		t.Fatal("another account displaced an unexpired cached connection")
	}
	// A new Client may deliberately share the configured base pointer, but must
	// not share an already established account connection.
	second := New()
	second.HTTP = &http.Client{Transport: base, Timeout: time.Second}
	cleanupAccountPools(t, second)
	if got := accountPoolResponse(t, accountPoolClient(t, second, a), srv.URL); got == aFirst {
		t.Fatal("independent Clients shared an account pool")
	}
	replacement := base.Clone()
	defer replacement.CloseIdleConnections()
	c.HTTP = &http.Client{Transport: replacement, Timeout: time.Second}
	if got := accountPoolResponse(t, accountPoolClient(t, c, a), srv.URL); got == aFirst {
		t.Fatal("replacement base transport reused a stale pool")
	}
}

func TestAccountConnectionPoolSameHTTPProxyIsolated(t *testing.T) {
	var proxyHits atomic.Int32
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if !r.URL.IsAbs() {
			t.Error("HTTP proxy did not receive an absolute request URL")
		}
		io.WriteString(w, r.RemoteAddr)
	}))
	defer proxyServer.Close()
	proxyURL, _ := url.Parse(proxyServer.URL)
	c := New()
	c.HTTP = &http.Client{Transport: accountPoolBase(), Timeout: time.Second}
	cleanupAccountPools(t, c)
	var selections, observations atomic.Int32
	c.DialProxy = func(string, string) (*url.URL, error) {
		selections.Add(1)
		return proxyURL, nil
	}
	requestClient := func(a *auth.Auth) *http.Client {
		ctx := WithProxyObserver(context.Background(), func(selected *url.URL) {
			if selected == nil || selected.String() != proxyURL.String() {
				t.Error("proxy observer lost the selected route")
			}
			observations.Add(1)
		})
		client, err := c.proxyClientForContext(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	a, b := &auth.Auth{UID: "proxy-a"}, &auth.Auth{UID: "proxy-b"}
	first := accountPoolResponse(t, requestClient(a), "http://pool-fixture.invalid/request")
	second := accountPoolResponse(t, requestClient(b), "http://pool-fixture.invalid/request")
	repeat := accountPoolResponse(t, requestClient(a), "http://pool-fixture.invalid/request")
	if first == second || first != repeat {
		t.Fatal("accounts sharing a proxy did not retain independent reusable connections")
	}
	if proxyHits.Load() != 3 || selections.Load() != 3 || observations.Load() != 3 {
		t.Fatal("account cache bypassed route selection or observation")
	}
}

func TestAccountConnectionPoolTLSAndCONNECTIsolated(t *testing.T) {
	for _, fingerprint := range []bool{false, true} {
		for _, proxied := range []bool{false, true} {
			t.Run(fmt.Sprintf("fingerprint=%v/proxy=%v", fingerprint, proxied), func(t *testing.T) {
				var handshakes atomic.Int32
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					io.WriteString(w, r.RemoteAddr)
				}))
				srv.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
					handshakes.Add(1)
					return nil, nil
				}}
				srv.StartTLS()
				defer srv.Close()
				roots := x509.NewCertPool()
				roots.AddCert(srv.Certificate())
				base := accountPoolBase()
				base.TLSClientConfig = &tls.Config{RootCAs: roots}
				c := New()
				c.HTTP = &http.Client{Transport: base, Timeout: 2 * time.Second}
				c.TLSFingerprint = fingerprint
				cleanupAccountPools(t, c)
				var connects *atomic.Int32
				if proxied {
					proxyURL, hits := connectFixture(t)
					connects = hits
					c.DialProxy = func(string, string) (*url.URL, error) { return proxyURL, nil }
				}
				a, b := &auth.Auth{UID: "tls-a"}, &auth.Auth{UID: "tls-b"}
				first := accountPoolResponse(t, accountPoolClient(t, c, a), srv.URL)
				second := accountPoolResponse(t, accountPoolClient(t, c, b), srv.URL)
				repeat := accountPoolResponse(t, accountPoolClient(t, c, a), srv.URL)
				if first == second || repeat != first || handshakes.Load() != 2 {
					t.Fatalf("TLS reuse or isolation failed: handshakes=%d", handshakes.Load())
				}
				if connects != nil && connects.Load() != 2 {
					t.Fatalf("accounts shared a proxy tunnel: CONNECTs=%d", connects.Load())
				}
			})
		}
	}
}

func TestAccountConnectionPoolEvictionPreservesInflightResponse(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream" {
			io.WriteString(w, "first-")
			w.(http.Flusher).Flush()
			close(started)
			<-release
			io.WriteString(w, "last")
			return
		}
		io.WriteString(w, r.RemoteAddr)
	}))
	defer srv.Close()
	var releaseOnce sync.Once
	releaseResponse := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseResponse()
	c := New()
	c.HTTP = &http.Client{Transport: accountPoolBase(), Timeout: 3 * time.Second}
	c.ConfigureConnPool(true, 1, 300)
	cleanupAccountPools(t, c)
	a := &auth.Auth{UID: "inflight"}
	resp, err := accountPoolClient(t, c, a).Get(srv.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	<-started
	first := make([]byte, len("first-"))
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatal(err)
	}
	// This must complete while the first response body remains blocked. It
	// evicts A with max=1; it must neither hold the cache lock nor cancel A.
	accountPoolResponse(t, accountPoolClient(t, c, &auth.Auth{UID: "evictor"}), srv.URL)
	if c.ConnPoolSize() != 1 {
		t.Fatal("pool capacity was not enforced")
	}
	// Configuration replacement also closes idle only, including while A's old
	// evicted transport still carries an active body.
	c.ConfigureConnPool(true, 2, 60)
	releaseResponse()
	tail, err := io.ReadAll(resp.Body)
	if err != nil || string(first)+string(tail) != "first-last" {
		t.Fatalf("eviction interrupted the in-flight body: %q %v", tail, err)
	}
}

func TestAccountConnectionPoolIdleAndConfigurationBounds(t *testing.T) {
	c := New()
	cleanupAccountPools(t, c)
	base := accountPoolBase()
	base.ResponseHeaderTimeout = 900 * time.Millisecond
	base.TLSHandshakeTimeout = 700 * time.Millisecond
	base.MaxIdleConns, base.MaxIdleConnsPerHost = 1000, 500
	base.IdleConnTimeout = time.Hour
	c.HTTP = &http.Client{Transport: base}
	a, b := &auth.Auth{UID: "idle-a"}, &auth.Auth{UID: "idle-b"}
	first := accountPoolClient(t, c, a).Transport.(*http.Transport)
	if first.MaxIdleConns > accountMaxIdleConns || first.MaxIdleConnsPerHost > accountMaxIdleConnsPerHost || first.IdleConnTimeout != defaultConnectionPoolIdle {
		t.Fatal("per-account idle resources are unbounded")
	}
	if first.ResponseHeaderTimeout != base.ResponseHeaderTimeout || first.TLSHandshakeTimeout != base.TLSHandshakeTimeout {
		t.Fatal("account pool changed upstream timeout policy")
	}
	// Move the cache timestamp instead of sleeping a wall-clock idle period.
	c.connectionPools.mu.Lock()
	for _, entry := range c.connectionPools.entries {
		entry.used = time.Now().Add(-defaultConnectionPoolIdle - time.Second)
	}
	c.connectionPools.mu.Unlock()
	accountPoolClient(t, c, b)
	if next := accountPoolClient(t, c, a).Transport; next == first {
		t.Fatal("expired account transport was reused")
	}
	c.ConfigureConnPool(true, 0, 0)
	if c.ConnPoolSize() != 2 {
		t.Fatal("unchanged default configuration unnecessarily replaced the pools")
	}
	c.ConfigureConnPool(false, 0, 0)
	if got := accountPoolClient(t, c, a).Transport; got != base || c.ConnPoolSize() != 0 {
		t.Fatal("disabled isolation did not return to the base transport")
	}
	c.ConfigureConnPool(true, 1, 1)
	tr := accountPoolClient(t, c, a).Transport.(*http.Transport)
	if tr.IdleConnTimeout != time.Second {
		t.Fatal("configured idle limit was not applied")
	}
	accountPoolClient(t, c, b)
	if c.ConnPoolSize() != 1 {
		t.Fatal("configured capacity was not applied")
	}
}

func TestAccountConnectionPoolPreservesClientPolicyAndCustomTransport(t *testing.T) {
	jar, _ := cookiejar.New(nil)
	redirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var requests atomic.Int32
	rt := accountPoolRoundTripper(func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(http.NoBody), Header: make(http.Header)}, nil
	})
	c := New()
	c.HTTP = &http.Client{Transport: rt, Timeout: 125 * time.Millisecond, CheckRedirect: redirect, Jar: jar}
	c.TLSFingerprint = true
	proxyURL, _ := url.Parse("http://127.0.0.1:9")
	c.DialProxy = func(string, string) (*url.URL, error) { return proxyURL, nil }
	client := accountPoolClient(t, c, &auth.Auth{UID: "custom"})
	if client.Timeout != c.HTTP.Timeout || client.Jar != jar || client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("client snapshot lost timeout, cookie or redirect policy")
	}
	accountPoolResponse(t, client, "https://fixture.invalid/")
	if requests.Load() != 1 || c.ConnPoolSize() != 0 {
		t.Fatal("account isolation replaced the injected RoundTripper")
	}
}

type accountPoolRoundTripper func(*http.Request) (*http.Response, error)

func (f accountPoolRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAccountConnectionPoolCancellationAndConcurrentLookup(t *testing.T) {
	var dials atomic.Int32
	dialStarted := make(chan struct{})
	base := accountPoolBase()
	base.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		dials.Add(1)
		close(dialStarted)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	c := New()
	c.HTTP = &http.Client{Transport: base, Timeout: time.Second}
	cleanupAccountPools(t, c)
	a := &auth.Auth{UID: "concurrent"}
	var wg sync.WaitGroup
	transports := make(chan http.RoundTripper, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client, err := c.proxyClientFor(a)
			if err != nil {
				t.Error(err)
				return
			}
			transports <- client.Transport
		}()
	}
	wg.Wait()
	close(transports)
	var shared http.RoundTripper
	for rt := range transports {
		if shared != nil && rt != shared {
			t.Fatal("concurrent lookup created multiple account transports")
		}
		shared = rt
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://cancel-fixture.invalid/", nil)
	client := accountPoolClient(t, c, a)
	finished := make(chan error, 1)
	go func() {
		_, err := client.Do(req)
		finished <- err
	}()
	select {
	case <-dialStarted:
	case <-time.After(time.Second):
		t.Fatal("derived transport did not use the configured dialer")
	}
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) || dials.Load() != 1 {
			t.Fatalf("derived transport lost request cancellation: %v dials=%d", err, dials.Load())
		}
	case <-time.After(time.Second):
		t.Fatal("request cancellation did not unblock the derived transport")
	}
}

func TestAccountConnectionPoolGrowthRouteUsesPrivateFixedConnection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.RemoteAddr) }))
	defer srv.Close()
	c := New()
	c.HTTP = &http.Client{Transport: accountPoolBase(), Timeout: time.Second}
	cleanupAccountPools(t, c)
	var selected atomic.Int32
	c.GrowthRoutePlan = func(context.Context, string, string) ([]string, bool, func(context.Context) (*url.URL, func(), error), error) {
		return nil, true, func(context.Context) (*url.URL, func(), error) {
			selected.Add(1)
			return nil, nil, nil
		}, nil
	}
	a, b := &auth.Auth{UID: "growth-a"}, &auth.Auth{UID: "growth-b"}
	ordinary := accountPoolResponse(t, accountPoolClient(t, c, a), srv.URL)
	first, second := c.PrepareGrowthRoute(context.Background(), a), c.PrepareGrowthRoute(context.Background(), b)
	defer first.Release()
	defer second.Release()
	// If the fixed-route lookup consults normal selection it would fail closed.
	c.DialProxy = func(string, string) (*url.URL, error) { return nil, errNoNode }
	firstClient := accountPoolClient(t, c, first.Auth)
	firstConn := accountPoolResponse(t, firstClient, srv.URL)
	secondConn := accountPoolResponse(t, accountPoolClient(t, c, second.Auth), srv.URL)
	if firstConn == ordinary || firstConn == secondConn || accountPoolResponse(t, accountPoolClient(t, c, first.Auth), srv.URL) != firstConn {
		t.Fatal("direct fixed routes did not keep private reusable account connections")
	}
	if selected.Load() != 2 {
		t.Fatal("fixed route was acquired again during request lookup")
	}
	first.Release()
	if _, err := firstClient.Get(srv.URL); err == nil {
		t.Fatal("released fixed route continued to issue requests")
	}
}
