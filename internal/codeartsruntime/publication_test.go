package codeartsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/providers/codearts"
)

type hookedSecrets struct {
	*fakeSecrets
	beforeLoad   func(context.Context, string) error
	beforeSave   func(context.Context, string, credentialstore.Record) error
	beforeDelete func(context.Context, string) error
}

func (s *hookedSecrets) Load(ctx context.Context, ref string) (credentialstore.Record, error) {
	if s.beforeLoad != nil {
		if err := s.beforeLoad(ctx, ref); err != nil {
			return credentialstore.Record{}, err
		}
	}
	return s.fakeSecrets.Load(ctx, ref)
}
func (s *hookedSecrets) Save(ctx context.Context, ref string, record credentialstore.Record) error {
	if s.beforeSave != nil {
		if err := s.beforeSave(ctx, ref, record); err != nil {
			return err
		}
	}
	return s.fakeSecrets.Save(ctx, ref, record)
}
func (s *hookedSecrets) Delete(ctx context.Context, ref string) error {
	if s.beforeDelete != nil {
		if err := s.beforeDelete(ctx, ref); err != nil {
			return err
		}
	}
	return s.fakeSecrets.Delete(ctx, ref)
}

func TestLateRefreshSaveCannotOverwriteNewOAuthAtSameGeneration(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		name := "successful-late-save"
		if ambiguous {
			name = "canceled-late-save"
		}
		t.Run(name, func(t *testing.T) {
			a, secrets, p := fixtures()
			r1 := testRuntime(t, a, secrets, p)
			r2 := testRuntime(t, a, secrets, p)
			id := "ca_late"
			seedAccount(t, r1, p, id, true)
			p.subject = codearts.VerifiedSubject{Subject: id, Tenant: "tenant", Scope: "authority"}
			started, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			r1.opts.Secrets = &hookedSecrets{fakeSecrets: secrets, beforeSave: func(ctx context.Context, ref string, record credentialstore.Record) error {
				if !strings.Contains(record.AttemptID, "refresh_") {
					return nil
				}
				close(started)
				<-release // Model a noncancelable OS publication after caller cancellation.
				if ambiguous {
					if err := secrets.Save(ctx, ref, record); err != nil {
						return err
					}
					return context.Canceled
				}
				return nil
			}}
			oldctx, cancelOld := context.WithCancel(context.Background())
			defer cancelOld()
			oldDone := make(chan error, 1)
			go func() { oldDone <- r1.refresh(oldctx, id) }()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("old save did not start")
			}
			cancelOld()
			// Simulate the durable intent deadline passing while the OS write is
			// still running. Explicit OAuth may now recover this uncertain result.
			var staleTarget string
			if err := r2.update(context.Background(), func(s *runtimeState) error {
				acc := s.Accounts[id]
				staleTarget = acc.Refresh.TargetRef
				acc.Refresh.Deadline = p.now.Add(-time.Second)
				acc.Refresh.Phase = "uncertain"
				acc.State = "refresh_uncertain"
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			login, err := r2.BeginLogin(context.Background(), "http://127.0.0.1/callback")
			if err != nil {
				t.Fatal(err)
			}
			result, err := r2.CompleteLogin(context.Background(), login.SessionID, "new-grant", "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if result.AccountID != id || result.Account.Generation != 2 || result.Account.CredentialRef == staleTarget {
				t.Fatal("new OAuth did not publish an independent same-generation target")
			}
			newRef := result.Account.CredentialRef
			unblock()
			select {
			case <-oldDone:
			case <-time.After(2 * time.Second):
				t.Fatal("late save did not finish")
			}
			current, err := r2.Get(context.Background(), id)
			if err != nil || current.CredentialRef != newRef || current.Generation != 2 || !current.Enabled {
				t.Fatal("late old writer changed current authorization metadata")
			}
			credential, err := r2.credentials(context.Background(), id)
			if err != nil || credential.AccessKey != p.credential.AccessKey || p.refreshes.Load() != 1 {
				t.Fatal("late save overwrote or replayed the new OAuth bundle")
			}
		})
	}
}

