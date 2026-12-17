package pool

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/coordination"
)

// BenchmarkSharedPostgresBaseline requires a disposable, isolated PostgreSQL
// instance on the selected build host. Set WB2API_TEST_POSTGRES_DSN in-process;
// never put a real DSN in a command transcript or committed file. The DSN must
// name a test database and every host/fallback must be 127.0.0.1. These checks
// do not prove instance isolation; the caller must provision that isolation.
//
// Suggested invocation (after the project's host/storage preflight):
//
//	go test ./internal/pool -run '^$' -bench '^BenchmarkSharedPostgresBaseline$' -benchtime=200x -count=3 -benchmem -timeout=30m
//
// ns/op is elapsed wall time per top-level operation. A route cycle includes
// acquisition and release; mixed operations are 25% each List, RecommendRoute,
// route cycle, and SpendCredits (rounded for small N). Mixed runs exactly N
// operations split between two member goroutines, independent of GOMAXPROCS.
// Histogram p95 values are upper bucket boundaries (<=5% relative rounding,
// or <=100ns for the first bucket), include every successful call, and require
// constant memory. Acquire/release p95 are per call, not per cycle. The mixed
// op p95 merges all top-level operation kinds and is not a per-kind percentile.
//
// runtime-writes/op is the observed pool/runtime revision delta, NOT transaction
// count. Runtime JSON sizes are start/end payload snapshots, NOT cumulative
// serialization, network, WAL, or disk bytes. The optional per-pool observation
// hook counts successful runtime Begin calls and whole-row codecs. Begin time
// includes connection/SQL round trips and lock wait; codec time is elapsed time,
// not CPU time. Hook and histogram/check overhead remain in the timed workload.
// WB2API_BENCH_ISOLATED=1 asserts exclusive use of this disposable PostgreSQL
// instance and enables cluster-wide WAL insert-LSN differences per top-level op.
// These include row-lock WAL and any background WAL, not just runtime updates.
// WB2API_BENCH_LOCK_SAMPLE=1 additionally replays the same N operations after the
// timed run with 10ms pg_stat_activity sampling. Its lock backend-time is an
// estimate, can miss short waits, and must not be used as an unsampled latency.
// Setup, verification, SQL inspection, diagnostic replay and cleanup are outside
// the benchmark timer; the replay does not change the main workload's N.
func BenchmarkSharedPostgresBaseline(b *testing.B) {
	if os.Getenv("WB2API_TEST_POSTGRES_DSN") == "" {
		b.Skip("WB2API_TEST_POSTGRES_DSN is required; no memory/file fallback")
	}
	if os.Getenv("WB2API_BENCH_LOCK_SAMPLE") == "1" && os.Getenv("WB2API_BENCH_ISOLATED") != "1" {
		b.Fatal("lock diagnostics require WB2API_BENCH_ISOLATED=1")
	}
	for _, size := range []int{50, 200, 1000} {
		b.Run(fmt.Sprintf("accounts=%d", size), func(b *testing.B) {
			for _, workload := range []string{"state-read", "route-select", "route-cycle", "mixed-two-members"} {
				b.Run(workload, func(b *testing.B) {
					f := newSharedBaselineFixture(b, size)
					before := f.snapshot(b)
					var measurements [2]sharedBaselineMeasurements
					var failures [2]error
					var phases [2]sharedBaselinePhases
					walBefore := f.walPosition(b)
					for member, p := range f.pools {
						p.shared.Load().observe = phases[member].observe
					}
					b.ReportAllocs()
					b.ResetTimer()
					f.runWorkload(workload, b.N, &measurements, &failures)
					b.StopTimer()
					for _, p := range f.pools {
						p.shared.Load().observe = nil
					}
					f.reportWAL(b, walBefore)
					for _, err := range failures {
						if err != nil {
							b.Fatal(err)
						}
					}
					after := f.snapshot(b) // Capture timed writes before verification reads.
					f.verify(b)
					measurements[0].merge(&measurements[1])
					m := &measurements[0]
					if m.op.count != uint64(b.N) {
						b.Fatal("operation accounting mismatch")
					}
					if workload == "state-read" || workload == "route-select" {
						if after.revision != before.revision {
							b.Fatal("warmed read-only workload unexpectedly rewrote runtime")
						}
					} else if m.acquire.count+m.creditWrites > 0 && after.revision <= before.revision {
						b.Fatal("write workload did not reach PostgreSQL authority")
					}
					var spentBefore, spentAfter float64
					for uid, account := range before.state.Accounts {
						spentBefore += account.Spent
						spentAfter += after.state.Accounts[uid].Spent
					}
					if spentAfter-spentBefore != float64(m.creditWrites) {
						b.Fatal("shared credit writes were lost or duplicated")
					}
					m.op.report(b, "op")
					m.acquire.report(b, "acquire")
					m.release.report(b, "release")
					b.ReportMetric(float64(after.revision-before.revision)/float64(b.N), "runtime-writes/op")
					b.ReportMetric(float64(before.jsonBytes), "runtime-json-start-B")
					b.ReportMetric(float64(after.jsonBytes), "runtime-json-end-B")
					b.ReportMetric(float64(after.compactBytes), "runtime-compact-end-B")
					phases[0].merge(&phases[1])
					phases[0].report(b)
					if os.Getenv("WB2API_BENCH_LOCK_SAMPLE") == "1" {
						f.sampleLockReplay(b, workload)
					}
				})
			}
		})
	}
}

