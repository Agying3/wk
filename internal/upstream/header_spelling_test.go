package upstream

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type spellingCaptureTransport struct {
	request *http.Request
	closed  bool
}

func (t *spellingCaptureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.request = req
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
}

func (t *spellingCaptureTransport) CloseIdleConnections() { t.closed = true }

func TestOfficialHeaderSpellingClonesOnlyHeaders(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "https://example.test", strings.NewReader("{}"))
	req.Header.Set("X-Request-ID", "fixture-request")
	req.Header.Set("X-IDE-Version", "5.11.7")
	req.Header.Set("X-Stainless-OS", "MacOS")
	req.Header.Set("ACP-Connection-ID", "fixture-connection")
	req.Header["Vendor-Mixed-ID"] = []string{"unknown-value"}
	before := req.Header.Clone()
	got := normalizeOfficialHeaderSpelling(req)
	if got == req || got.URL != req.URL || got.Body != req.Body || got.Context() != req.Context() {
		t.Fatal("normalizer changed request state beyond its headers")
	}
	for key, want := range map[string]string{"X-Request-ID": "fixture-request", "X-IDE-Version": "5.11.7", "x-stainless-os": "MacOS", "acp-connection-id": "fixture-connection", "Vendor-Mixed-ID": "unknown-value"} {
		if !reflect.DeepEqual(got.Header[key], []string{want}) {
			t.Errorf("header spelling %s was not retained", key)
		}
	}
	got.Header["X-Request-ID"][0] = "mutated"
	got.Header["Vendor-Mixed-ID"][0] = "mutated"
	if !reflect.DeepEqual(req.Header, before) || req.Header.Get("X-Request-ID") != "fixture-request" {
		t.Fatal("normalizer mutated caller headers or shared a value slice")
	}
	if normalizeOfficialHeaderSpelling(nil) != nil {
		t.Fatal("nil request changed")
	}
}

func TestOfficialHeaderSpellingPreservesSpecialCanonicalNames(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "https://example.test", strings.NewReader("{}"))
	for _, key := range []string{"user-agent", "host", "content-length", "transfer-encoding", "trailer", "accept-encoding"} {
		req.Header[key] = []string{"fixture"}
	}
	got := normalizeOfficialHeaderSpelling(req)
	for _, key := range []string{"User-Agent", "Host", "Content-Length", "Transfer-Encoding", "Trailer", "Accept-Encoding"} {
		if len(got.Header[key]) != 1 {
			t.Errorf("net/http special header %s is not canonical", key)
		}
		if _, exists := got.Header[strings.ToLower(key)]; exists {
			t.Errorf("net/http special header %s remains lowercase", key)
		}
	}
	// Check actual HTTP/1 serialization: User-Agent must not fall back to Go,
	// and Host/Content-Length must not gain duplicate lines.
	req.Header = http.Header{
		"user-agent": {"fixture-agent"}, "accept-encoding": {"gzip, deflate, br"},
		"host": {"must-not-duplicate.test"}, "content-length": {"999"},
		"x-request-id": {"fixture-request"},
	}
	var wire bytes.Buffer
	if err := normalizeOfficialHeaderSpelling(req).Write(&wire); err != nil {
		t.Fatal(err)
	}
	raw := wire.String()
	for _, key := range []string{"User-Agent", "Accept-Encoding", "Host", "Content-Length"} {
		if strings.Count(raw, "\r\n"+key+": ") != 1 {
			t.Errorf("HTTP/1 output has missing or duplicate %s", key)
		}
	}
	if !strings.Contains(raw, "\r\nUser-Agent: fixture-agent\r\n") || !strings.Contains(raw, "\r\nContent-Length: 2\r\n") || !strings.Contains(raw, "\r\nX-Request-ID: fixture-request\r\n") || strings.Contains(raw, "Go-http-client") {
		t.Fatal("header spelling changed net/http serialization semantics")
	}
}

func TestOfficialHeaderSpellingMergesCaseDuplicatesWithoutLosingValues(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://example.test", nil)
	req.Header = http.Header{"X-Request-ID": {"first"}, "X-Request-Id": {"second"}, "x-request-id": {"third"}}
	got := normalizeOfficialHeaderSpelling(req)
	if len(got.Header) != 1 || !reflect.DeepEqual(got.Header["X-Request-ID"], []string{"first", "second", "third"}) {
		t.Fatal("case duplicate values were lost or merged nondeterministically")
	}
}

