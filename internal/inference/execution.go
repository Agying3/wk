package inference

import (
	"context"
	"errors"
	"sync"
	"time"

	"workbuddy2api/internal/accountpolicy"
)

var ErrReplayStopped = errors.New("inference replay stopped")

// Request owns the cancellation scope and the complete outer attempt budget.
// A runtime with internal retries gets one outer attempt, never another budget.
type Request struct {
	ctx         context.Context
	cancel      context.CancelFunc
	observation *Observation
	limit       int
	attempts    []*Attempt
}

func NewRequest(ctx context.Context, limit int, observation *Observation, total time.Duration) *Request {
	var cancel context.CancelFunc
	if total > 0 {
		ctx, cancel = context.WithTimeout(ctx, total)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	return &Request{ctx: ctx, cancel: cancel, observation: observation, limit: limit}
}

func (r *Request) Context() context.Context { return r.ctx }
func (r *Request) Close()                   { r.cancel() }

// Begin is the only path to another acquired account. A previous attempt must
// have both replay evidence and an acknowledged finalization before admission.
func (r *Request) Begin() (*Attempt, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if len(r.attempts) >= r.limit {
		return nil, ErrReplayStopped
	}
	if n := len(r.attempts); n != 0 && !r.attempts[n-1].CanRetry() {
		return nil, ErrReplayStopped
	}
	a := &Attempt{request: r, used: len(r.attempts) + 1}
	r.attempts = append(r.attempts, a)
	return a, nil
}

type Attempt struct {
	request             *Request
	used                int
	mu                  sync.Mutex
	result              AttemptResult
	finished            bool
	settlement, release Outcome
	sends               int
	finalizer           Finalizer
}

// CheckAuthorization is also supplied to runtimes that own internal sends.
// Cancellation is checked on both sides of a potentially blocking scope read.
func (a *Attempt) CheckAuthorization(check func() error) error {
	if err := a.request.ctx.Err(); err != nil {
		return err
	}
	if a.request.observation.OutputStarted() {
		return ErrReplayStopped
	}
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	if a.request.observation.OutputStarted() {
		return ErrReplayStopped
	}
	return a.request.ctx.Err()
}

// Dispatch rechecks admission and marks delivery uncertain before control can
// enter a network client. A failed call must never default back to NotSent.
func (a *Attempt) Dispatch(check func() error, send func() error) error {
	if err := a.CheckAuthorization(check); err != nil {
		return err
	}
	a.mu.Lock()
	if a.finished || a.sends != 0 {
		a.mu.Unlock()
		return ErrReplayStopped
	}
	a.result = AttemptResult{Delivery: accountpolicy.Uncertain}
	a.sends++
	a.mu.Unlock()
	return send()
}

func (a *Attempt) Complete(delivery accountpolicy.Delivery, allowsRetry bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.result.Delivery == accountpolicy.Started {
		return
	}
	a.result = AttemptResult{Delivery: delivery, ProviderAllowsRetry: allowsRetry}
}

func (a *Attempt) CanRetry() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	r := a.result
	r.OutputStarted = a.request.observation.OutputStarted()
	return a.finished && a.release == Confirmed &&
		a.settlement != Unknown && a.settlement != Failed && a.settlement != Pending &&
		r.CanRetry(a.request.ctx, a.used, a.request.limit)
}

// Finish preserves the provider's original atomic operation. An unknown reply
// is recorded once and is never repaired by repeating a write here.
func (a *Attempt) Finish(commit func() (Outcome, Outcome)) (Outcome, Outcome) {
	s, r := a.finalizer.Finish(commit)
	a.mu.Lock()
	first := !a.finished
	a.finished, a.settlement, a.release = true, s, r
	a.mu.Unlock()
	if first {
		a.request.observation.RecordAccounting(s, r)
	}
	return s, r
}

func (a *Attempt) Sends() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sends
}
