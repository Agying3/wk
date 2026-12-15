package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/upstream"
)

func riskChatRequest(h http.Handler, stream bool) *httptest.ResponseRecorder {
	body := `{"model":"glm-5.2","messages":[{"role":"user","content":"fixture"}],"stream":false}`
	if stream {
		body = strings.Replace(body, `"stream":false`, `"stream":true`, 1)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	return w
}

func riskTestAccounts() []*auth.Auth {
	return []*auth.Auth{
		{UID: "risk-first", AccessToken: "risk-first-token", ExpiresAt: 9999999999},
		{UID: "risk-second", AccessToken: "risk-second-token", ExpiresAt: 9999999999},
		{UID: "risk-third", AccessToken: "risk-third-token", ExpiresAt: 9999999999},
	}
}

func TestExplicitRestrictionStopsHTTPJSONAndFirstSSEFrame(t *testing.T) {
	for _, denial := range []string{
		`{"code":11140,"msg":"request illegal"}`,
		`{"error":{"code":"11140","message":"账号存在异常行为，已被限制使用"}}`,
		`{"code":11140,"displayMsg":{"en":"Your account has been restricted due to unusual activity"}}`,
	} {
		for _, wire := range []string{"http", "sse", "json200"} {
			for _, stream := range []bool{false, true} {
				calls := 0
				up := newFakeUpstream(t, func(string) (int, string, bool) {
					calls++
					if wire == "http" {
						return 403, denial, false
					}
					if wire == "json200" {
						return 200, denial, false
					}
					return 200, "data:" + denial + "\r\n\r\n" + sseOK, true
				})
				pool := testPoolWith(riskTestAccounts()...)
				pool.SetCredits("risk-first", 2000)
				h := newTestHandler(t, Config{Pool: pool, Upstream: up, MaxRotate: 3, RestrictionHold: time.Hour})
				w := riskChatRequest(h, stream)
				if w.Code != 403 || calls != 1 || !strings.Contains(w.Body.String(), "upstream_account_restricted") {
					t.Fatalf("wire=%s stream=%t code=%d calls=%d body=%s", wire, stream, w.Code, calls, w.Body)
				}
				for _, st := range pool.List() {
					if st.InFlight != 0 || st.Disabled != (st.UID == "risk-first") || st.UID != "risk-first" && st.ErrTotal != 0 {
						t.Fatalf("wire=%s unrelated account penalty or leaked lease: %+v", wire, st)
					}
				}
				if h.restrictions.remaining("cn") != 0 {
					t.Fatal("one restricted UID paused other accounts")
				}
			}
		}
	}
}

func TestRestrictionWaveStopsNewChatWithoutLeakingThroughAuthentication(t *testing.T) {
	calls := 0
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		calls++
		return 403, `{"code":11140,"msg":"request illegal"}`, false
	})
	pool := testPoolWith(riskTestAccounts()...)
	h := newTestHandler(t, Config{Pool: pool, Upstream: up, MaxRotate: 5, RestrictionHold: time.Hour})
	for i := 0; i < 2; i++ {
		if w := riskChatRequest(h, true); w.Code != 403 {
			t.Fatalf("restriction %d: %d %s", i, w.Code, w.Body)
		}
	}
	w := riskChatRequest(h, true)
	if w.Code != 503 || calls != 2 || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "upstream_restriction_hold") {
		t.Fatalf("wave did not stop dispatch: code=%d calls=%d headers=%v body=%s", w.Code, calls, w.Header(), w.Body)
	}
	unauthenticated := riskChatRequest(h.Handler, true)
	if unauthenticated.Code != 401 || unauthenticated.Header().Get("Retry-After") != "" || strings.Contains(unauthenticated.Body.String(), "restriction_hold") {
		t.Fatal("protection state leaked before authentication")
	}
	healthy := 0
	for _, st := range pool.List() {
		if !st.Disabled && st.ErrTotal == 0 && st.RiskStrikes == 0 && st.InFlight == 0 {
			healthy++
		}
	}
	if healthy != 1 {
		t.Fatalf("remaining account was penalized: %+v", pool.List())
	}
}

func TestRegionalRestrictionDoesNotPauseGlobalOrCodeArts(t *testing.T) {
	up := newFakeUpstream(t, func(token string) (int, string, bool) {
		if token != "Bearer global-token" {
			t.Errorf("paused CN account dispatched: %q", token)
		}
		return 200, sseOK, true
	})
	pool := testPoolWith(append(riskTestAccounts(), &auth.Auth{UID: "global", AccessToken: "global-token", Domain: "www.workbuddy.ai", ExpiresAt: 9999999999})...)
	h := newTestHandler(t, Config{Pool: pool, Upstream: up, RestrictionHold: time.Hour})
	h.restrictions.note("cn", "one", time.Hour, 2)
	h.restrictions.note("cn", "two", time.Hour, 2)
	if w := riskChatRequest(h, false); w.Code != 200 {
		t.Fatalf("global account was paused: %d %s", w.Code, w.Body)
	}
	codeArts, _, protocol, _, _ := codeArtsHarness(t)
	codeArts.cfg.RestrictionHold = time.Hour
	codeArts.restrictions.note("cn", "one", time.Hour, 2)
	codeArts.restrictions.note("cn", "two", time.Hour, 2)
	codeArts.waf.noteWAF("one")
	codeArts.waf.noteWAF("two")
	w := codeArtsRequest(codeArts, http.MethodPost, "/v1/chat/completions", testAPIKey, `{"model":"codearts/Native-Model","messages":[{"role":"user","content":"hello"}]}`)
	if w.Code != 200 || len(protocol.calls) != 1 || w.Header().Get("Retry-After") != "" {
		t.Fatalf("WorkBuddy protection affected CodeArts: %d %s", w.Code, w.Body)
	}
}

