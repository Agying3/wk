package codeartsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/providers/codearts"
)

type discoveringProtocol struct {
	*fakeProtocol
	calls    atomic.Int32
	discover func(context.Context, codearts.Credential) (codearts.ModelCatalog, error)
}

func (p *discoveringProtocol) DiscoverModels(ctx context.Context, c codearts.Credential) (codearts.ModelCatalog, error) {
	p.calls.Add(1)
	if p.discover != nil {
		return p.discover(ctx, c)
	}
	return discoveryCatalog("agent-model", "builtin-model", "benefit-model"), nil
}
func discoveryCatalog(agent, builtin, benefit string) codearts.ModelCatalog {
	out := codearts.ModelCatalog{}
	for i, source := range modelSources {
		models := []codearts.ModelInfo{}
		id := []string{agent, builtin, benefit}[i]
		if id != "" {
			models = append(models, codearts.ModelInfo{ID: id, Name: id, ContextWindow: 32768, MaxTokens: 4096, Benefit: source == "benefit"})
		}
		out.Sources = append(out.Sources, codearts.ModelSourceResult{Source: source, Models: models, Success: true})
	}
	return out
}
func discoveryRuntime(t *testing.T, a *fakeAuthority, secrets *fakeSecrets, p *discoveringProtocol) *Runtime {
	r := testRuntime(t, a, secrets, p.fakeProtocol)
	r.opts.ProtocolFactory = func(context.Context, string, string) (Protocol, error) { return p, nil }
	return r
}
func sourceModels(a Account, source string) []codearts.ModelInfo {
	for _, s := range a.ModelDiscovery.Sources {
		if s.Source == source {
			return s.Models
		}
	}
	return nil
}

func TestModelDiscoveryMergesManualAndPreservesPartialSources(t *testing.T) {
	a, secrets, base := fixtures()
	p := &discoveringProtocol{fakeProtocol: base}
	r := discoveryRuntime(t, a, secrets, p)
	id := "ca_discovery"
	seedAccount(t, r, base, id, false)
	legacy, err := r.Get(context.Background(), id)
	if err != nil || len(legacy.ManualModels) != 2 {
		t.Fatal("legacy models were not migrated to manual models")
	}
	first, err := r.RefreshModels(context.Background(), id)
	if err != nil || first.ModelDiscovery.Status != "ready" || len(first.DiscoveredModels) != 3 || len(first.Models) != 5 {
		t.Fatalf("catalog union not published: %v", err)
	}
	manual := []string{"hand-entered"}
	if err := r.Update(context.Background(), id, Patch{Models: &manual}); err != nil {
		t.Fatal(err)
	}
	p.discover = func(context.Context, codearts.Credential) (codearts.ModelCatalog, error) {
		catalog := discoveryCatalog("", "", "new-benefit")
		catalog.Sources[1] = codearts.ModelSourceResult{Source: "builtin", ErrorCode: "forbidden"}
		return catalog, nil
	}
	partial, err := r.RefreshModels(context.Background(), id)
	if err != nil || partial.ModelDiscovery.Status != "partial" || len(sourceModels(partial, "agent-center")) != 0 || len(sourceModels(partial, "builtin")) != 1 || hasModel(partial, "agent-model") || hasModel(partial, "benefit-model") || !hasModel(partial, "new-benefit") || !hasModel(partial, "builtin-model") || !hasModel(partial, "hand-entered") || hasModel(partial, "shared-model") {
		t.Fatalf("partial/empty source handling lost manual or prior successful catalog: %v", err)
	}
	before := append([]string{}, partial.Models...)
	p.discover = func(context.Context, codearts.Credential) (codearts.ModelCatalog, error) {
		return codearts.ModelCatalog{}, errors.New("must not store raw secret diagnostic")
	}
	failed, err := r.RefreshModels(context.Background(), id)
	if !errors.Is(err, ErrModelDiscovery) || strings.Join(failed.Models, ",") != strings.Join(before, ",") || failed.ModelDiscovery.Status != "failed" {
		t.Fatal("all-source failure erased prior catalogs")
	}
	if delay := failed.ModelDiscovery.NextRefresh.Sub(base.now); delay < time.Minute || delay > 15*time.Minute {
		t.Fatal("discovery backoff is not bounded")
	}
	calls := p.calls.Load()
	_, _ = r.List(context.Background())
	_, _ = r.Models(context.Background(), nil)
	if p.calls.Load() != calls {
		t.Fatal("ordinary model/account read performed network discovery")
	}
	metadata, _ := a.View(context.Background(), stateKey)
	if strings.Contains(string(metadata), "raw secret diagnostic") {
		t.Fatal("raw discovery error persisted")
	}
}

