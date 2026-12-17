package inference

import (
	"context"
	"errors"
	"sync"

	"workbuddy2api/internal/accountpolicy"
)

type observationKey struct{}

// Observation is shared by all attempts and protocol converters of one request.
// It holds no account identifiers, prompt data or upstream error text.
type Observation struct {
	mu      sync.Mutex
	result  Completion
	started bool
}

func WithObservation(ctx context.Context, o *Observation) context.Context {
	return context.WithValue(ctx, observationKey{}, o)
}

func FromContext(ctx context.Context) *Observation {
	o, _ := ctx.Value(observationKey{}).(*Observation)
	return o
}

func (o *Observation) OutputStarted() bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.started
}

func (o *Observation) StartOutput() {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.started = true
	if o.result.Output == NotApplicable {
		o.result.Output = Pending
	}
}

func (o *Observation) RecordOutput(result Outcome) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.result.Output = combine(o.result.Output, result)
}

func (o *Observation) RecordHistory(result Outcome) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.result.History = combine(o.result.History, result)
}

// RecordAdmissionError accounts for capacity reserved before an attempt
// received a usable handle. A plain rejection has no release obligation.
func (o *Observation) RecordAdmissionError(err error) {
	var receipt *accountpolicy.LeaseAdmissionError
	if !errors.As(err, &receipt) {
		return
	}
	out := Unknown
	if receipt.ReleaseConfirmed {
		out = Confirmed
	}
	o.RecordAccounting(NotApplicable, out)
}

func (o *Observation) RecordAccounting(settlement, release Outcome) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.result.Settlement = combine(o.result.Settlement, settlement)
	o.result.Release = combine(o.result.Release, release)
}

// Retain the weakest evidence across all attempts. A later release does not
// acknowledge an earlier lease. Pending is used before a terminal report.
func combine(previous, next Outcome) Outcome {
	switch {
	case previous == Unknown || next == Unknown:
		return Unknown
	case previous == Failed || next == Failed:
		return Failed
	case next == NotApplicable:
		return previous
	default:
		return next
	}
}

func (o *Observation) Snapshot() Completion {
	if o == nil {
		return Completion{}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.result
}
