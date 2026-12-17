package main

import (
	"sync"
	"time"
)

// readinessCheck preserves the caller's order and short-circuit semantics.
// Checks must read current state; observations never grant readiness.
type readinessCheck struct {
	name  string
	check func() bool
}

type readinessStepObservation struct {
	Name                 string  `json:"name"`
	Checked              bool    `json:"checked"`
	Ready                bool    `json:"ready"`
	DurationMilliseconds float64 `json:"duration_ms"`
}

type readinessObservation struct {
	Sequence             uint64                     `json:"sequence"`
	StartedAt            time.Time                  `json:"started_at"`
	DurationMilliseconds float64                    `json:"duration_ms"`
	Ready                bool                       `json:"ready"`
	Steps                []readinessStepObservation `json:"steps"`
}

// readinessObserver is zero-value usable and records the newest-started
// completed evaluation. Concurrent probes may finish out of order; an older
// slow evaluation must not replace the evidence of a newer completed one.
type readinessObserver struct {
	mu       sync.RWMutex
	sequence uint64
	last     readinessObservation
	now      func() time.Time
}

func (o *readinessObserver) check(checks ...readinessCheck) bool {
	now := o.now
	if now == nil {
		now = time.Now
	}
	o.mu.Lock()
	o.sequence++
	sequence := o.sequence
	o.mu.Unlock()
	started := now()
	observation := readinessObservation{Sequence: sequence, StartedAt: started, Ready: true,
		Steps: make([]readinessStepObservation, len(checks))}
	for i, check := range checks {
		step := readinessStepObservation{Name: check.name}
		if observation.Ready {
			stepStarted := now()
			step.Checked = true
			step.Ready = check.check != nil && check.check()
			step.DurationMilliseconds = float64(now().Sub(stepStarted)) / float64(time.Millisecond)
			observation.Ready = step.Ready
		}
		observation.Steps[i] = step
	}
	observation.DurationMilliseconds = float64(now().Sub(started)) / float64(time.Millisecond)
	o.mu.Lock()
	if observation.Sequence > o.last.Sequence {
		o.last = observation
	}
	o.mu.Unlock()
	return observation.Ready
}

// snapshot is diagnostic evidence of a completed check, not a cached answer.
// The timestamp/sequence let clients identify stale or concurrent observations.
func (o *readinessObserver) snapshot() readinessObservation {
	o.mu.RLock()
	defer o.mu.RUnlock()
	result := o.last
	result.Steps = append([]readinessStepObservation(nil), o.last.Steps...)
	return result
}
