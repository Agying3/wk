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

	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/providers/codearts"
)

func TestCredentialsRecheckPublicationAfterSlowLoad(t *testing.T) {
	for _, loadFails := range []bool{false, true} {
		name := "old-record-returned"
		if loadFails {
			name = "old-record-load-error"
		}
		t.Run(name, func(t *testing.T) {
			a, secrets, p := fixtures()
			r1 := testRuntime(t, a, secrets, p)
			_, _, next := fixtures()
			next.subject = codearts.VerifiedSubject{Subject: "ca_slow_read", Tenant: "tenant", Scope: "authority"}
			next.credential.AccessKey = "new-oauth-access"
			r2 := testRuntime(t, a, secrets, next)
			seedAccount(t, r1, p, "ca_slow_read", false)
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			var loads atomic.Int32
			r1.opts.Secrets = &hookedSecrets{fakeSecrets: secrets, beforeLoad: func(ctx context.Context, ref string) error {
				if ref == legacyCredentialRef("ca_slow_read") && loads.Add(1) == 2 {
					close(started)
					<-release
					if loadFails {
						return credentialstore.ErrNotFound
					}
				}
				return nil
			}}
			type result struct {
				credential codearts.Credential
				err        error
			}
			done := make(chan result, 1)
			go func() { c, err := r1.credentials(context.Background(), "ca_slow_read"); done <- result{c, err} }()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("final credential read did not reach gate")
			}
			login, err := r2.BeginLogin(context.Background(), "http://127.0.0.1/callback")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r2.CompleteLogin(context.Background(), login.SessionID, "new-grant", "", nil); err != nil {
				t.Fatal(err)
			}
			unblock()
			select {
			case got := <-done:
				if got.err != nil || got.credential.AccessKey != next.credential.AccessKey {
					t.Fatalf("slow read returned superseded credential or error: %v", got.err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("publication retry did not finish")
			}
		})
	}
}

func TestChatRechecksPublicationAfterProtocolFactory(t *testing.T) {
	a, secrets, p := fixtures()
	r1 := testRuntime(t, a, secrets, p)
	_, _, next := fixtures()
	next.subject = codearts.VerifiedSubject{Subject: "ca_before_send", Tenant: "tenant", Scope: "authority"}
	next.credential.AccessKey = "replacement-before-send"
	r2 := testRuntime(t, a, secrets, next)
	seedAccount(t, r1, p, "ca_before_send", false)
	lease, err := r1.PickLease(context.Background(), "shared-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release(context.Background())
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	var gated atomic.Bool
	r1.opts.ProtocolFactory = func(ctx context.Context, id, purpose string) (Protocol, error) {
		if purpose == "chat" && gated.CompareAndSwap(false, true) {
			close(started)
			<-release
		}
		return p, nil
	}
	p.chat = func(ctx context.Context, credential codearts.Credential, req codearts.ChatRequest) (io.ReadCloser, error) {
		if credential.AccessKey != next.credential.AccessKey {
			t.Error("superseded credential reached protocol send")
		}
		return io.NopCloser(strings.NewReader("data: [DONE]\n\n")), nil
	}
	done := make(chan error, 1)
	go func() {
		stream, err := lease.ChatStream(context.Background(), map[string]any{"messages": []any{map[string]any{"role": "user", "content": "test"}}}, "trace")
		if stream != nil {
			_ = stream.Close()
		}
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("chat factory did not reach gate")
	}
	login, err := r2.BeginLogin(context.Background(), "http://127.0.0.1/callback")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r2.CompleteLogin(context.Background(), login.SessionID, "new-grant", "", nil); err != nil {
		t.Fatal(err)
	}
	unblock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("chat did not resume")
	}
	if p.chats.Load() != 1 {
		t.Fatal("publication change replayed chat")
	}
	// A late permission frame from that stream must not restrict another grant.
	login, err = r2.BeginLogin(context.Background(), "http://127.0.0.1/callback")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r2.CompleteLogin(context.Background(), login.SessionID, "third-grant", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := lease.ReportFailure(context.Background(), &codearts.Error{Kind: codearts.KindModelPermission, Scope: codearts.ScopeAccountModel}); err != nil {
		t.Fatal(err)
	}
	state, err := r2.view(context.Background())
	if err != nil || state.Accounts["ca_before_send"].ModelBlocked["shared-model"] {
		t.Fatal("late old stream error restricted a replacement publication")
	}
}

type gatedMessages struct {
	started chan struct{}
	release chan struct{}
}

func (m gatedMessages) MarshalJSON() ([]byte, error) {
	close(m.started)
	<-m.release
	return json.RawMessage(`[{"role":"user","content":"text"}]`), nil
}

func TestChatMethodTrackedAcrossReleaseAndShutdown(t *testing.T) {
	a, secrets, p := fixtures()
	r := testRuntime(t, a, secrets, p)
	seedAccount(t, r, p, "ca_lifecycle_gate", true)
	lease, err := r.PickLease(context.Background(), "shared-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release(context.Background())
	var secretReads, tracked atomic.Int32
	r.opts.Secrets = &hookedSecrets{fakeSecrets: secrets, beforeLoad: func(context.Context, string) error { secretReads.Add(1); return nil }}
	r.opts.Track = func() func() { tracked.Add(1); return func() { tracked.Add(-1) } }
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	done := make(chan error, 1)
	go func() {
		_, err := lease.ChatStream(context.Background(), map[string]any{"messages": gatedMessages{started: started, release: release}}, "gate")
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("chat did not reach pre-credential gate")
	}
	if err := lease.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	stop, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := r.Shutdown(stop); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown missed in-progress ChatStream: %v", err)
	}
	unblock()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("released chat was not canceled: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("chat did not stop")
	}
	stopAll, cancelAll := context.WithTimeout(context.Background(), time.Second)
	defer cancelAll()
	if err := r.Shutdown(stopAll); err != nil {
		t.Fatal(err)
	}
	if tracked.Load() != 0 || secretReads.Load() != 0 || p.refreshes.Load() != 0 {
		t.Fatal("canceled in-progress method started detached credential work")
	}
}

func TestCanceledCredentialsDoNotCreateFlight(t *testing.T) {
	a, secrets, p := fixtures()
	r := testRuntime(t, a, secrets, p)
	seedAccount(t, r, p, "ca_canceled", true)
	var tracked atomic.Int32
	r.opts.Track = func() func() { tracked.Add(1); return func() { tracked.Add(-1) } }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.credentials(ctx, "ca_canceled"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request did not stop before flight: %v", err)
	}
	r.mu.Lock()
	flights := len(r.flights)
	r.mu.Unlock()
	if flights != 0 || tracked.Load() != 0 || p.refreshes.Load() != 0 {
		t.Fatal("canceled request started credential worker")
	}
}
