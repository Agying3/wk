package server

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

func TestRestrictionRegressionRawPassthroughDispatchesDenial(t *testing.T) {
	const before = `{"choices":[{"delta":{"content":"before-denial"}}]}`
	const denial = `{"error":{"code":11140,"message":"request illegal"}}`
	const after = `{"choices":[{"delta":{"content":"after-denial"}}]}`
	for _, newline := range []string{"\n", "\r\n"} {
		t.Run(fmt.Sprintf("newline=%q", newline), func(t *testing.T) {
			calls := 0
			observedUID := ""
			accounts := riskTestAccounts()
			wire := "data: " + before + newline + newline +
				"data: " + denial + newline + newline +
				"data: " + after + newline + newline + "data: [DONE]" + newline + newline
			up := newFakeUpstream(t, func(authz string) (int, string, bool) {
				calls++
				for _, account := range accounts {
					if authz == "Bearer "+account.AccessToken {
						observedUID = account.UID
					}
				}
				return http.StatusOK, wire, true
			})
			p := testPoolWith(accounts...)
			h := newTestHandler(t, Config{
				Pool: p, Upstream: up, MaxRotate: 3,
				Passthrough: true, RestrictionHold: time.Hour,
			})
			w := riskChatRequest(h, true)
			if w.Code != http.StatusOK || calls != 1 || observedUID == "" {
				t.Fatalf("status=%d calls=%d observed=%q body=%q", w.Code, calls, observedUID, w.Body.String())
			}
			want := "data: " + before + newline + newline + "data: " + denial + newline + newline
			if w.Body.String() != want {
				t.Fatalf("raw event bytes changed: got=%q want=%q", w.Body.String(), want)
			}
			restrictionRegressionAssertEvents(t, w.Body.String(), before, denial)
			restrictionRegressionAssertPool(t, p.List(), observedUID)
		})
	}
}

func TestRestrictionRegressionFragmentedDenialKeepsEventBoundary(t *testing.T) {
	const before = `{"choices":[{"delta":{"content":"before-denial"}}]}`
	const denial = `{"error":{"code":11140,"message":"request illegal"}}`
	const after = `{"choices":[{"delta":{"content":"after-denial"}}]}`
	for _, newline := range []string{"\n", "\r\n"} {
		for _, sourceChunk := range []int{1, 2, 11, 4096} {
			for _, outputChunk := range []int{1, 3, 64} {
				t.Run(fmt.Sprintf("newline=%q/source=%d/output=%d", newline, sourceChunk, outputChunk), func(t *testing.T) {
					wire := "data: " + before + newline + newline +
						"data: " + denial + newline + newline +
						"data: " + after + newline + newline + "data: [DONE]" + newline + newline
					source := &restrictionRegressionBody{data: []byte(wire), chunk: sourceChunk}
					calls := 0
					readsAtDenial := 0
					r := &chatRestrictionReader{ReadCloser: source, denied: func(payload string) {
						calls++
						readsAtDenial = source.reads
						if payload != denial {
							t.Errorf("denial callback=%q want=%q", payload, denial)
						}
					}}
					raw, err := restrictionRegressionReadAll(t, r, outputChunk, len(wire)+100)
					var classified *upstream.Error
					if !errors.As(err, &classified) || classified.Kind != upstream.ErrAccountDisabled || calls != 1 {
						t.Fatalf("error=%v denial callbacks=%d", err, calls)
					}
					if source.reads != readsAtDenial {
						t.Fatalf("read upstream again after a restriction: reads=%d at_denial=%d", source.reads, readsAtDenial)
					}
					want := "data: " + before + newline + newline + "data: " + denial + newline + newline
					if string(raw) != want {
						t.Fatalf("fragmented event bytes changed: got=%q want=%q", raw, want)
					}
					restrictionRegressionAssertEvents(t, string(raw), before, denial)
					for i := 0; i < 2; i++ {
						buf := make([]byte, outputChunk)
						n, err := r.Read(buf)
						if n != 0 || !errors.As(err, &classified) || classified.Kind != upstream.ErrAccountDisabled || calls != 1 {
							t.Fatalf("terminal read leaked bytes or repeated callback: n=%d err=%v callbacks=%d", n, err, calls)
						}
					}
					if err := r.Close(); err != nil || source.closes < 1 {
						t.Fatalf("close=%v underlying closes=%d", err, source.closes)
					}
				})
			}
		}
	}
}