func TestLateSSERestrictionDisablesOnlyObservedAccountAndStopsContent(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, passthrough := range []bool{false, true} {
			calls := 0
			wire := "data: {\"choices\":[{\"delta\":{\"content\":\"before-denial\"}}]}\n\n" +
				"data: {\"error\":{\"code\":11140,\"message\":\"request illegal\"}}\n\n" +
				"data: {\"choices\":[{\"delta\":{\"content\":\"after-denial\"}}]}\n\ndata: [DONE]\n\n"
			up := newFakeUpstream(t, func(string) (int, string, bool) { calls++; return 200, wire, true })
			pool := testPoolWith(riskTestAccounts()...)
			h := newTestHandler(t, Config{Pool: pool, Upstream: up, Passthrough: passthrough, RestrictionHold: time.Hour})
			w := riskChatRequest(h, stream)
			if calls != 1 || strings.Contains(w.Body.String(), "after-denial") || !strings.Contains(w.Body.String(), "request illegal") {
				t.Fatalf("stream=%t raw=%t denial was lost/retried: %d %s", stream, passthrough, calls, w.Body)
			}
			if stream && w.Code != 200 || !stream && w.Code != 403 {
				t.Fatalf("stream=%t raw=%t code=%d", stream, passthrough, w.Code)
			}
			disabled := 0
			for _, st := range pool.List() {
				if st.Disabled {
					disabled++
				}
				if st.InFlight != 0 {
					t.Fatal("late denial leaked a lease")
				}
			}
			if disabled != 1 || len(h.responseHistory) != 0 {
				t.Fatalf("disabled=%d history=%d", disabled, len(h.responseHistory))
			}
		}
	}
}

func TestWAFStopsAfterTwoUIDsAndNeverDisablesAccounts(t *testing.T) {
	calls, waits := 0, 0
	up := newFakeUpstream(t, func(string) (int, string, bool) { calls++; return 403, "<html>Forbidden</html>", false })
	pool := testPoolWith(riskTestAccounts()...)
	h := newTestHandler(t, Config{Pool: pool, Upstream: up, MaxRotate: 5})
	h.wafRetryWait = func(ctx context.Context) error { waits++; return ctx.Err() }
	for i := 0; i < 2; i++ {
		w := riskChatRequest(h, true)
		if w.Code != 503 || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "upstream_waf_hold") {
			t.Fatalf("WAF hold response: %d %s", w.Code, w.Body)
		}
	}
	if calls != 2 || waits != 1 {
		t.Fatalf("WAF amplified upstream retries: calls=%d waits=%d", calls, waits)
	}
	for _, st := range pool.List() {
		if st.Disabled || st.Cooling || st.ErrTotal != 0 || st.RiskStrikes != 0 || st.InFlight != 0 {
			t.Fatalf("WAF penalized account: %+v", st)
		}
	}
}

func TestStructuredForbiddenAndProviderLimitsDoNotActivateRiskGates(t *testing.T) {
	for _, response := range []string{`{"error":{"code":"forbidden","message":"Forbidden"}}`, `{"code":11128,"msg":"request illegal"}`} {
		calls := 0
		up := newFakeUpstream(t, func(string) (int, string, bool) { calls++; return 403, response, false })
		pool := testPoolWith(riskTestAccounts()...)
		h := newTestHandler(t, Config{Pool: pool, Upstream: up, MaxRotate: 5, RestrictionHold: time.Hour})
		for i := 0; i < 2; i++ {
			w := riskChatRequest(h, false)
			if w.Code != 403 || w.Header().Get("Retry-After") != "" {
				t.Fatalf("business 403 became shared hold: %d %s", w.Code, w.Body)
			}
		}
		if calls != 2 || h.waf.remaining() != 0 || h.restrictions.remaining("cn") != 0 {
			t.Fatalf("business error was retried or counted: calls=%d", calls)
		}
		for _, st := range pool.List() {
			if st.Disabled || st.Cooling || st.RiskStrikes != 0 || st.ErrTotal != 0 {
				t.Fatalf("business error penalized account: %+v", st)
			}
		}
	}
	calls := 0
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		calls++
		if calls == 1 {
			return 403, `{"code":11140,"msg":"request illegal","displayMsg":{"en":"The model provider is rate-limiting requests."}}`, false
		}
		return 200, sseOK, true
	})
	pool := testPoolWith(riskTestAccounts()...)
	h := newTestHandler(t, Config{Pool: pool, Upstream: up, RestrictionHold: time.Hour})
	if w := riskChatRequest(h, false); w.Code != 200 || calls != 2 {
		t.Fatalf("provider rate limit did not retain retry semantics: %d %s", w.Code, w.Body)
	}
	if h.restrictions.remaining("cn") != 0 || h.waf.remaining() != 0 {
		t.Fatal("provider rate limit activated account/egress protection")
	}
}

