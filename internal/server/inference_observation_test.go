package server

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/inference"
)

type observationFailureWriter struct {
	*httptest.ResponseRecorder
	match            string
	failFlush, short bool
	failures         int
	afterFailure     int
}

func (w *observationFailureWriter) Write(p []byte) (int, error) {
	if w.failures > 0 {
		w.afterFailure++
	}
	if !w.failFlush && strings.Contains(string(p), w.match) {
		w.failures++
		if w.short {
			return len(p) - 1, nil
		}
		return 0, errors.New("synthetic client disconnected")
	}
	return w.ResponseRecorder.Write(p)
}

func (w *observationFailureWriter) FlushError() error {
	if w.failFlush {
		w.failures++
		return errors.New("flush lost")
	}
	w.ResponseRecorder.Flush()
	return nil
}

func TestInferenceEvidenceSeparateTerminalFromHistoryAndSettlement(t *testing.T) {
	for _, protocol := range []string{"chat", "responses", "anthropic"} {
		for _, stream := range []bool{false, true} {
			for _, mode := range []string{"success", "terminal_lost", "short_write", "flush_lost", "history_lost", "eof", "business_failure"} {
				if mode == "flush_lost" && !stream || mode == "history_lost" && protocol != "responses" {
					continue
				}
				t.Run(fmt.Sprintf("%s/stream=%t/%s", protocol, stream, mode), func(t *testing.T) {
					wire := sseOK
					if mode == "eof" {
						wire = refactorProtocolTextEOF()
					}
					if mode == "business_failure" {
						wire = refactorProtocolTextEOF() + "data: {\"error\":{\"message\":\"synthetic failure\"}}\n\ndata: [DONE]\n\n"
					}
					h, store, sends := refactorProtocolFixture(t, wire, mode == "history_lost")
					o := new(inference.Observation)
					r := refactorProtocolRequest(protocol, stream)
					w := &observationFailureWriter{ResponseRecorder: httptest.NewRecorder(), match: "not-present-in-payload"}
					if mode == "terminal_lost" || mode == "short_write" {
						w.short = mode == "short_write"
						w.match = ""
						if stream {
							w.match = map[string]string{"chat": "data: [DONE]", "responses": "event: response.completed", "anthropic": "event: message_stop"}[protocol]
						}
					}
					w.failFlush = mode == "flush_lost"
					h.ServeHTTP(w, r.WithContext(inference.WithObservation(r.Context(), o)))
					refactorProtocolNoReplayOrLease(t, h, sends)
					got := o.Snapshot()
					want := inference.Completion{Output: inference.Confirmed, Settlement: inference.Confirmed, Release: inference.Confirmed}
					if mode == "terminal_lost" || mode == "short_write" || mode == "flush_lost" || mode == "business_failure" || mode == "eof" && (!stream || protocol == "anthropic") {
						want.Output = inference.Failed
					}
					if protocol == "responses" && mode != "business_failure" && !(mode == "eof" && !stream) && mode != "flush_lost" {
						want.History = inference.Confirmed
						if mode == "history_lost" {
							want.History = inference.Unknown
						}
						if store.writes != 1 {
							t.Fatalf("history writes=%d", store.writes)
						}
					} else if store.writes != 0 {
						t.Fatalf("unexpected history writes=%d", store.writes)
					}
					if got != want || !o.OutputStarted() {
						t.Fatalf("got=%+v want=%+v writes=%d", got, want, w.failures)
					}
					if (mode == "terminal_lost" || mode == "short_write" || mode == "flush_lost") && (w.failures != 1 || w.afterFailure != 0) {
						t.Fatalf("failures=%d later writes=%d", w.failures, w.afterFailure)
					}
					results := h.inferenceResults.snapshot()
					if results["output"][resultNames[want.Output]] != 1 || results["release"]["confirmed"] != 1 {
						t.Fatalf("process observation missing: %v", results)
					}
				})
			}
		}
	}
}

func TestInferenceChargeUncertainAndReleaseIndependent(t *testing.T) {
	for _, release := range []inference.Outcome{inference.Confirmed, inference.Unknown} {
		s := newChatStatWithOptions(time.Now(), nil, false, nil, nil, CreditPolicy{}, false, "/v1/chat/completions")
		s.uid = "synthetic"
		s.status = 200
		s.creditSource = "upstream"
		o := new(inference.Observation)
		s.execution = o
		var order []string
		s.chargeChecked = func(_ string, cost float64, known bool) error {
			if !known || cost != 0 {
				t.Error("known zero lost")
			}
			order = append(order, "charge")
			return errors.New("synthetic commit receipt lost")
		}
		s.releaseChecked = func() inference.Outcome {
			order = append(order, "release")
			return release
		}
		s.done()
		s.done()
		s.finishAccounting(true)
		if got := o.Snapshot(); got.Settlement != inference.Unknown || got.Release != release || strings.Join(order, ",") != "charge,release" {
			t.Fatalf("got=%+v order=%v", got, order)
		}
	}
}

func TestInferenceRawTerminalEvidence(t *testing.T) {
	for _, tc := range []struct {
		wire string
		want inference.Outcome
	}{
		{sseOK, inference.Confirmed},
		{refactorProtocolTextEOF(), inference.Unknown},
		{refactorProtocolTextEOF() + "data: {\"error\":{\"message\":\"synthetic\"}}\n\ndata: [DONE]\n\n", inference.Failed},
	} {
		h, _, sends := refactorProtocolFixture(t, tc.wire, false)
		h.passthrough = true
		r := refactorProtocolRequest("chat", true)
		r.Header.Set("X-WorkBuddy-Passthrough", "true")
		o := new(inference.Observation)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r.WithContext(inference.WithObservation(r.Context(), o)))
		refactorProtocolNoReplayOrLease(t, h, sends)
		if w.Body.String() != tc.wire || o.Snapshot().Output != tc.want {
			t.Errorf("raw bytes equal=%t output=%v want=%v", w.Body.String() == tc.wire, o.Snapshot(), tc.want)
		}
	}
}