func TestRestrictionRegressionJSON200WhitespaceStopsBeforeHeaders(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"pretty_lf", "{\n  \"code\": 11140,\n  \"msg\": \"request illegal\"\n}\n"},
		{"pretty_crlf", "{\r\n  \"error\": {\r\n    \"code\": \"11140\",\r\n    \"message\": \"request illegal\"\r\n  }\r\n}\r\n"},
		{"leading_blank", "\n{\"code\":11140,\"msg\":\"request illegal\"}\n"},
		{"leading_whitespace", "\r\n \t\r\n {\r\n \"code\":11140,\r\n \"msg\":\"request illegal\"\r\n }\r\n"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				calls := 0
				observedUID := ""
				accounts := riskTestAccounts()
				up := newFakeUpstream(t, func(authz string) (int, string, bool) {
					calls++
					for _, account := range accounts {
						if authz == "Bearer "+account.AccessToken {
							observedUID = account.UID
						}
					}
					return http.StatusOK, tc.body, false
				})
				p := testPoolWith(accounts...)
				h := newTestHandler(t, Config{
					Pool: p, Upstream: up, MaxRotate: 3, RestrictionHold: time.Hour,
				})
				w := riskChatRequest(h, stream)
				if w.Code != http.StatusForbidden || calls != 1 || observedUID == "" ||
					!strings.Contains(w.Body.String(), "upstream_account_restricted") {
					t.Fatalf("status=%d calls=%d observed=%q body=%q", w.Code, calls, observedUID, w.Body.String())
				}
				if strings.Contains(w.Header().Get("Content-Type"), "text/event-stream") ||
					strings.Contains(w.Body.String(), "data:") {
					t.Fatalf("JSON restriction committed stream output: headers=%v body=%q", w.Header(), w.Body.String())
				}
				restrictionRegressionAssertPool(t, p.List(), observedUID)
				if h.restrictions.remaining("cn") != 0 || h.waf.remaining() != 0 {
					t.Fatal("one JSON restriction paused unrelated accounts")
				}
			})
		}
	}
}

func TestRestrictionRegressionPreflightReplaysJSONBytesAndErrors(t *testing.T) {
	readFailure := errors.New("restriction regression read failure")
	for _, tc := range []struct {
		name        string
		body        string
		contentType string
		chunk       int
		err         error
	}{
		{"non_restriction", "{\n \"code\":11128,\n \"msg\":\"request illegal\"\n}\n", "application/json", 1, nil},
		{"unknown_type_non_restriction", "{\n \"code\":11128,\n \"msg\":\"request illegal\"\n}\n", "", 3, nil},
		{"leading_whitespace", "\r\n \t\r\n{\n \"code\":11128,\n \"msg\":\"request illegal\"\n}\n", "application/json", 2, nil},
		{"assistant_text", "{\"choices\":[{\"message\":{\"content\":\"{\\\"code\\\":11140,\\\"msg\\\":\\\"request illegal\\\"}\"}}]}\n", "", 3, nil},
		{"malformed", "{\n \"code\":11140,\n \"msg\":\"request illegal\",\n", "application/json", 7, nil},
		{"oversized", `{"code":11140,"msg":"request illegal","padding":"` + strings.Repeat("x", maxRestrictionFrameBytes+1) + `"}`, "application/json", 4096, nil},
		{"error_without_bytes", "", "application/json", 1, readFailure},
		{"error_with_complete_json", "{\n \"code\":11128,\n \"msg\":\"request illegal\"\n}", "", 5, readFailure},
		{"error_with_partial_json", "{\n \"code\":11140,\n \"msg\":\"request illegal", "application/json", 2, readFailure},
		{"error_after_first_line", "{\n \"code\":0\n}\ntrailing", "", 3, readFailure},
		{"error_after_bound", "{" + strings.Repeat("x", maxRestrictionFrameBytes+31), "application/json", 4096, readFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &restrictionRegressionBody{data: []byte(tc.body), chunk: tc.chunk, terminal: tc.err}
			body, denial := inspectFirstChatRestriction(source, tc.contentType)
			if source.bytesRead > maxRestrictionFrameBytes+1 {
				t.Fatalf("JSON preflight exceeded its read budget: bytes=%d limit=%d", source.bytesRead, maxRestrictionFrameBytes+1)
			}
			got, err := io.ReadAll(body)
			if denial != nil || !bytes.Equal(got, []byte(tc.body)) || !errors.Is(err, tc.err) {
				t.Fatalf("changed replay: denial=%q got_bytes=%d want_bytes=%d error=%v want_error=%v",
					denial, len(got), len(tc.body), err, tc.err)
			}
			if err := body.Close(); err != nil || source.closes < 1 {
				t.Fatalf("close=%v underlying closes=%d", err, source.closes)
			}
		})
	}
}