func TestRestrictionReaderIgnoresDenialsAfterTerminalFrame(t *testing.T) {
	for _, terminal := range []string{"data: [DONE]\n", "data: {\"code\":11128,\"msg\":\"request illegal\"}\n"} {
		calls := 0
		wire := terminal + "data: {\"code\":11140,\"msg\":\"request illegal\"}\n"
		r := &chatRestrictionReader{ReadCloser: io.NopCloser(strings.NewReader(wire)), denied: func(string) { calls++ }}
		if _, err := io.ReadAll(r); err != nil || calls != 0 {
			t.Fatalf("post-terminal bytes affected account: calls=%d err=%v", calls, err)
		}
	}
}

func TestFirstRestrictionInspectionReplaysReadErrorAndWAFWaitCancellation(t *testing.T) {
	want := errors.New("fixture read failure")
	body := &statsDataErrorReader{data: []byte("data: {\"choices\":[]}\n"), err: want}
	r, denial := inspectFirstChatRestriction(io.NopCloser(body), "")
	raw, err := io.ReadAll(r)
	if denial != nil || !errors.Is(err, want) || string(raw) != "data: {\"choices\":[]}\n" {
		t.Fatalf("preflight changed bytes/error: denial=%s raw=%q err=%v", denial, raw, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := (&Handler{}).waitWAFRetry(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("WAF wait ignored cancellation: %v", err)
	}
	reader := &chatRestrictionReader{ReadCloser: io.NopCloser(strings.NewReader("data: {\"code\":11140,\"msg\":\"request illegal\"}"))}
	_, err = io.ReadAll(reader)
	var classified *upstream.Error
	if !errors.As(err, &classified) || classified.Kind != upstream.ErrAccountDisabled {
		t.Fatalf("unterminated denial was lost: %v", err)
	}
}

type firstRiskLineBody struct {
	line  []byte
	reads int
}

func (r *firstRiskLineBody) Read(p []byte) (int, error) {
	r.reads++
	if len(r.line) == 0 {
		return 0, errors.New("preflight read beyond first complete line")
	}
	n := copy(p, r.line)
	r.line = r.line[n:]
	return n, nil
}

func (r *firstRiskLineBody) Close() error { return nil }

func TestRestrictionPreflightReplaysHeartbeatBlankAndEventImmediately(t *testing.T) {
	for _, first := range []string{": heartbeat\n", "\n", "\r\n", "event: ping\n"} {
		source := &firstRiskLineBody{line: []byte(first)}
		body, denial := inspectFirstChatRestriction(source, "")
		if denial != nil || source.reads != 1 {
			t.Fatalf("first=%q preflight waited beyond one line: reads=%d denial=%s", first, source.reads, denial)
		}
		replayed := make([]byte, len(first))
		if _, err := io.ReadFull(body, replayed); err != nil || string(replayed) != first || source.reads != 1 {
			t.Fatalf("first line not immediately replayable: got=%q reads=%d err=%v", replayed, source.reads, err)
		}
	}
}

func TestRestrictionPreflightJSONDenialWithNewlineAndLaterDenialAfterBlank(t *testing.T) {
	denial := `{"code":11140,"msg":"request illegal"}`
	source := &firstRiskLineBody{line: []byte(denial + "\n")}
	_, denied := inspectFirstChatRestriction(source, "")
	if string(denied) != denial || source.reads != 1 {
		t.Fatalf("JSON denial line was not recognized immediately: reads=%d denial=%s", source.reads, denied)
	}
	for _, first := range []string{"\n", ": heartbeat\n", "event: message\n"} {
		wire := first + "data: " + denial + "\n\ndata: [DONE]\n\n"
		body, denied := inspectFirstChatRestriction(io.NopCloser(strings.NewReader(wire)), "")
		if denied != nil {
			t.Fatal("preflight consumed a subsequent data line")
		}
		calls := 0
		r := &chatRestrictionReader{ReadCloser: body, denied: func(string) { calls++ }}
		raw, err := io.ReadAll(r)
		var classified *upstream.Error
		if !errors.As(err, &classified) || calls != 1 || !strings.HasPrefix(string(raw), first) || strings.Contains(string(raw), "[DONE]") {
			t.Fatalf("later denial after %q was lost: calls=%d raw=%q err=%v", first, calls, raw, err)
		}
	}
}