func (f *sharedBaselineFixture) runWorkload(workload string, n int, measurements *[2]sharedBaselineMeasurements, failures *[2]error) {
	if workload == "mixed-two-members" {
		var wg sync.WaitGroup
		start := make(chan struct{})
		for member := 0; member < 2; member++ {
			wg.Add(1)
			go func(member int) {
				defer wg.Done()
				<-start
				for i := member; i < n; i += 2 {
					kind := []string{"state-read", "route-select", "route-cycle", "credit-write"}[(i/2+member)%4]
					if err := f.operation(member, i, kind, &measurements[member]); err != nil {
						failures[member] = err
						return
					}
				}
			}(member)
		}
		close(start)
		wg.Wait()
	} else {
		for i := 0; i < n; i++ {
			if err := f.operation(0, i, workload, &measurements[0]); err != nil {
				failures[0] = err
				break
			}
		}
	}
}

type sharedBaselineFixture struct {
	pools            [2]*Pool
	store            *coordination.Store
	db               *sql.DB
	size             int
	route            [2]RouteRequest
	applicationNames [2]string
}

// sharedTestPools accepts *testing.T. This benchmark fixture deliberately uses
// the same OpenPostgres/EnableShared/AttachSharedAuths setup with *testing.B;
// seeding happens before bootstrap to avoid measuring N setup transactions.
func newSharedBaselineFixture(b *testing.B, size int) *sharedBaselineFixture {
	b.Helper()
	dsn := os.Getenv("WB2API_TEST_POSTGRES_DSN")
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		b.Fatal("invalid PostgreSQL test DSN (details omitted to protect credentials)")
	}
	if cfg.Host != "127.0.0.1" || !strings.Contains(strings.ToLower(cfg.Database), "test") {
		b.Fatal("baseline requires 127.0.0.1 and a database name containing test")
	}
	for _, fallback := range cfg.Fallbacks {
		if fallback.Host != "127.0.0.1" {
			b.Fatal("baseline DSN contains a non-loopback fallback")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	domain := fmt.Sprintf("pool-baseline/%d/%d", os.Getpid(), time.Now().UnixNano())
	f := &sharedBaselineFixture{size: size}
	var stores [2]*coordination.Store
	// Every domain is per invocation, including benchmark calibration runs.
	// Cleanup deletes only this domain; the disposable instance owns schema.
	b.Cleanup(func() {
		if f.db != nil {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, cleanupErr := f.db.ExecContext(cleanupCtx, `DELETE FROM wb2api_coordination_state WHERE domain=$1`, domain)
			cleanupCancel()
			if cleanupErr != nil {
				b.Error("failed to clean isolated benchmark coordination domain")
			}
			_ = f.db.Close()
		}
		for _, store := range stores {
			if store != nil {
				_ = store.Close()
			}
		}
	})
	f.db, err = sql.Open("pgx", dsn)
	if err != nil {
		b.Fatal("open baseline inspection connection failed")
	}
	f.db.SetMaxOpenConns(1)
	accounts := make([]*auth.Auth, size)
	f.pools[0] = New("")
	f.pools[0].SetMaxInFlight(2)
	f.pools[0].ConfigureAdmission(AdmissionConfig{Enabled: true, FairQueue: true, LeaseMin: time.Hour, LeaseMax: time.Hour})
	for i := range accounts {
		uid := fmt.Sprintf("baseline-%04d", i)
		accounts[i] = &auth.Auth{UID: uid, FilePath: "offline-baseline-" + uid + ".json"}
		f.pools[0].Add(accounts[i])
		f.pools[0].SetCredits(uid, 1_000_000_000_000)
	}
	alive := func(owner string) (bool, error) { return owner == "baseline-old" || owner == "baseline-new", nil }
	for i, owner := range []string{"baseline-old", "baseline-new"} {
		// Label only these two authority connections so diagnostic sampling never
		// attributes the inspection connection or unrelated domains to this run.
		f.applicationNames[i] = fmt.Sprintf("wb-bench-%d-%d-%d", os.Getpid(), time.Now().UnixNano(), i)
		memberConfig := cfg.Copy()
		if memberConfig.RuntimeParams == nil {
			memberConfig.RuntimeParams = map[string]string{}
		}
		memberConfig.RuntimeParams["application_name"] = f.applicationNames[i]
		// ConnString retains the original parsed DSN, so register the modified
		// in-memory config rather than silently discarding application_name.
		memberDSN := stdlib.RegisterConnConfig(memberConfig)
		b.Cleanup(func() { stdlib.UnregisterConnConfig(memberDSN) })
		stores[i], err = coordination.OpenPostgres(ctx, memberDSN, domain)
		if err != nil {
			b.Fatal("open isolated PostgreSQL authority failed")
		}
		if i == 1 {
			f.pools[i] = New("")
		}
		if err = f.pools[i].EnableShared(ctx, stores[i], owner, alive, i == 0); err != nil {
			b.Fatal("enable shared benchmark pool failed")
		}
		if err = f.pools[i].AttachSharedAuths(accounts); err != nil {
			b.Fatal("attach synthetic shared auths failed")
		}
		f.route[i] = RouteRequest{Tenant: fmt.Sprintf("%064x", i+1), Session: fmt.Sprintf("%064x", i+3), Prefix: fmt.Sprintf("%064x", i+5)}
	}
	f.store = stores[0]
	// Exercise real routed admission and independent-member observation before
	// timing. A mock/local pool cannot pass these persisted lease checks.
	a, lease, err := f.pools[0].AcquireShared("m", f.route[0], nil, nil, "", true)
	if err != nil || a == nil || lease.ID == "" {
		b.Fatal("shared routed fixture admission failed")
	}
	state := f.snapshot(b)
	held, ok := state.state.Leases[lease.ID]
	if !ok || !held.Routed || held.Route != f.route[0] || held.Owner != "baseline-old" {
		b.Fatal("routed lease did not reach the PostgreSQL authority")
	}
	if status, ok := f.pools[1].Status(a.UID); !ok || status.InFlight != 1 {
		b.Fatal("second member did not observe authoritative reservation")
	}
	if f.pools[1].ReleaseLease(lease) == nil {
		b.Fatal("second member released a foreign lease")
	}
	if f.pools[0].ReleaseLease(lease) != nil {
		b.Fatal("fixture lease release failed")
	}
	f.verify(b)
	return f
}

type sharedBaselineSnapshot struct {
	state        sharedState
	revision     int64
	jsonBytes    int
	compactBytes int
}

func (f *sharedBaselineFixture) snapshot(b *testing.B) sharedBaselineSnapshot {
	b.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var result sharedBaselineSnapshot
	var raw []byte
	if err := f.db.QueryRowContext(ctx, `SELECT value,revision FROM wb2api_coordination_state WHERE domain=$1 AND key='pool/runtime'`, f.store.Domain()).Scan(&raw, &result.revision); err != nil {
		b.Fatal("read benchmark authority snapshot failed")
	}
	if json.Unmarshal(raw, &result.state) != nil {
		b.Fatal("decode benchmark authority snapshot failed")
	}
	compact, err := json.Marshal(result.state)
	if err != nil {
		b.Fatal("encode benchmark compact snapshot failed")
	}
	result.jsonBytes, result.compactBytes = len(raw), len(compact)
	return result
}

func (f *sharedBaselineFixture) verify(b *testing.B) {
	b.Helper()
	for _, p := range f.pools {
		if !p.SharedEnabled() || p.SharedError() != nil || p.shared.Load().store == nil || p.persister != nil || p.store != nil || p.stateFp != "" {
			b.Fatal("benchmark lost shared PostgreSQL authority or enabled a local persistence path")
		}
		statuses := p.List() // Normal authoritative read also reaps expired idle routes.
		if p.SharedError() != nil || len(statuses) != f.size {
			b.Fatal("shared benchmark lost accounts or became fenced")
		}
		for _, status := range statuses {
			if status.InFlight != 0 {
				b.Fatal("shared benchmark leaked an in-flight reservation")
			}
		}
	}
	state := f.snapshot(b).state
	if len(state.Accounts) != f.size || len(state.Leases) != 0 || len(state.Waiters) != 0 || len(state.Turns) != 0 || len(state.Routes) != 0 {
		b.Fatal("shared benchmark leaked accounts, leases, routes or queue state")
	}
}

func (f *sharedBaselineFixture) operation(member, index int, kind string, m *sharedBaselineMeasurements) error {
	p := f.pools[member]
	start := time.Now()
	switch kind {
	case "state-read":
		if len(p.List()) != f.size {
			return fmt.Errorf("shared baseline state read lost accounts")
		}
	case "route-select":
		if p.RecommendRoute("m", f.route[member], nil, nil) == "" {
			return fmt.Errorf("shared baseline route selection returned no account")
		}
	case "route-cycle":
		a, lease, err := p.AcquireShared("m", f.route[member], nil, nil, "", true)
		acquired := time.Now()
		if err != nil || a == nil || lease.ID == "" || lease.Owner != p.shared.Load().owner {
			return fmt.Errorf("shared baseline routed acquisition failed")
		}
		m.acquire.observe(acquired.Sub(start))
		releaseStart := time.Now()
		if p.ReleaseLease(lease) != nil {
			return fmt.Errorf("shared baseline routed release failed")
		}
		m.release.observe(time.Since(releaseStart))
	case "credit-write":
		p.SpendCredits(fmt.Sprintf("baseline-%04d", index%f.size), 1)
		m.creditWrites++
	default:
		return fmt.Errorf("unknown shared baseline operation")
	}
	if p.SharedError() != nil {
		return fmt.Errorf("shared baseline authority became fenced")
	}
	m.op.observe(time.Since(start))
	return nil
}

var sharedBaselineLatencyBounds = func() [512]time.Duration {
	var bounds [512]time.Duration
	for i := 0; i < len(bounds)-1; i++ {
		bounds[i] = time.Duration(math.Ceil(100 * math.Pow(1.05, float64(i))))
	}
	bounds[len(bounds)-1] = time.Duration(1<<63 - 1)
	return bounds
}()

type sharedBaselineHistogram struct {
	buckets [512]uint64
	count   uint64
}

func (h *sharedBaselineHistogram) observe(elapsed time.Duration) {
	i := sort.Search(len(sharedBaselineLatencyBounds), func(i int) bool { return sharedBaselineLatencyBounds[i] >= elapsed })
	h.buckets[i]++
	h.count++
}

func (h *sharedBaselineHistogram) report(b *testing.B, name string) {
	if h.count == 0 {
		return
	}
	// ceil(count*0.95), without overflowing a uint64 multiplication.
	target := h.count - h.count/20
	var cumulative uint64
	for i, count := range h.buckets {
		cumulative += count
		if cumulative >= target {
			b.ReportMetric(float64(sharedBaselineLatencyBounds[i]), name+"-p95-upper-ns")
			break
		}
	}
	b.ReportMetric(float64(h.count), name+"-samples")
}

type sharedBaselineMeasurements struct {
	op, acquire, release sharedBaselineHistogram
	creditWrites         uint64
}

func (m *sharedBaselineMeasurements) merge(other *sharedBaselineMeasurements) {
	m.creditWrites += other.creditWrites
	for i, h := range []*sharedBaselineHistogram{&m.op, &m.acquire, &m.release} {
		source := []*sharedBaselineHistogram{&other.op, &other.acquire, &other.release}[i]
		h.count += source.count
		for bucket, count := range source.buckets {
			h.buckets[bucket] += count
		}
	}
}
