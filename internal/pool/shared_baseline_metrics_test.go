package pool

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

// Each member has one callback accumulator, used while its local pool mutex is
// held. No metrics callback or observer SQL is installed on the production path
// unless this benchmark explicitly sets it. Counters are read after both member
// goroutines join and callbacks are removed, so no atomic traffic is required.
type sharedBaselinePhases struct {
	transactions, decodes, encodes uint64
	begin, decode, encode          time.Duration
	encodeBytes                    uint64
	snapshotReads                  uint64
	snapshotRead                   time.Duration
}

func (m *sharedBaselinePhases) observe(phase string, elapsed time.Duration, size int) {
	switch phase {
	case "begin":
		m.transactions++
		m.begin += elapsed
	case "decode":
		m.decodes++
		m.decode += elapsed
	case "encode":
		m.encodes++
		m.encode += elapsed
		m.encodeBytes += uint64(size)
	case "display-read":
		m.snapshotReads++
		m.snapshotRead += elapsed
	}
}

func (m *sharedBaselinePhases) merge(other *sharedBaselinePhases) {
	m.transactions += other.transactions
	m.decodes += other.decodes
	m.encodes += other.encodes
	m.begin += other.begin
	m.decode += other.decode
	m.encode += other.encode
	m.encodeBytes += other.encodeBytes
	m.snapshotReads += other.snapshotReads
	m.snapshotRead += other.snapshotRead
}

func (m *sharedBaselinePhases) report(b *testing.B) {
	b.Helper()
	// Zero is meaningful when a later implementation avoids transactions or
	// codecs on a read path; do not assert today's serialization call counts.
	n := float64(b.N)
	b.ReportMetric(float64(m.transactions)/n, "runtime-tx/op")
	b.ReportMetric(float64(m.decodes)/n, "decode-calls/op")
	b.ReportMetric(float64(m.encodes)/n, "encode-calls/op")
	b.ReportMetric(float64(m.begin)/float64(time.Millisecond)/n, "begin-ms/op")
	b.ReportMetric(float64(m.decode)/float64(time.Millisecond)/n, "decode-ms/op")
	b.ReportMetric(float64(m.encode)/float64(time.Millisecond)/n, "encode-ms/op")
	b.ReportMetric(float64(m.encodeBytes)/n, "encode-B/op")
	b.ReportMetric(float64(m.snapshotReads)/n, "snapshot-reads/op")
	b.ReportMetric(float64(m.snapshotRead)/float64(time.Millisecond)/n, "snapshot-read-ms/op")
}

func (f *sharedBaselineFixture) walPosition(b *testing.B) string {
	b.Helper()
	if os.Getenv("WB2API_BENCH_ISOLATED") != "1" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var lsn string
	if err := f.db.QueryRowContext(ctx, `SELECT pg_current_wal_insert_lsn()::text`).Scan(&lsn); err != nil {
		b.Fatal("read isolated PostgreSQL WAL insert position failed")
	}
	return lsn
}

func (f *sharedBaselineFixture) reportWAL(b *testing.B, before string) {
	b.Helper()
	if before == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var bytes float64
	if err := f.db.QueryRowContext(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_insert_lsn(), $1::pg_lsn)::double precision`, before).Scan(&bytes); err != nil {
		b.Fatal("read isolated PostgreSQL WAL position difference failed")
	}
	if bytes < 0 {
		b.Fatal("PostgreSQL WAL position moved backwards during benchmark")
	}
	b.ReportMetric(bytes/float64(b.N), "pg-cluster-wal-B/op")
}

type sharedBaselineLockSample struct {
	at     time.Time
	locked int
	query  time.Duration
}

func (f *sharedBaselineFixture) lockSample() (sharedBaselineLockSample, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	var connections, locked int
	// Every sample is a separate autocommit statement: PostgreSQL does not reuse
	// a transaction-scoped statistics snapshot across successive samples.
	err := f.db.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE state='active' AND wait_event_type='Lock')
		FROM pg_stat_activity WHERE datname=current_database() AND application_name IN ($1,$2)`,
		f.applicationNames[0], f.applicationNames[1]).Scan(&connections, &locked)
	end := time.Now()
	if err != nil {
		return sharedBaselineLockSample{}, fmt.Errorf("sample benchmark PostgreSQL lock waits failed")
	}
	if connections < 2 {
		return sharedBaselineLockSample{}, fmt.Errorf("benchmark member PostgreSQL connections are not visible to lock sampler")
	}
	return sharedBaselineLockSample{at: start.Add(end.Sub(start) / 2), locked: locked, query: end.Sub(start)}, nil
}

