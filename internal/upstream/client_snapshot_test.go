package upstream

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"sync"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

func TestRequestTimeoutSnapshotsRetainConfiguration(t *testing.T) {
	for _, fingerprint := range []bool{false, true} {
		name := "standard"
		if fingerprint {
			name = "fingerprint"
		}
		t.Run(name, func(t *testing.T) {
			c := New()
			c.TLSFingerprint = fingerprint
			jar, _ := cookiejar.New(nil)
			c.HTTP.Jar = jar
			c.HTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			c.SetRequestTimeout(time.Second)
			a := &auth.Auth{UID: "account"}
			direct, err := c.proxyClientFor(a)
			if err != nil {
				t.Fatal(err)
			}
			directAgain, err := c.proxyClientFor(a)
			if err != nil {
				t.Fatal(err)
			}
			if direct == c.HTTP || direct.Jar != jar || direct.CheckRedirect(nil, nil) != http.ErrUseLastResponse || direct.Transport != directAgain.Transport {
				t.Fatal("direct snapshot lost policy or transport reuse")
			}
			proxyURL, _ := url.Parse("http://127.0.0.1:31081")
			c.DialProxy = func(string, string) (*url.URL, error) { return proxyURL, nil }
			proxied, err := c.proxyClientFor(a)
			if err != nil {
				t.Fatal(err)
			}
			proxiedAgain, err := c.proxyClientFor(a)
			if err != nil {
				t.Fatal(err)
			}
			if proxied.Jar != jar || proxied.CheckRedirect(nil, nil) != http.ErrUseLastResponse || proxied.Transport != proxiedAgain.Transport || proxied.Transport == direct.Transport {
				t.Fatal("proxy snapshot lost policy or isolated transport reuse")
			}
			route := c.PrepareGrowthRoute(context.Background(), a)
			defer route.Release()
			pinned, err := c.proxyClientFor(route.Auth)
			if err != nil {
				t.Fatal(err)
			}
			c.SetRequestTimeout(2 * time.Second)
			for _, cli := range []*http.Client{direct, proxied, pinned} {
				if cli.Timeout != time.Second {
					t.Fatal("runtime update mutated an existing request/task snapshot")
				}
			}
			updated, err := c.proxyClientFor(a)
			if err != nil || updated.Timeout != 2*time.Second || c.RequestPolicy(false).Total != 2*time.Second {
				t.Fatalf("new request missed timeout update: client=%+v err=%v", updated, err)
			}
		})
	}
}

// All requests use an injected fake RoundTripper. Proxy and fingerprint clients
// are acquired (never dialled), exercising their snapshot paths under -race.
func TestRequestTimeoutConcurrentSnapshots(t *testing.T) {
	c := testClient(func(*http.Request) (*http.Response, error) {
		return jsonResp(http.StatusOK, `{"code":0,"data":{}}`), nil
	})
	c.TLSFingerprint = true
	c.SetRequestTimeout(time.Second)
	standard := New()
	standard.TLSFingerprint = true
	proxyURL, _ := url.Parse("http://127.0.0.1:31082")
	c.DialProxy = func(uid, _ string) (*url.URL, error) {
		if uid == "proxy" {
			return proxyURL, nil
		}
		return nil, nil
	}
	direct, proxied := &auth.Auth{UID: "direct"}, &auth.Auth{UID: "proxy"}
	start := make(chan struct{})
	var wg sync.WaitGroup
	work := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range 300 {
				f()
			}
		}()
	}
	work(func() {
		c.SetRequestTimeout(time.Second)
		c.SetRequestTimeout(2 * time.Second)
		standard.SetRequestTimeout(time.Second)
		standard.SetRequestTimeout(2 * time.Second)
	})
	work(func() {
		req, _ := http.NewRequest(http.MethodGet, "https://fake.invalid/snapshot", nil)
		if _, err := c.doJSON(req, direct); err != nil {
			t.Error(err)
		}
	})
	work(func() {
		for _, a := range []*auth.Auth{nil, direct, proxied} {
			cli, err := c.proxyClientFor(a)
			if err != nil {
				t.Error(err)
				continue
			}
			_ = cli.Timeout
		}
	})
	work(func() { _ = c.protocolClient(c.HTTP).Timeout })
	work(func() { _ = standard.protocolClient(standard.HTTP).Timeout })
	work(func() {
		for _, a := range []*auth.Auth{direct, proxied} {
			route := c.PrepareGrowthRoute(context.Background(), a)
			cli, err := c.proxyClientFor(route.Auth)
			if err != nil {
				t.Error(err)
			} else {
				_ = cli.Timeout
			}
			route.Release()
		}
	})
	close(start)
	wg.Wait()
}
