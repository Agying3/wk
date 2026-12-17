package lifecycle

import (
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"
)

// Phase orders process-local shutdown. ReleaseMembership must remain last:
// another release may claim ownership as soon as those locks are released.
type Phase int

const (
	StopControl Phase = iota
	StopAdmission
	DrainRequests
	PauseBackground
	StopProducers
	WaitProducers
	WaitTasks
	StopWorkers
	FlushState
	CloseResources
	ReleaseMembership
)

func (p Phase) String() string {
	names := [...]string{"stop-control", "stop-admission", "drain-requests", "pause-background", "stop-producers", "wait-producers", "wait-tasks", "stop-workers", "flush", "close", "release-membership"}
	if p < StopControl || p > ReleaseMembership {
		return fmt.Sprintf("phase-%d", p)
	}
	return names[p]
}

type cleanupStep struct {
	phase  Phase
	name   string
	run    func() error
	active func() int
}

// Progress contains only process-local component labels and an in-flight count.
// Active is -1 when the component does not expose a count.
type Progress struct {
	Phase     Phase
	Component string
	Active    int
}

// Cleanup records only acquired resources and started components. Run is
// synchronous, idempotent, and shares its complete error with concurrent callers.
// Register before publishing a component to goroutines. Registration after Run
// begins is a programming error; a component must register one stable waiter
// before it can be activated.
type Cleanup struct {
	mu          sync.Mutex
	started     bool
	steps       []cleanupStep
	once        sync.Once
	err         error
	reportEvery time.Duration
	report      func(Progress)
}

func (c *Cleanup) Add(phase Phase, name string, run func() error) {
	c.AddWithActive(phase, name, run, nil)
}

func (c *Cleanup) AddWithActive(phase Phase, name string, run func() error, active func() int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.started {
		panic("lifecycle: registration during shutdown")
	}
	c.steps = append(c.steps, cleanupStep{phase: phase, name: name, run: run, active: active})
}

// Observe overrides low-frequency progress reporting. Configure before Run;
// reporters must return promptly and must not include business data.
func (c *Cleanup) Observe(every time.Duration, report func(Progress)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.started {
		panic("lifecycle: observer configured during shutdown")
	}
	c.reportEvery, c.report = every, report
}

// Run uses dependency order within each phase (last acquired, first released).
// All steps run even after an earlier error. Callbacks must not call Run again.
func (c *Cleanup) Run() error {
	c.once.Do(func() {
		c.mu.Lock()
		c.started = true
		steps := append([]cleanupStep(nil), c.steps...)
		every, report := c.reportEvery, c.report
		c.mu.Unlock()
		if every <= 0 {
			every = 30 * time.Second
		}
		if report == nil {
			report = func(p Progress) {
				log.Printf("shutdown waiting: phase=%s component=%s active=%d", p.Phase, p.Component, p.Active)
			}
		}
		for i, j := 0, len(steps)-1; i < j; i, j = i+1, j-1 {
			steps[i], steps[j] = steps[j], steps[i]
		}
		sort.SliceStable(steps, func(i, j int) bool { return steps[i].phase < steps[j].phase })
		var currentMu sync.Mutex
		var current *cleanupStep
		stop, stopped := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopped)
			ticker := time.NewTicker(every)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return
				case <-ticker.C:
					currentMu.Lock()
					step := current
					currentMu.Unlock()
					if step != nil {
						active := -1
						if step.active != nil {
							active = step.active()
						}
						report(Progress{Phase: step.phase, Component: step.name, Active: active})
					}
				}
			}
		}()
		defer func() { close(stop); <-stopped }()
		for _, step := range steps {
			currentMu.Lock()
			current = &step
			currentMu.Unlock()
			if err := step.run(); err != nil {
				c.err = errors.Join(c.err, fmt.Errorf("%s %s: %w", step.phase, step.name, err))
			}
		}
		currentMu.Lock()
		current = nil
		currentMu.Unlock()
	})
	return c.err
}
