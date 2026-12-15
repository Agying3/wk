package codeartsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"workbuddy2api/internal/coordination"
	"workbuddy2api/internal/providers/codearts"
)

// This opt-in test requires a disposable PostgreSQL supplied explicitly by the
// test runner. It never reads the application's configuration or live DSN.
func TestPostgresSharedRefreshAndPoolAdmission(t *testing.T) {
	dsn := os.Getenv("WB2API_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("WB2API_TEST_POSTGRES_DSN is required")
	}
	domain, err := randomID("codearts-runtime-test/")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, err := coordination.OpenPostgres(ctx, dsn, domain)
	if err != nil {
		t.Fatal("open disposable PostgreSQL authority")
	}
	defer a.Close()
	b, err := coordination.OpenPostgres(ctx, dsn, domain)
	if err != nil {
		t.Fatal("open second disposable PostgreSQL authority")
	}
	defer b.Close()
	_, secrets, p := fixtures()
	newRuntime := func(authority Authority) *Runtime {
		r, err := New(Options{Authority: authority, Secrets: secrets, Shared: true, ProtocolFactory: func(context.Context, string, string) (Protocol, error) { return p, nil }, Now: func() time.Time { return p.now }, RefreshTimeout: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			stop, c := context.WithTimeout(context.Background(), time.Second)
			defer c()
			if err := r.Shutdown(stop); err != nil {
				t.Error(err)
			}
		})
		return r
	}
	r1, r2 := newRuntime(a), newRuntime(b)
	id := "ca_pg"
	seedAccount(t, r1, p, id, true)
	started := make(chan struct{})
	release := make(chan struct{})
	p.refresh = func(ctx context.Context, c codearts.Credential) (codearts.Credential, error) {
		state, err := r2.view(ctx)
		if err != nil || state.Accounts[id].Refresh == nil {
			t.Error("separate PostgreSQL connection cannot see pre-STS intent")
		}
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return codearts.Credential{}, ctx.Err()
		}
		c.ExpiresAt = p.now.Add(time.Hour)
		return c, nil
	}
	results := make(chan error, 2)
	go func() { _, err := r1.credentials(ctx, id); results <- err }()
	<-started
	go func() { _, err := r2.credentials(ctx, id); results <- err }()
	close(release)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if p.refreshes.Load() != 1 {
		t.Fatal("PostgreSQL allowed duplicate one-time refresh")
	}
	lease, err := r1.PickLeaseWithAffinity(ctx, "shared-model", nil, "pg-affinity")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r2.PickLeaseWithAffinity(ctx, "shared-model", nil, "pg-affinity"); !errors.Is(err, ErrBusy) {
		t.Fatal("shared PostgreSQL admission ignored active lease")
	}
	if err := lease.Release(ctx); err != nil {
		t.Fatal(err)
	}
	other, err := coordination.OpenPostgres(ctx, dsn, domain+"/other")
	if err != nil {
		t.Fatal("open isolated disposable authority")
	}
	defer other.Close()
	isolated := newRuntime(other)
	accounts, err := isolated.List(ctx)
	if err != nil || len(accounts) != 0 {
		t.Fatal("CodeArts registry crossed coordination domains")
	}
}

// This uses two independent PostgreSQL connections and a disposable namespace,
// proving model task admission shares the same authority as account state.
func TestPostgresSharedModelDiscoveryDeduplicatesAndPreservesSources(t *testing.T) {
	dsn := os.Getenv("WB2API_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("WB2API_TEST_POSTGRES_DSN is required")
	}
	domain, err := randomID("codearts-models-test/")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, err := coordination.OpenPostgres(ctx, dsn, domain)
	if err != nil {
		t.Fatal("open disposable model discovery authority")
	}
	defer a.Close()
	b, err := coordination.OpenPostgres(ctx, dsn, domain)
	if err != nil {
		t.Fatal("open second disposable model discovery authority")
	}
	defer b.Close()
	_, secrets, base := fixtures()
	p := &discoveringProtocol{fakeProtocol: base}
	newRuntime := func(authority Authority) *Runtime {
		r, err := New(Options{Authority: authority, Secrets: secrets, Shared: true, ProtocolFactory: func(context.Context, string, string) (Protocol, error) { return p, nil }, Now: func() time.Time { return base.now }})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			stop, c := context.WithTimeout(context.Background(), time.Second)
			defer c()
			if err := r.Shutdown(stop); err != nil {
				t.Error(err)
			}
		})
		return r
	}
	r1 := newRuntime(a)
	id := "ca_pg_models"
	seedAccount(t, r1, base, id, false)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	p.discover = func(ctx context.Context, c codearts.Credential) (codearts.ModelCatalog, error) {
		s, err := b.View(ctx, stateKey)
		var state runtimeState
		_ = json.Unmarshal(s, &state)
		if err != nil || state.Accounts[id] == nil || state.Accounts[id].ModelTask == nil {
			t.Error("second PostgreSQL connection did not see model intent before upstream reads")
		}
		close(started)
		<-release
		return discoveryCatalog("pg-agent", "pg-builtin", "pg-benefit"), nil
	}
	observed := make(chan struct{})
	watch := &observedModelAuthority{Authority: b, observed: observed}
	r2 := newRuntime(watch)
	results := make(chan error, 2)
	go func() { _, err := r1.RefreshModels(ctx, id); results <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("model discovery did not start")
	}
	go func() { _, err := r2.RefreshModels(ctx, id); results <- err }()
	select {
	case <-observed:
	case <-ctx.Done():
		t.Fatal("second PostgreSQL instance did not join model intent")
	}
	unblock()
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if p.calls.Load() != 1 {
		t.Fatal("PostgreSQL allowed duplicate model discovery")
	}
	p.discover = func(context.Context, codearts.Credential) (codearts.ModelCatalog, error) {
		catalog := discoveryCatalog("", "", "new-pg-benefit")
		catalog.Sources[1] = codearts.ModelSourceResult{Source: "builtin", ErrorCode: "forbidden"}
		return catalog, nil
	}
	partial, err := r2.RefreshModels(ctx, id)
	if err != nil || partial.ModelDiscovery.Status != "partial" || hasModel(partial, "pg-agent") || !hasModel(partial, "pg-builtin") || !hasModel(partial, "new-pg-benefit") {
		t.Fatal("PostgreSQL partial publication lost source ownership")
	}
}

type observedModelAuthority struct {
	Authority
	observed chan struct{}
	once     sync.Once
}

func (a *observedModelAuthority) Domain() string { return "test-wrapper" }
func (a *observedModelAuthority) Update(ctx context.Context, key string, fn func(json.RawMessage) (json.RawMessage, error)) error {
	return a.Authority.Update(ctx, key, func(raw json.RawMessage) (json.RawMessage, error) {
		var state runtimeState
		_ = json.Unmarshal(raw, &state)
		for _, account := range state.Accounts {
			if account.ModelTask != nil {
				a.once.Do(func() { close(a.observed) })
				break
			}
		}
		return fn(raw)
	})
}