func TestLoginAutomaticallyDiscoversDisabledWithoutRollingBackGrant(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "success"
		if fail {
			name = "failure-isolated"
		}
		t.Run(name, func(t *testing.T) {
			a, secrets, base := fixtures()
			p := &discoveringProtocol{fakeProtocol: base}
			if fail {
				p.discover = func(context.Context, codearts.Credential) (codearts.ModelCatalog, error) {
					return codearts.ModelCatalog{}, ErrModelDiscovery
				}
			}
			r := discoveryRuntime(t, a, secrets, p)
			login, err := r.BeginLogin(context.Background(), "http://127.0.0.1/callback")
			if err != nil {
				t.Fatal(err)
			}
			result, err := r.CompleteLogin(context.Background(), login.SessionID, "grant", "", nil)
			if err != nil || result.Status != "done" || result.Account == nil || result.Account.Enabled || p.calls.Load() != 1 {
				t.Fatalf("discovery affected completed authorization: %v", err)
			}
			if !fail && len(result.Account.DiscoveredModels) != 3 {
				t.Fatal("disabled new account was not discovered")
			}
			if fail && result.Account.ModelDiscovery.Status != "failed" {
				t.Fatal("login discovery failure was not exposed separately")
			}
			if _, err := r.CompleteLogin(context.Background(), login.SessionID, "grant", "", nil); !errors.Is(err, ErrLogin) {
				t.Fatal("discovery failure made the OAuth session reusable")
			}
		})
	}
}

