package codeartsruntime

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestModelTaskQueueRechecksPublicationAndDueState(t *testing.T) {
	for _, test := range []string{"replaced", "disabled", "rejected"} {
		t.Run(test, func(t *testing.T) {
			a, secrets, base := fixtures()
			p := &discoveringProtocol{fakeProtocol: base}
			r := discoveryRuntime(t, a, secrets, p)
			const id = "ca_model_queue"
			seedAccount(t, r, base, id, false)
			reject := errors.New("fixture queue full")
			r.opts.RunModelTask = func(ctx context.Context, key string, manual bool, run func(context.Context) error) error {
				if key != id || manual != (test != "disabled") {
					return errors.New("wrong task identity")
				}
				if test == "rejected" {
					return reject
				}
				if err := r.update(ctx, func(s *runtimeState) error {
					if test == "disabled" {
						s.Accounts[id].Enabled = false
					} else {
						s.Accounts[id].RefreshRequired = s.Accounts[id].Generation
					}
					return nil
				}); err != nil {
					return err
				}
				if test == "replaced" {
					if _, err := r.credentials(ctx, id); err != nil {
						return err
					}
					if base.refreshes.Load() != 1 {
						return errors.New("fixture did not rotate")
					}
				}
				return run(ctx)
			}
			if test == "disabled" {
				if err := r.RefreshDueModels(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else {
				_, err := r.RefreshModels(t.Context(), id)
				want := ErrUnavailable
				if test == "rejected" {
					want = reject
				}
				if !errors.Is(err, want) {
					t.Fatalf("wanted %v got %v", want, err)
				}
			}
			s, err := r.view(t.Context())
			if err != nil || s.Accounts[id].ModelTask != nil || p.calls.Load() != 0 || !s.Accounts[id].ModelDiscovery.LastAttempt.IsZero() {
				t.Fatal("inadmissible task consumed a discovery attempt")
			}
		})
	}
}

func TestModelTaskBoundedPeriodicSubmission(t *testing.T) {
	a, secrets, base := fixtures()
	p := &discoveringProtocol{fakeProtocol: base}
	r := discoveryRuntime(t, a, secrets, p)
	for _, id := range []string{"ca_due_first", "ca_due_second", "ca_due_third"} {
		seedAccount(t, r, base, id, false)
	}
	started := make(chan string, 3)
	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r.opts.ModelWorkers = func() int { return 2 }
	r.opts.RunModelTask = func(ctx context.Context, id string, manual bool, run func(context.Context) error) error {
		if manual {
			return errors.New("automatic submission marked manual")
		}
		started <- id
		select {
		case <-release:
			return run(ctx)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	done := make(chan error, 1)
	go func() { done <- r.RefreshDueModels(ctx) }()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("one slow account blocked the next")
		}
	}
	select {
	case <-started:
		t.Fatal("periodic submissions exceeded configured bound")
	default:
	}
	close(release)
	select {
	case err := <-done:
		if err != nil || p.calls.Load() != 3 {
			t.Fatalf("calls=%d err=%v", p.calls.Load(), err)
		}
	case <-ctx.Done():
		t.Fatal("periodic workers did not drain")
	}
}
