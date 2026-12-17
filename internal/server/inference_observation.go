package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync/atomic"

	"workbuddy2api/internal/inference"
	"workbuddy2api/internal/responsehistory"
)

// A protocol converter can still fail after the inner Chat call succeeds.
type convertedChatKey struct{}

func convertedChatRequest(r *http.Request) *http.Request {
	return r.Clone(context.WithValue(r.Context(), convertedChatKey{}, true))
}

func recordHistory(r *http.Request, err error) error {
	out := inference.Confirmed
	switch {
	case err == nil:
	case errors.Is(err, responsehistory.ErrCapacity), errors.Is(err, responsehistory.ErrNotFound), errors.Is(err, errResponseHistoryOwner):
		out = inference.Failed
	default:
		// A storage error alone does not prove rollback.
		out = inference.Unknown
	}
	inference.FromContext(r.Context()).RecordHistory(out)
	return err
}

func recordTerminal(r *http.Request, ok bool) {
	result := inference.Failed
	if ok {
		result = inference.Confirmed
	}
	inference.FromContext(r.Context()).RecordOutput(result)
}

func (s *chatStatsReader) rawOutcome() inference.Outcome {
	switch {
	case s.sawSentinel:
		return inference.Confirmed
	case s.finished:
		return inference.Failed
	default:
		return inference.Unknown // raw EOF, intentionally no synthesized terminator
	}
}

func (s *chatStat) finishAccounting(success bool) {
	if s.chargeChecked == nil && s.releaseChecked == nil && s.chargeHook == nil && s.spendHook == nil && s.releaseChargeLease == nil {
		return
	}
	settlement, release := s.accounting.Finish(func() (charge, slot inference.Outcome) {
		// A failed charge cannot be replayed. Always give the original lease its
		// cleanup opportunity, even if a legacy callback panics.
		defer func() {
			if s.releaseChecked != nil {
				slot = s.releaseChecked()
			} else if s.releaseChargeLease != nil {
				s.releaseChargeLease()
				s.releaseChargeLease = nil
				slot = inference.Unknown
			}
		}()
		if s.uid == "" || !(success || s.chargePossible) {
			return
		}
		known := s.creditSource == "upstream" || success && s.creditSource == "estimated"
		switch {
		case s.chargeChecked != nil:
			charge = inference.Confirmed
			if s.chargeChecked(s.uid, s.creditsConsumed, known) != nil {
				charge = inference.Unknown
			}
		case s.chargeHook != nil:
			s.chargeHook(s.uid, s.creditsConsumed, known)
			charge = inference.Unknown
		case s.spendHook != nil && success && s.creditSource != "unknown":
			s.spendHook(s.uid, s.creditsConsumed)
			charge = inference.Unknown
		}
		return
	})
	s.execution.RecordAccounting(settlement, release)
}

// These counters describe the responding process only. They do not change
// persisted metrics, billing, or the mixed-version database format.
type completionCounters struct {
	values [4][inference.Unknown + 1]atomic.Uint64
}

var resultNames = [...]string{"not_applicable", "pending", "confirmed", "failed", "unknown"}

func (c *completionCounters) snapshot() map[string]map[string]uint64 {
	out := make(map[string]map[string]uint64, 4)
	for i, name := range [...]string{"output", "history", "settlement", "release"} {
		fields := make(map[string]uint64, len(resultNames))
		for j, label := range resultNames {
			fields[label] = c.values[i][j].Load()
		}
		out[name] = fields
	}
	return out
}

func (h *Handler) finishObservation(w *trafficWriter, returned bool, canceled error) {
	o := w.observation
	state := o.Snapshot()
	switch {
	case !returned || w.writeErr != nil || w.status < 200 || w.status >= 300 || !w.wroteBody:
		o.RecordOutput(inference.Failed)
	case state.Output == inference.Confirmed || state.Output == inference.Failed || state.Output == inference.Unknown:
		// A cancellation after the last successful write does not revoke it.
	case canceled != nil:
		o.RecordOutput(inference.Unknown)
	case strings.HasPrefix(w.Header().Get("Content-Type"), "application/json"):
		o.RecordOutput(inference.Confirmed)
	default:
		o.RecordOutput(inference.Unknown)
	}
	state = o.Snapshot()
	for i, v := range [...]inference.Outcome{state.Output, state.History, state.Settlement, state.Release} {
		h.inferenceResults.values[i][v].Add(1)
	}
	if state.Settlement >= inference.Failed || state.Release >= inference.Failed {
		log.Printf("[inference] accounting requires verification output=%s history=%s settlement=%s release=%s",
			resultNames[state.Output], resultNames[state.History], resultNames[state.Settlement], resultNames[state.Release])
	}
}