// This is a second run, never concurrent with the main measured workload. It
// deliberately trades precision for a test-only observer: pg_stat_activity sees
// lock waits only at the sample instant, and SQL latency makes that instant
// uncertain. Trapezoidal integration estimates SUM(backend lock-wait time), not
// operation wait latency; short waits may be missed and long gaps add bias.
// Fresh initial/final idle boundaries bracket only the diagnostic workload.
// The actual maximum gap/query duration is reported instead of claiming that
// ticker cadence equals sampling resolution. Zero observed waits is not proof
// that no waits occurred. Background activity may still affect this replay.
// It continues from the main run's warmed state, so its latency is diagnostic
// and is not a paired replacement for the unsampled main-run latency.
func (f *sharedBaselineFixture) sampleLockReplay(b *testing.B, workload string) {
	b.Helper()
	before := f.snapshot(b)
	initial, err := f.lockSample()
	if err != nil {
		b.Fatal(err)
	}
	if initial.locked != 0 {
		b.Fatal("diagnostic replay must start with idle authority connections")
	}
	var samples []sharedBaselineLockSample
	var sampleErr error
	done := make(chan struct{})
	joined := make(chan struct{})
	start := time.Now()
	initial.at = start
	samples = append(samples, initial)
	go func() {
		defer close(joined)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				sample, err := f.lockSample()
				if err != nil {
					sampleErr = err
					return
				}
				samples = append(samples, sample)
			}
		}
	}()
	var measurements [2]sharedBaselineMeasurements
	var failures [2]error
	f.runWorkload(workload, b.N, &measurements, &failures)
	end := time.Now()
	close(done)
	<-joined
	if sampleErr != nil {
		b.Fatal(sampleErr)
	}
	for _, err := range failures {
		if err != nil {
			b.Fatal(err)
		}
	}
	if measurements[0].op.count+measurements[1].op.count != uint64(b.N) {
		b.Fatal("diagnostic replay operation accounting mismatch")
	}
	after := f.snapshot(b)
	var spent float64
	for uid, account := range before.state.Accounts {
		spent += after.state.Accounts[uid].Spent - account.Spent
	}
	if spent != float64(measurements[0].creditWrites+measurements[1].creditWrites) {
		b.Fatal("diagnostic replay lost or duplicated shared credit writes")
	}
	var lockNanos float64
	var maxGap, maxQuery, queryTotal time.Duration
	previous := samples[0]
	var observed, lockHits int
	for _, current := range samples[1:] {
		if current.at.After(end) {
			continue
		}
		gap := current.at.Sub(previous.at)
		lockNanos += float64(gap) * float64(previous.locked+current.locked) / 2
		if gap > maxGap {
			maxGap = gap
		}
		if current.query > maxQuery {
			maxQuery = current.query
		}
		queryTotal += current.query
		observed++
		if current.locked > 0 {
			lockHits++
		}
		previous = current
	}
	finalGap := end.Sub(previous.at)
	lockNanos += float64(finalGap) * float64(previous.locked) / 2
	if finalGap > maxGap {
		maxGap = finalGap
	}
	n := float64(b.N)
	b.ReportMetric(lockNanos/n, "sampled-lock-backend-ns/op")
	b.ReportMetric(float64(end.Sub(start))/n, "sampled-replay-ns/op")
	b.ReportMetric(float64(observed), "lock-samples")
	b.ReportMetric(float64(lockHits), "lock-hit-samples")
	b.ReportMetric(float64(maxGap), "lock-sample-max-gap-ns")
	b.ReportMetric(float64(maxQuery), "lock-sample-max-query-ns")
	b.ReportMetric(float64(queryTotal), "lock-sample-query-total-ns")
	f.verify(b)
}