func TestRestrictionRegressionPreflightReplaysOneShotErrorAtSizeBoundary(t *testing.T) {
	readFailure := errors.New("one-shot restriction boundary read failure")
	prefix := `{"code":11140,"msg":"request illegal","padding":"`
	suffix := `"}`
	oversized := prefix + strings.Repeat("x", maxRestrictionFrameBytes+1-len(prefix)-len(suffix)) + suffix
	if len(oversized) != maxRestrictionFrameBytes+1 || strings.Contains(oversized, "\n") {
		t.Fatal("boundary fixture must be exactly one byte over the limit without LF")
	}
	for _, tc := range []struct {
		name        string
		body        string
		contentType string
	}{
		{"oversized_first_line_unknown_type", oversized, ""},
		{"oversized_first_line_json", oversized, "application/json"},
		{"short_multiline_json", "{\n \"code\":11128,\n \"msg\":\"request illegal\"\n}", "application/json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &restrictionRegressionOneShotErrorBody{data: []byte(tc.body), err: readFailure}
			body, denial := inspectFirstChatRestriction(source, tc.contentType)
			defer body.Close()
			got, err := io.ReadAll(body)
			if denial != nil || !bytes.Equal(got, []byte(tc.body)) || !errors.Is(err, readFailure) {
				t.Fatalf("one-shot error or bytes lost at size boundary: denial=%q got_bytes=%d want_bytes=%d error=%v",
					denial, len(got), len(tc.body), err)
			}
			if !source.emitted || source.errorBytes != 1 {
				t.Fatalf("fixture did not return its one-shot error with only the final byte: emitted=%t bytes=%d",
					source.emitted, source.errorBytes)
			}
			// The error can only be recovered from the read that consumed the
			// final byte; rereading the source must not produce it again.
			buf := make([]byte, 1)
			if n, err := source.Read(buf); n != 0 || err != io.EOF {
				t.Fatalf("fixture retained its one-shot error: n=%d error=%v", n, err)
			}
		})
	}
}

func TestRestrictionRegressionUnknownTypeMultilineJSONRestriction(t *testing.T) {
	for _, chunk := range []int{1, 3, 4096} {
		t.Run(fmt.Sprintf("source=%d", chunk), func(t *testing.T) {
			wire := "{\n \"code\":11140,\n \"msg\":\"request illegal\"\n}\n"
			source := &restrictionRegressionBody{data: []byte(wire), chunk: chunk}
			body, denial := inspectFirstChatRestriction(source, "")
			if !upstream.IsAccountRestriction(string(denial)) {
				t.Fatalf("multiline object without a content type was not classified: denial=%q", denial)
			}
			if err := body.Close(); err != nil || source.closes < 1 {
				t.Fatalf("close=%v underlying closes=%d", err, source.closes)
			}
		})
	}
}