func TestWireClientPreservesHTTPSettingsAndLegacyOptOut(t *testing.T) {
	capture := &spellingCaptureTransport{}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	redirectChecked := false
	base := &http.Client{Transport: capture, Timeout: 19 * time.Second, Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { redirectChecked = true; return http.ErrUseLastResponse }}
	c := &Client{ClientSettings: DefaultClientSettings()}
	wire := c.wireClient(base)
	if wire == base || wire.Timeout != base.Timeout || wire.Jar != jar || base.Transport != capture {
		t.Fatal("wire client did not retain the HTTP client snapshot")
	}
	if wire.CheckRedirect(nil, nil) != http.ErrUseLastResponse || !redirectChecked {
		t.Fatal("redirect policy was replaced")
	}
	if c.wireClient(wire) != wire {
		t.Fatal("transport wrapper was installed twice")
	}
	wire.CloseIdleConnections()
	if !capture.closed {
		t.Fatal("transport wrapper lost idle connection cleanup")
	}
	req, _ := http.NewRequest(http.MethodGet, "https://example.test", nil)
	req.Header.Set("X-Request-ID", "fixture-request")
	resp, err := wire.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if capture.request == req || !reflect.DeepEqual(capture.request.Header["X-Request-ID"], []string{"fixture-request"}) || req.Header.Get("X-Request-ID") != "fixture-request" {
		t.Fatal("wire transport did not isolate header spelling")
	}
	for _, profile := range []string{"", "legacy"} {
		c.HeaderProfile = profile
		if c.wireClient(base) != base {
			t.Fatalf("%s profile lost its historical transport", profile)
		}
	}
	c.HeaderProfile = "desktop"
	withDefaultTransport := c.wireClient(&http.Client{})
	if withDefaultTransport.Transport.(*officialHeaderSpellingTransport).base != http.DefaultTransport || c.wireClient(nil) != nil {
		t.Fatal("default/nil HTTP client handling changed")
	}
}

func TestWireClientStripsDeviceTokenAcrossOrigins(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		for _, callback := range []bool{false, true} {
			for _, otherHost := range []bool{false, true} {
				t.Run(strconv.Itoa(status)+"/callback="+strconv.FormatBool(callback)+"/other-host="+strconv.FormatBool(otherHost), func(t *testing.T) {
					type observedRequest struct{ token, marker, method, body string }
					received := make(chan observedRequest, 1)
					target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						body, _ := io.ReadAll(r.Body)
						received <- observedRequest{r.Header.Get("X-Device-Token"), r.Header.Get("X-Keep"), r.Method, string(body)}
						w.WriteHeader(http.StatusOK)
					}))
					defer target.Close()
					targetURL := target.URL
					if otherHost {
						targetURL = strings.Replace(targetURL, "127.0.0.1", "localhost", 1)
					}
					source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						http.Redirect(w, r, targetURL+"/target", status)
					}))
					defer source.Close()
					base := source.Client()
					calls := 0
					if callback {
						base.CheckRedirect = func(req *http.Request, via []*http.Request) error {
							calls++
							if len(via) != 1 || via[0].URL.String() != source.URL+"/start" {
								t.Error("custom redirect callback lost the original request")
							}
							req.Header.Set("X-Device-Token", "dummy-callback-token")
							req.Header["x-device-token"] = []string{"dummy-callback-lowercase-token"}
							req.Header.Set("X-Keep", "callback-value")
							return nil
						}
					}
					c := &Client{ClientSettings: DefaultClientSettings()}
					req, _ := http.NewRequest(http.MethodPost, source.URL+"/start", strings.NewReader("fixture-body"))
					req.Header.Set("X-Device-Token", "dummy-original-sdk-token")
					req.Header.Set("X-Keep", "original-value")
					resp, err := c.wireClient(base).Do(req)
					if err != nil {
						t.Fatal(err)
					}
					resp.Body.Close()
					got := <-received
					wantMarker := "original-value"
					if callback {
						wantMarker = "callback-value"
					}
					if got.token != "" || got.marker != wantMarker || callback && calls != 1 {
						t.Fatal("cross-origin token leaked or callback behavior changed")
					}
					if status == http.StatusTemporaryRedirect && (got.method != http.MethodPost || got.body != "fixture-body") {
						t.Fatal("307 redirect method/body behavior changed")
					}
					if status == http.StatusFound && got.method != http.MethodGet {
						t.Fatal("302 redirect method behavior changed")
					}
					if req.Header.Get("X-Device-Token") != "dummy-original-sdk-token" || !callback && base.CheckRedirect != nil {
						t.Fatal("wire client mutated the original request or client")
					}
				})
			}
		}
	}
}

