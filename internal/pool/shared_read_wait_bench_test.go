package pool

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

// The original twelve baseline workloads stay unchanged. This independent
// comparison measures the three old display calls versus one coherent view.
func BenchmarkSharedPostgresDisplay(b *testing.B) {
	if os.Getenv("WB2API_TEST_POSTGRES_DSN") == "" {
		b.Skip("WB2API_TEST_POSTGRES_DSN is required")
	}
	for _, size := range []int{50, 200, 1000} {
		for _, kind := range []string{"authority-three-reads", "display-snapshot"} {
			b.Run(fmt.Sprintf("accounts=%d/%s", size, kind), func(b *testing.B) {
				f := newSharedBaselineFixture(b, size)
				before := f.snapshot(b)
				p := f.pools[0]
				var phases sharedBaselinePhases
				var latency sharedBaselineHistogram
				p.shared.Load().observe = phases.observe
				wal := f.walPosition(b)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					start := time.Now()
					if kind == "display-snapshot" {
						out, err := p.ReadDisplay(b.Context(), "m")
						if err != nil || out.Total != size || len(out.Accounts) != size || out.Capacity.HealthyAccounts != size || out.Revision != before.revision || out.SampledAt.IsZero() {
							b.Fatal("display snapshot benchmark lost consistency", err)
						}
					} else {
						total, healthy, _, _, _ := p.CountsDetailed()
						accounts := p.List()
						capacity := p.CapacityForModel("m")
						if total != size || healthy != size || len(accounts) != size || capacity.HealthyAccounts != size || p.SharedError() != nil {
							b.Fatal("authority display benchmark lost accounts")
						}
					}
					latency.observe(time.Since(start))
				}
				b.StopTimer()
				p.shared.Load().observe = nil
				f.reportWAL(b, wal)
				after := f.snapshot(b)
				if before.revision != after.revision {
					b.Fatal("display workload unexpectedly wrote runtime")
				}
				f.verify(b)
				latency.report(b, "display")
				phases.report(b)
				b.ReportMetric(0, "runtime-writes/op")
			})
		}
	}
}

// Every operation reserves a slot, enqueues one request on the other member,
// observes its persisted ticket with independent read-only SQL, waits 25ms,
// releases and waits for admission, then releases the admitted lease. The
// inspection SQL and fixed hold are included equally in both ns/op values.
// release-to-admit excludes the fixed hold and includes the release commit.
func BenchmarkSharedPostgresQueue(b *testing.B) {
	if os.Getenv("WB2API_TEST_POSTGRES_DSN") == "" {
		b.Skip("WB2API_TEST_POSTGRES_DSN is required")
	}
	for _, size := range []int{50, 200, 1000} {
		for _, kind := range []string{"poll-100ms", "notify-fallback-1s"} {
			b.Run(fmt.Sprintf("accounts=%d/%s", size, kind), func(b *testing.B) {
				f := newSharedBaselineFixture(b, size)
				f.pools[0].SetMaxInFlight(1)
				strategy := sharedWaitStrategy{fallback: 100 * time.Millisecond}
				if kind == "notify-fallback-1s" {
					strategy = sharedWaitStrategy{notices: true, fallback: time.Second}
					if _, err := f.pools[1].shared.Load().store.Changes(b.Context()); err != nil {
						b.Fatal("queue benchmark could not establish notification listener")
					}
				}
				before := f.snapshot(b)
				var phases [2]sharedBaselinePhases
				for i, p := range f.pools {
					p.shared.Load().observe = phases[i].observe
				}
				var op, waiting, released sharedBaselineHistogram
				wal := f.walPosition(b)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					start := time.Now()
					ctx, cancel := context.WithTimeout(b.Context(), 10*time.Second)
					_, held, err := f.pools[0].AcquireShared("m", RouteRequest{}, nil, nil, "baseline-0000", false)
					if err != nil || held.ID == "" {
						cancel()
						b.Fatal("queue benchmark hold failed", err)
					}
					type result struct {
						lease   Lease
						at      time.Time
						elapsed time.Duration
						err     error
					}
					done := make(chan result, 1)
					go func() {
						waitStart := time.Now()
						_, lease, err := f.pools[1].waitAcquireShared(ctx, "baseline-0000", "m", 1, 1, RouteRequest{}, nil, nil, strategy)
						done <- result{lease, time.Now(), time.Since(waitStart), err}
					}()
					for {
						var count int
						err := f.db.QueryRowContext(ctx, `SELECT coalesce(jsonb_array_length(value->'Waiters'->'baseline-0000'),0) FROM wb2api_coordination_state WHERE domain=$1 AND key='pool/runtime'`, f.store.Domain()).Scan(&count)
						if err != nil {
							cancel()
							<-done
							b.Fatal("queue benchmark ticket inspection failed")
						}
						if count == 1 {
							break
						}
						timer := time.NewTimer(time.Millisecond)
						select {
						case <-timer.C:
						case <-ctx.Done():
							timer.Stop()
							cancel()
							<-done
							b.Fatal("queue benchmark ticket never persisted")
						}
					}
					controlDelay := time.NewTimer(25 * time.Millisecond)
					<-controlDelay.C
					releaseAt := time.Now()
					if err := f.pools[0].ReleaseLease(held); err != nil {
						cancel()
						<-done
						b.Fatal("queue benchmark hold release failed")
					}
					got := <-done
					if got.err != nil || got.lease.ID == "" {
						cancel()
						b.Fatal("queue benchmark admission failed", got.err)
					}
					if err := f.pools[1].ReleaseLease(got.lease); err != nil {
						cancel()
						b.Fatal("queue benchmark admitted release failed")
					}
					cancel()
					waiting.observe(got.elapsed)
					released.observe(got.at.Sub(releaseAt))
					op.observe(time.Since(start))
				}
				b.StopTimer()
				for _, p := range f.pools {
					p.shared.Load().observe = nil
				}
				f.reportWAL(b, wal)
				after := f.snapshot(b)
				f.verify(b)
				op.report(b, "queue-cycle")
				waiting.report(b, "queue-wait")
				released.report(b, "release-to-admit")
				phases[0].merge(&phases[1])
				phases[0].report(b)
				b.ReportMetric(float64(after.revision-before.revision)/float64(b.N), "runtime-writes/op")
			})
		}
	}
}