func installCrashFixture(t *testing.T, r *Runtime, p *fakeProtocol, id, attempt string, saved, expired bool) {
	t.Helper()
	seedAccount(t, r, p, id, false)
	p.subject = codearts.VerifiedSubject{Subject: id, Tenant: "tenant", Scope: "authority"}
	ref := credentialRef(id, attempt)
	if err := r.update(context.Background(), func(s *runtimeState) error {
		a := s.Accounts[id]
		rememberSecret(a, a.CredentialRef)
		a.Generation = 2
		a.CredentialRef = ref
		a.CommittedAttempt = ""
		a.Enabled = false
		a.State = "pending_credential"
		a.InstallAttempt = attempt
		a.InstallResume = true
		a.InstallDeadline = p.now.Add(time.Minute)
		if expired {
			a.InstallDeadline = p.now.Add(-time.Second)
		}
		rememberSecret(a, ref)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if saved {
		raw, _ := json.Marshal(p.credential)
		if err := r.opts.Secrets.Save(context.Background(), ref, credentialstore.Record{Version: 1, Generation: 2, AttemptID: attempt, Payload: raw}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestExpiredInstallWithoutSecretAllowsSameIdentityOAuthTakeover(t *testing.T) {
	a, secrets, p := fixtures()
	r := testRuntime(t, a, secrets, p)
	id := "ca_install_crash"
	installCrashFixture(t, r, p, id, "crashed-register", false, true)
	login, err := r.BeginLogin(context.Background(), "http://127.0.0.1/callback")
	if err != nil {
		t.Fatal(err)
	}
	result, err := r.CompleteLogin(context.Background(), login.SessionID, "new-grant", "", nil)
	if err != nil || result.AccountID != id || result.Account.Generation != 3 || !result.Account.Enabled {
		t.Fatalf("crashed install did not preserve and recover its identity: %v", err)
	}
	if result.Account.CredentialRef == credentialRef(id, "crashed-register") {
		t.Fatal("new authorization reused the crashed writer's target")
	}
}

func TestSavedInstallReconcilesBeforeDeadlineWithoutOAuthReplay(t *testing.T) {
	a, secrets, p := fixtures()
	r := testRuntime(t, a, secrets, p)
	id := "ca_install_saved"
	installCrashFixture(t, r, p, id, "saved-register", true, false)
	if err := r.SetEnabled(context.Background(), id, true); err != nil {
		t.Fatal(err)
	}
	s, err := r.view(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	acc := s.Accounts[id]
	if acc.InstallAttempt != "" || acc.CommittedAttempt != "saved-register" || acc.State != "ready" || !acc.Enabled || acc.Generation != 2 {
		t.Fatal("saved install was not reconciled atomically")
	}
	if _, err := r.credentials(context.Background(), id); err != nil {
		t.Fatal(err)
	}
}

func TestCommittedAttemptRejectsSameGenerationWrongBundle(t *testing.T) {
	a, secrets, p := fixtures()
	r := testRuntime(t, a, secrets, p)
	id := "ca_wrong_attempt"
	installCrashFixture(t, r, p, id, "committed-register", true, false)
	if err := r.SetEnabled(context.Background(), id, true); err != nil {
		t.Fatal(err)
	}
	secrets.mu.Lock()
	ref := credentialRef(id, "committed-register")
	record := secrets.values[ref]
	record.AttemptID = "other-attempt-same-generation"
	secrets.values[ref] = record
	secrets.mu.Unlock()
	if _, err := r.credentials(context.Background(), id); !errors.Is(err, ErrCredential) {
		t.Fatalf("same-generation uncommitted bundle was accepted: %v", err)
	}
}

func TestRefreshFactoryFailureIsKnownUnsentAndRetryable(t *testing.T) {
	a, secrets, p := fixtures()
	r := testRuntime(t, a, secrets, p)
	id := "ca_factory"
	seedAccount(t, r, p, id, true)
	var fail atomic.Bool
	fail.Store(true)
	r.opts.ProtocolFactory = func(ctx context.Context, id, purpose string) (Protocol, error) {
		if purpose == "refresh" && fail.Load() {
			return nil, errors.New("test exit unavailable")
		}
		return p, nil
	}
	if _, err := r.credentials(context.Background(), id); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected known-unsent factory error: %v", err)
	}
	s, _ := r.view(context.Background())
	if s.Accounts[id].Refresh != nil || s.Accounts[id].State != "ready" || p.refreshes.Load() != 0 {
		t.Fatal("factory failure froze or consumed the refresh token")
	}
	fail.Store(false)
	if _, err := r.credentials(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if p.refreshes.Load() != 1 {
		t.Fatal("known-unsent refresh was not safely retryable")
	}
}

func TestKnownDPoPRefreshRejectionRemainsClassifiedWithoutReplay(t *testing.T) {
	a, secrets, p := fixtures()
	r := testRuntime(t, a, secrets, p)
	id := "ca_dpop_rejected"
	seedAccount(t, r, p, id, true)
	p.refresh = func(context.Context, codearts.Credential) (codearts.Credential, error) {
		return codearts.Credential{}, &codearts.Error{Kind: codearts.KindDPoPBinding, HTTPStatus: 400, Code: "InvalidDPoPHeader", Action: codearts.ActionRecoverBinding, Scope: codearts.ScopeAccount}
	}
	for i := 0; i < 2; i++ {
		_, err := r.credentials(context.Background(), id)
		class := codearts.Classify(err)
		if class.Kind != codearts.KindDPoPBinding || class.Action != codearts.ActionRecoverBinding || class.UnknownResult {
			t.Fatalf("known DPoP rejection lost its recovery classification: %v", err)
		}
	}
	s, _ := r.view(context.Background())
	if p.refreshes.Load() != 1 || s.Accounts[id].State != "refresh_rejected" || s.Accounts[id].Refresh != nil {
		t.Fatal("known DPoP rejection was retried or marked unknown")
	}
}

func TestSlowSecretBackendDoesNotBlockOtherAccountLeaseRenewal(t *testing.T) {
	for _, operation := range []string{"load", "save", "delete", "install-reconcile-load"} {
		t.Run(operation, func(t *testing.T) {
			a, secrets, p := fixtures()
			r := testRuntime(t, a, secrets, p)
			seedAccount(t, r, p, "ca_streaming", false)
			seedAccount(t, r, p, "ca_slow", operation != "delete")
			if operation == "install-reconcile-load" {
				installCrashFixture(t, r, p, "ca_slow", "saved-install", true, false)
			}
			lease, err := r.PickLease(context.Background(), "shared-model", map[string]bool{"ca_streaming": true})
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Release(context.Background())
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			var blocked atomic.Bool
			gate := func(ref string) {
				if strings.Contains(ref, "ca_slow") && blocked.CompareAndSwap(false, true) {
					close(started)
					<-release
				}
			}
			hooks := &hookedSecrets{fakeSecrets: secrets}
			switch operation {
			case "load", "install-reconcile-load":
				hooks.beforeLoad = func(ctx context.Context, ref string) error { gate(ref); return nil }
			case "save":
				hooks.beforeSave = func(ctx context.Context, ref string, _ credentialstore.Record) error { gate(ref); return nil }
			case "delete":
				hooks.beforeDelete = func(ctx context.Context, ref string) error { gate(ref); return nil }
			}
			r.opts.Secrets = hooks
			done := make(chan error, 1)
			go func() {
				switch operation {
				case "delete":
					done <- r.Delete(context.Background(), "ca_slow")
				case "install-reconcile-load":
					done <- r.SetEnabled(context.Background(), "ca_slow", true)
				default:
					_, err := r.credentials(context.Background(), "ca_slow")
					done <- err
				}
			}()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("secret backend gate was not reached")
			}
			renewed := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				renewed <- lease.renew(ctx)
			}()
			select {
			case err := <-renewed:
				if err != nil {
					t.Fatalf("unrelated lease renewal failed: %v", err)
				}
			case <-time.After(500 * time.Millisecond):
				unblock()
				t.Fatal("slow secret backend held the global authority lock")
			}
			unblock()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("secret operation did not finish")
			}
		})
	}
}