func TestWireClientRetainsDeviceTokenOnSameOriginRedirect(t *testing.T) {
	received := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/target", http.StatusTemporaryRedirect)
			return
		}
		received <- r.Header.Get("X-Device-Token")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := &Client{ClientSettings: DefaultClientSettings()}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/start", nil)
	req.Header.Set("X-Device-Token", "dummy-original-sdk-token")
	resp, err := c.wireClient(srv.Client()).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if <-received != "dummy-original-sdk-token" {
		t.Fatal("same-origin redirect lost its token")
	}
}

func TestWireClientPreservesRedirectErrors(t *testing.T) {
	sentinel := errors.New("fixture callback refusal")
	for _, stop := range []error{sentinel, http.ErrUseLastResponse} {
		t.Run(stop.Error(), func(t *testing.T) {
			var targetRequests atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				targetRequests.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer target.Close()
			source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL, http.StatusFound)
			}))
			defer source.Close()
			base, calls := source.Client(), 0
			var redirected *http.Request
			base.CheckRedirect = func(req *http.Request, via []*http.Request) error {
				calls++
				redirected = req
				req.Header.Set("X-Device-Token", "dummy-callback-token")
				return stop
			}
			c := &Client{ClientSettings: DefaultClientSettings()}
			req, _ := http.NewRequest(http.MethodGet, source.URL, nil)
			req.Header.Set("X-Device-Token", "dummy-original-sdk-token")
			resp, err := c.wireClient(base).Do(req)
			if stop == http.ErrUseLastResponse {
				if err != nil || resp == nil || resp.StatusCode != http.StatusFound {
					t.Fatal("ErrUseLastResponse semantics changed")
				}
			} else if !errors.Is(err, sentinel) {
				t.Fatal("custom callback error was replaced")
			}
			if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
			if calls != 1 || targetRequests.Load() != 0 || redirected == nil || redirected.Header.Get("X-Device-Token") != "" {
				t.Fatal("redirect refusal or final token stripping changed")
			}
		})
	}
}

func TestWireClientPreservesDefaultRedirectLimit(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, "/again", http.StatusFound)
	}))
	defer srv.Close()
	base := srv.Client()
	c := &Client{ClientSettings: DefaultClientSettings()}
	resp, err := c.wireClient(base).Get(srv.URL)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") || requests.Load() != 10 || base.CheckRedirect != nil {
		t.Fatal("default redirect limit or original client changed")
	}
}

func TestWireClientCustomRedirectPolicyCanExceedDefaultLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
		if n < 12 {
			http.Redirect(w, r, "/"+strconv.Itoa(n+1), http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	base, calls := srv.Client(), 0
	base.CheckRedirect = func(*http.Request, []*http.Request) error { calls++; return nil }
	c := &Client{ClientSettings: DefaultClientSettings()}
	resp, err := c.wireClient(base).Get(srv.URL + "/0")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || calls != 12 {
		t.Fatal("custom redirect policy gained a default hop limit")
	}
}

func TestClientOriginUsesSchemeHostnameAndEffectivePort(t *testing.T) {
	for _, tc := range []struct {
		from, to string
		same     bool
	}{
		{"https://EXAMPLE.test/start", "https://example.test:443/target", true},
		{"http://example.test/start", "http://example.test:00080/target", true},
		{"https://example.test/start", "http://example.test/target", false},
		{"https://example.test/start", "https://other.test/target", false},
		{"https://example.test/start", "https://example.test:444/target", false},
	} {
		from, fromErr := http.NewRequest(http.MethodGet, tc.from, nil)
		to, toErr := http.NewRequest(http.MethodGet, tc.to, nil)
		if fromErr != nil || toErr != nil {
			t.Fatal("invalid origin test fixture")
		}
		if (clientOrigin(from) == clientOrigin(to)) != tc.same {
			t.Fatal("redirect origin did not use scheme, hostname and effective port")
		}
	}
}
