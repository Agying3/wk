// Package inference coordinates one request's delivery and settlement evidence.
// It owns no vendor credentials, HTTP encoders or durable storage.
package inference

import (
	"context"
	"sync"

	"workbuddy2api/internal/accountpolicy"
)

// Outcome separates the absence of a duty from an uncertain result.
// A completed stream says nothing about history, charges, or capacity.
type Outcome uint8

const (
	NotApplicable Outcome = iota
	Pending
	Confirmed
	Failed
	Unknown
)

type Completion struct {
	Output     Outcome
	History    Outcome
	Settlement Outcome
	Release    Outcome
}

// AttemptResult describes one attempt, including attempts which never sent.
// Delivery defaults to Uncertain. Permission to rotate is explicit.
type AttemptResult struct {
	Delivery            accountpolicy.Delivery
	ProviderAllowsRetry bool
	OutputStarted       bool
}

func (a AttemptResult) CanRetry(ctx context.Context, used, limit int) bool {
	return ctx.Err() == nil && !a.OutputStarted && a.ProviderAllowsRetry &&
		accountpolicy.CanRotate(a.Delivery, used, limit)
}

// Finalizer binds one lease to its original release/settlement operation.
// A provider which commits both atomically supplies a single closure.
// A missing acknowledgement never causes the closure to be repeated.
type Finalizer struct {
	once       sync.Once
	settlement Outcome
	release    Outcome
}

func (f *Finalizer) Finish(commit func() (Outcome, Outcome)) (Outcome, Outcome) {
	f.once.Do(func() {
		f.settlement, f.release = Unknown, Unknown
		f.settlement, f.release = commit()
	})
	return f.settlement, f.release
}