func TestRestrictionRegressionPreflightDoesNotWaitPastSSEPrefix(t *testing.T) {
	for _, first := range []string{
		": heartbeat\n", ": heartbeat\r\n", "\n", "\r\n", " \t\r\n",
		"event: message\n", "event: ping\r\n",
	} {
		t.Run(fmt.Sprintf("first=%q", first), func(t *testing.T) {
			source := &firstRiskLineBody{line: []byte(first)}
			body, denial := inspectFirstChatRestriction(source, "")
			if denial != nil || source.reads != 1 {
				t.Fatalf("preflight read beyond the immediate SSE prefix: reads=%d denial=%q", source.reads, denial)
			}
			got := make([]byte, len(first))
			if _, err := io.ReadFull(body, got); err != nil || string(got) != first || source.reads != 1 {
				t.Fatalf("SSE prefix replay was delayed or changed: got=%q reads=%d error=%v", got, source.reads, err)
			}
			body.Close()
		})
	}
}

func restrictionRegressionAssertPool(t *testing.T, states []pool.Status, restrictedUID string) {
	t.Helper()
	found := false
	for _, state := range states {
		observed := state.UID == restrictedUID
		found = found || observed
		if state.InFlight != 0 || state.Disabled != observed {
			t.Fatalf("wrong account disabled or leaked lease: observed=%q state=%+v", restrictedUID, state)
		}
		if !observed && (state.Cooling || state.ErrTotal != 0 || state.RiskStrikes != 0) {
			t.Fatalf("unrelated account was penalized: observed=%q state=%+v", restrictedUID, state)
		}
	}
	if !found {
		t.Fatalf("observed account %q is absent from the pool", restrictedUID)
	}
}

func restrictionRegressionAssertEvents(t *testing.T, wire, before, denial string) {
	t.Helper()
	if strings.Contains(wire, "after-denial") || strings.Contains(wire, "[DONE]") {
		t.Fatalf("post-restriction bytes leaked: %q", wire)
	}
	// SSE dispatch happens on an empty line. EOF discards pending event data.
	var events []string
	var data []string
	scanner := bufio.NewScanner(strings.NewReader(wire))
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if len(data) != 0 {
				events = append(events, strings.Join(data, "\n"))
				data = nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0] != before || events[1] != denial || len(data) != 0 {
		t.Fatalf("restriction is not one complete SSE event: events=%q pending=%q wire=%q", events, data, wire)
	}
}

func restrictionRegressionReadAll(t *testing.T, r io.Reader, bufferSize, maxReads int) ([]byte, error) {
	t.Helper()
	var out bytes.Buffer
	buf := make([]byte, bufferSize)
	for i := 0; i < maxReads; i++ {
		n, err := r.Read(buf)
		out.Write(buf[:n])
		if err != nil {
			return out.Bytes(), err
		}
	}
	t.Fatalf("reader did not terminate within %d reads; got %d bytes", maxReads, out.Len())
	return nil, nil
}

type restrictionRegressionBody struct {
	data      []byte
	chunk     int
	terminal  error
	reads     int
	bytesRead int
	closes    int
}

func (r *restrictionRegressionBody) Read(p []byte) (int, error) {
	r.reads++
	if len(r.data) == 0 {
		if r.terminal != nil {
			return 0, r.terminal
		}
		return 0, io.EOF
	}
	if len(p) > r.chunk {
		p = p[:r.chunk]
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	r.bytesRead += n
	if len(r.data) == 0 && r.terminal != nil {
		return n, r.terminal
	}
	return n, nil
}

func (r *restrictionRegressionBody) Close() error {
	r.closes++
	return nil
}

type restrictionRegressionOneShotErrorBody struct {
	data       []byte
	err        error
	emitted    bool
	errorBytes int
}

func (r *restrictionRegressionOneShotErrorBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	if len(r.data) > 1 && len(p) >= len(r.data) {
		p = p[:len(r.data)-1]
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		r.emitted = true
		r.errorBytes = n
		return n, r.err
	}
	return n, nil
}

func (r *restrictionRegressionOneShotErrorBody) Close() error { return nil }
