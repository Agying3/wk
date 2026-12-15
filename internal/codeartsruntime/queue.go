package codeartsruntime

import (
	"context"
	"errors"
	"time"
)

// Tickets live in the same authority as inference leases, so replicas cannot
// independently overfill the queue. Expiry also reclaims crashed waiters.
type waiterRecord struct {
	Sequence uint64    `json:"sequence"`
	Deadline time.Time `json:"deadline"`
}

// AcquireLease admits queued requests in FIFO order. The scope callback is
// evaluated again before every acquisition, including after waiting.
func (r *Runtime) AcquireLease(ctx context.Context, model string, scope func() (map[string]bool, error), affinity string) (*Lease, error) {
	if err := r.start(); err != nil {
		return nil, err
	}
	defer r.end()
	id, err := randomID("wait_")
	if err != nil {
		return nil, err
	}
	wait, cancel := context.WithTimeout(ctx, r.opts.QueueWait)
	defer cancel()
	err = r.update(wait, func(s *runtimeState) error {
		if s.Waiters == nil {
			s.Waiters = map[string]waiterRecord{}
		}
		for key, item := range s.Waiters {
			if !r.now().Before(item.Deadline) {
				delete(s.Waiters, key)
			}
		}
		if len(s.Waiters) >= r.opts.QueueCapacity {
			return ErrBusy
		}
		s.QueueSequence++
		s.Waiters[id] = waiterRecord{Sequence: s.QueueSequence, Deadline: r.now().Add(r.opts.QueueWait + time.Second)}
		return nil
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = r.update(cleanup, func(s *runtimeState) error { delete(s.Waiters, id); return nil })
	}()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if wait.Err() != nil {
			return nil, ErrBusy
		}
		var allow map[string]bool
		if scope != nil {
			allow, err = scope()
			if err != nil {
				return nil, err
			}
		}
		lease, err := r.pickLease(wait, model, allow, affinity, id)
		if err == nil {
			return lease, nil
		}
		if !errors.Is(err, ErrBusy) {
			return nil, err
		}
		select {
		case <-wait.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, ErrBusy
		case <-ticker.C:
		}
	}
}

func (r *Runtime) queueTurn(s *runtimeState, id string) bool {
	item, ok := s.Waiters[id]
	if !ok || !r.now().Before(item.Deadline) {
		return false
	}
	for key, other := range s.Waiters {
		if !r.now().Before(other.Deadline) {
			delete(s.Waiters, key)
			continue
		}
		if other.Sequence < item.Sequence {
			return false
		}
	}
	return true
}