func TestDisabledModelDiscoveryRefreshesCredentialWithoutEnabling(t *testing.T) {
	a, secrets, base := fixtures()
	p := &discoveringProtocol{fakeProtocol: base}
	r := discoveryRuntime(t, a, secrets, p)
	id := "ca_disabled_models"
	seedAccount(t, r, base, id, true)
	if err := r.SetEnabled(context.Background(), id, false); err != nil {
		t.Fatal(err)
	}
	account, err := r.RefreshModels(context.Background(), id)
	if err != nil || account.Enabled || account.Generation != 2 || base.refreshes.Load() != 1 || p.calls.Load() != 1 {
		t.Fatalf("disabled discovery did not safely refresh its credential: %v", err)
	}
	state, _ := r.view(context.Background())
	if len(state.Leases) != 0 {
		t.Fatal("model discovery consumed a chat admission slot")
	}
	if err := r.update(context.Background(), func(s *runtimeState) error {
		a := s.Accounts[id]
		a.State = "refresh_uncertain"
		a.Refresh = &refreshIntent{AttemptID: "unknown", TargetRef: credentialRef(id, "unknown"), From: a.Generation, To: a.Generation + 1, Phase: "uncertain"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RefreshModels(context.Background(), id); !errors.Is(err, ErrModelDiscovery) || p.calls.Load() != 1 || base.refreshes.Load() != 1 {
		t.Fatal("explicit discovery bypassed uncertain refresh protection")
	}
}

func TestModelDiscoveryCrossInstanceIntentAndCanceledWaiter(t *testing.T) {
	a, secrets, base := fixtures()
	p := &discoveringProtocol{fakeProtocol: base}
	r1, r2 := discoveryRuntime(t, a, secrets, p), discoveryRuntime(t, a, secrets, p)
	seedAccount(t, r1, base, "ca_shared_models", false)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	p.discover = func(ctx context.Context, c codearts.Credential) (codearts.ModelCatalog, error) {
		close(started)
		<-release
		return discoveryCatalog("a", "b", "c"), nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := r1.RefreshModels(ctx, "ca_shared_models"); first <- err }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("discovery did not start")
	}
	waited := make(chan struct{})
	var observe sync.Once
	a.mu.Lock()
	a.failCommit = func(json.RawMessage) bool { observe.Do(func() { close(waited) }); return false }
	a.mu.Unlock()
	second := make(chan error, 1)
	go func() { _, err := r2.RefreshModels(context.Background(), "ca_shared_models"); second <- err }()
	select {
	case <-waited:
	case <-time.After(2 * time.Second):
		t.Fatal("second instance did not observe shared intent")
	}
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatal("canceled waiter did not return")
	}
	unblock()
	select {
	case err := <-second:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shared discovery did not finish")
	}
	if p.calls.Load() != 1 {
		t.Fatal("shared discovery was duplicated")
	}
}

func TestSlowModelDiscoveryCannotPublishAfterOAuthOrDelete(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		name := "reauthorization"
		if deleted {
			name = "delete"
		}
		t.Run(name, func(t *testing.T) {
			a, secrets, base := fixtures()
			p := &discoveringProtocol{fakeProtocol: base}
			r1 := discoveryRuntime(t, a, secrets, p)
			id := "ca_slow_catalog"
			seedAccount(t, r1, base, id, false)
			_, _, newBase := fixtures()
			newBase.subject = codearts.VerifiedSubject{Subject: id, Tenant: "tenant", Scope: "authority"}
			newp := &discoveringProtocol{fakeProtocol: newBase, discover: func(context.Context, codearts.Credential) (codearts.ModelCatalog, error) {
				return discoveryCatalog("new-model", "", ""), nil
			}}
			r2 := discoveryRuntime(t, a, secrets, newp)
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			p.discover = func(context.Context, codearts.Credential) (codearts.ModelCatalog, error) {
				close(started)
				<-release
				return discoveryCatalog("stale-model", "", ""), nil
			}
			done := make(chan error, 1)
			go func() { _, err := r1.RefreshModels(context.Background(), id); done <- err }()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("slow discovery did not start")
			}
			if deleted {
				if err := r2.Delete(context.Background(), id); err != nil {
					t.Fatal(err)
				}
			} else {
				login, err := r2.BeginLogin(context.Background(), "http://127.0.0.1/callback")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r2.CompleteLogin(context.Background(), login.SessionID, "new-grant", "", nil); err != nil {
					t.Fatal(err)
				}
			}
			unblock()
			select {
			case err := <-done:
				if !errors.Is(err, ErrUnavailable) {
					t.Fatalf("stale discovery was not fenced: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("stale discovery did not finish")
			}
			if deleted {
				if _, err := r2.Get(context.Background(), id); !errors.Is(err, ErrNotFound) {
					t.Fatal("deleted account resurrected")
				}
			} else {
				a, err := r2.Get(context.Background(), id)
				if err != nil || !hasModel(a, "new-model") || hasModel(a, "stale-model") {
					t.Fatal("stale catalog replaced new OAuth catalog")
				}
			}
		})
	}
}

func TestModelDiscoverySchedulingAndAdmission(t *testing.T) {
	a, secrets, base := fixtures()
	p := &discoveringProtocol{fakeProtocol: base}
	r := discoveryRuntime(t, a, secrets, p)
	for _, id := range []string{"ca_a_due", "ca_b_due", "ca_disabled", "ca_future"} {
		seedAccount(t, r, base, id, false)
	}
	if err := r.SetEnabled(context.Background(), "ca_disabled", false); err != nil {
		t.Fatal(err)
	}
	if err := r.update(context.Background(), func(s *runtimeState) error {
		s.Accounts["ca_future"].ModelDiscovery.NextRefresh = base.now.Add(time.Hour)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var entries, exits atomic.Int32
	r.opts.ModelRefreshAdmission = func() (func(), bool) {
		if entries.Add(1) > 1 {
			return nil, false
		}
		return func() { exits.Add(1) }, true
	}
	if err := r.RefreshDueModels(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.calls.Load() != 1 || entries.Load() != 2 || exits.Load() != 1 {
		t.Fatal("pause admission did not stop the batch before next account")
	}
	r.opts.ModelRefreshAdmission = nil
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.RefreshDueModels(ctx); !errors.Is(err, context.Canceled) || p.calls.Load() != 1 {
		t.Fatal("canceled scheduling pass started a worker")
	}
}

func TestCredentialRefreshFencesDiscoveryAndDoesNotLeaveBusyIntent(t *testing.T) {
	for _, replaceWhileRunning := range []bool{false, true} {
		name := "completed-old-task"
		if replaceWhileRunning {
			name = "replace-running-old-task"
		}
		t.Run(name, func(t *testing.T) {
			a, secrets, base := fixtures()
			p := &discoveringProtocol{fakeProtocol: base}
			r1 := discoveryRuntime(t, a, secrets, p)
			id := "ca_refresh_catalog"
			seedAccount(t, r1, base, id, false)
			fresh := &discoveringProtocol{fakeProtocol: base, discover: func(context.Context, codearts.Credential) (codearts.ModelCatalog, error) {
				return discoveryCatalog("fresh-model", "", ""), nil
			}}
			r2 := discoveryRuntime(t, a, secrets, fresh)
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			p.discover = func(context.Context, codearts.Credential) (codearts.ModelCatalog, error) {
				close(started)
				<-release
				return discoveryCatalog("stale-model", "", ""), nil
			}
			old := make(chan error, 1)
			go func() { _, err := r1.RefreshModels(context.Background(), id); old <- err }()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("old publication discovery did not start")
			}
			if err := r2.update(context.Background(), func(s *runtimeState) error {
				s.Accounts[id].RefreshRequired = s.Accounts[id].Generation
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := r2.credentials(context.Background(), id); err != nil || base.refreshes.Load() != 1 {
				t.Fatalf("normal credential refresh failed: %v", err)
			}
			waitOld := func() {
				t.Helper()
				unblock()
				select {
				case err := <-old:
					if !errors.Is(err, ErrUnavailable) {
						t.Fatalf("old result was not fenced: %v", err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("old model task did not finish")
				}
			}
			if !replaceWhileRunning {
				waitOld()
				state, err := r2.view(context.Background())
				if err != nil || state.Accounts[id].ModelTask != nil {
					t.Fatal("completed fenced task cleanup did not commit")
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			account, err := r2.RefreshModels(ctx, id)
			if err != nil || !hasModel(account, "fresh-model") || hasModel(account, "stale-model") || fresh.calls.Load() != 1 {
				t.Fatalf("fresh manual read was blocked by old publication intent: %v", err)
			}
			if replaceWhileRunning {
				waitOld()
			}
			current, err := r2.Get(context.Background(), id)
			if err != nil || !hasModel(current, "fresh-model") || hasModel(current, "stale-model") {
				t.Fatal("old completion replaced a newer publication catalog")
			}
		})
	}
}

func TestModelDiscoveryOverlappingSourcesMergeBenefitAndMetadata(t *testing.T) {
	a, secrets, base := fixtures()
	p := &discoveringProtocol{fakeProtocol: base}
	r := discoveryRuntime(t, a, secrets, p)
	id := "ca_overlap_catalog"
	seedAccount(t, r, base, id, false)
	p.discover = func(context.Context, codearts.Credential) (codearts.ModelCatalog, error) {
		catalog := discoveryCatalog("shared-model", "shared-model", "shared-model")
		catalog.Sources[0].Models[0].Name = ""
		catalog.Sources[0].Models[0].MaxTokens = 8192
		catalog.Sources[1].Models[0].Name = strings.Repeat("n", 512)
		catalog.Sources[1].Models[0].ContextWindow = 262144
		return catalog, nil
	}
	account, err := r.RefreshModels(context.Background(), id)
	if err != nil || len(account.DiscoveredModels) != 1 {
		t.Fatalf("overlapping catalog not merged: %v", err)
	}
	model := account.DiscoveredModels[0]
	// Conflicting output ceilings use the smaller known upper bound.
	if !model.Benefit || model.ContextWindow != 262144 || model.MaxTokens != 4096 || len(model.Name) != 512 {
		t.Fatal("overlapping sources lost benefit or richer model metadata")
	}
	base.chat = func(_ context.Context, _ codearts.Credential, req codearts.ChatRequest) (io.ReadCloser, error) {
		if !req.Benefit {
			t.Error("overlapping benefit model did not select account benefit route")
		}
		return io.NopCloser(strings.NewReader("data: [DONE]\n\n")), nil
	}
	lease, err := r.PickLease(context.Background(), "shared-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release(context.Background())
	stream, err := lease.ChatStream(context.Background(), map[string]any{"messages": []any{map[string]any{"role": "user", "content": "text"}}}, "benefit-overlap")
	if err != nil {
		t.Fatal(err)
	}
	_ = stream.Close()
	p.discover = func(context.Context, codearts.Credential) (codearts.ModelCatalog, error) {
		return discoveryCatalog("shared-model", "shared-model", ""), nil
	}
	account, err = r.RefreshModels(context.Background(), id)
	if err != nil || accountModelBenefit(account, "shared-model") {
		t.Fatal("successful empty benefit catalog did not remove the old benefit route")
	}
}

func TestExpiredDiscoveryIntentCanBeReplacedAndBenefitUsesAccountCatalog(t *testing.T) {
	a, secrets, base := fixtures()
	p := &discoveringProtocol{fakeProtocol: base}
	r := discoveryRuntime(t, a, secrets, p)
	id := "ca_expired_catalog"
	seedAccount(t, r, base, id, false)
	if err := r.update(context.Background(), func(s *runtimeState) error {
		s.Accounts[id].ModelTask = &modelDiscoveryIntent{AttemptID: "dead-owner", Deadline: base.now.Add(-time.Second)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RefreshModels(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		model string
		want  bool
	}{{"benefit-model", true}, {"builtin-model", false}, {"shared-model", false}} {
		base.chat = func(_ context.Context, _ codearts.Credential, request codearts.ChatRequest) (io.ReadCloser, error) {
			if request.Benefit != test.want {
				t.Error("chat benefit route was not based on this account's source catalog")
			}
			return io.NopCloser(strings.NewReader("data: [DONE]\n\n")), nil
		}
		lease, err := r.PickLease(context.Background(), test.model, nil)
		if err != nil {
			t.Fatal(err)
		}
		stream, err := lease.ChatStream(context.Background(), map[string]any{"messages": []any{map[string]any{"role": "user", "content": "text"}}}, "catalog-route")
		if err != nil {
			_ = lease.Release(context.Background())
			t.Fatal(err)
		}
		_ = stream.Close()
	}
}
