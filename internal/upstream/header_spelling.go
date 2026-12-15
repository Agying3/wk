package upstream

import (
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// officialHeaderSpelling records known literal spellings, rather than changing
// every header to lowercase. Unknown names retain the caller's spelling. This
// aligns HTTP/1 header names only: net/http still controls their wire order,
// and HTTP/2 uses lowercase names as required by that protocol.
var officialHeaderSpelling = map[string]string{
	"accept":                      "Accept",
	"accept-encoding":             "Accept-Encoding",
	"accept-language":             "Accept-Language",
	"authorization":               "Authorization",
	"content-encoding":            "Content-Encoding",
	"content-length":              "Content-Length",
	"content-type":                "Content-Type",
	"cookie":                      "Cookie",
	"host":                        "Host",
	"origin":                      "Origin",
	"referer":                     "Referer",
	"trailer":                     "Trailer",
	"transfer-encoding":           "Transfer-Encoding",
	"user-agent":                  "User-Agent",
	"x-agent-intent":              "X-Agent-Intent",
	"x-agent-purpose":             "X-Agent-Purpose",
	"x-agent-runtime":             "X-Agent-Runtime",
	"x-agent-type":                "X-Agent-Type",
	"x-b3-sampled":                "X-B3-Sampled",
	"x-domain":                    "X-Domain",
	"x-private-data":              "X-Private-Data",
	"x-product":                   "X-Product",
	"x-requested-with":            "X-Requested-With",
	"x-user-id":                   "X-User-Id",
	"x-client-version":            "X-Client-Version",
	"x-client-platform":           "X-Client-Platform",
	"x-client-product":            "X-Client-Product",
	"x-device-token":              "X-Device-Token",
	"x-stainless-arch":            "x-stainless-arch",
	"x-stainless-lang":            "x-stainless-lang",
	"x-stainless-os":              "x-stainless-os",
	"x-stainless-package-version": "x-stainless-package-version",
	"x-stainless-retry-count":     "x-stainless-retry-count",
	"x-stainless-runtime":         "x-stainless-runtime",
	"x-stainless-runtime-version": "x-stainless-runtime-version",
	"x-stainless-timeout":         "x-stainless-timeout",
	"acp-connection-id":           "acp-connection-id",
	"x-codebuddy-request":         "x-codebuddy-request",
	"baggage":                     "baggage",
	"traceparent":                 "traceparent",
	"b3":                          "b3",
	"x-conversation-id":           "X-Conversation-ID",
	"x-conversation-message-id":   "X-Conversation-Message-ID",
	"x-conversation-request-id":   "X-Conversation-Request-ID",
	"x-request-id":                "X-Request-ID",
	"x-root-request-id":           "X-Root-Request-ID",
	"x-trace-id":                  "X-Trace-ID",
	"x-ide-type":                  "X-IDE-Type",
	"x-ide-name":                  "X-IDE-Name",
	"x-ide-version":               "X-IDE-Version",
	"x-b3-traceid":                "X-B3-TraceId",
	"x-b3-parentspanid":           "X-B3-ParentSpanId",
	"x-b3-spanid":                 "X-B3-SpanId",
}

// normalizeOfficialHeaderSpelling copies only the request value and its header
// map/value slices. Callers can continue to use Header.Get on the original;
// noncanonical official spellings belong only to the final transport request.
func normalizeOfficialHeaderSpelling(req *http.Request) *http.Request {
	if req == nil || len(req.Header) == 0 {
		return req
	}
	r2 := new(http.Request)
	*r2 = *req
	r2.Header = make(http.Header, len(req.Header))
	keys := make([]string, 0, len(req.Header))
	for key := range req.Header {
		keys = append(keys, key)
	}
	// Sorting makes case-duplicate merging deterministic, not the wire order.
	sort.Strings(keys)
	for _, key := range keys {
		name := key
		if want, ok := officialHeaderSpelling[strings.ToLower(key)]; ok {
			name = want
		}
		values := req.Header[key]
		if _, exists := r2.Header[name]; !exists && len(values) == 0 {
			r2.Header[name] = nil
		}
		r2.Header[name] = append(r2.Header[name], values...)
	}
	return r2
}

type officialHeaderSpellingTransport struct {
	base http.RoundTripper
}

func (t *officialHeaderSpellingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.base.RoundTrip(normalizeOfficialHeaderSpelling(req))
}

func (t *officialHeaderSpellingTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// wireClient retains every http.Client setting while applying spelling only at
// the final desktop transport boundary. Legacy clients are returned untouched.
func (c *Client) wireClient(base *http.Client) *http.Client {
	if c == nil || base == nil || !c.desktopHeaders() {
		return base
	}
	if _, ok := base.Transport.(*officialHeaderSpellingTransport); ok {
		return base
	}
	transport := base.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	copy := *base
	copy.Transport = &officialHeaderSpellingTransport{base: transport}
	redirect := base.CheckRedirect
	copy.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// Snapshot the initial origin before invoking caller code. The caller's
		// policy and error semantics remain authoritative, but a custom token
		// must never follow a redirect away from its original origin.
		var original clientRequestOrigin
		if len(via) > 0 {
			original = clientOrigin(via[0])
		}
		var err error
		if redirect != nil {
			err = redirect(req, via)
		} else if len(via) >= 10 {
			err = errors.New("stopped after 10 redirects")
		}
		// Run after the callback so it cannot inadvertently reintroduce a
		// device token on a cross-origin request while allowing the redirect.
		if req != nil && len(via) > 0 && (original.hostname == "" || original != clientOrigin(req)) {
			removeDeviceTokenHeader(req.Header)
		}
		return err
	}
	return &copy
}

type clientRequestOrigin struct {
	scheme, hostname, port string
}

func clientOrigin(req *http.Request) clientRequestOrigin {
	if req == nil || req.URL == nil {
		return clientRequestOrigin{}
	}
	origin := clientRequestOrigin{scheme: strings.ToLower(req.URL.Scheme), hostname: strings.ToLower(req.URL.Hostname()), port: req.URL.Port()}
	if origin.port == "" {
		switch origin.scheme {
		case "http":
			origin.port = "80"
		case "https":
			origin.port = "443"
		}
	} else if port, err := strconv.ParseUint(origin.port, 10, 16); err == nil {
		origin.port = strconv.FormatUint(port, 10)
	}
	return origin
}
