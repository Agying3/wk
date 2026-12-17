package codeartsruntime

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/providers/codearts"
)

type modelRequestRoundTripper func(*http.Request) (*http.Response, error)

func (f modelRequestRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestModelRequestCheckRechecksAuthorityAfterPacing(t *testing.T) {
	for _, change := range []string{"delete", "rotate", "periodic-disable", "attempt", "attempt-publication", "attempt-expired", "handoff", "manual-disable", "manual-unchanged"} {
		t.Run(change, func(t *testing.T) {
			authority, secrets, base := fixtures()
			protocol := &discoveringProtocol{fakeProtocol: base}
			r := discoveryRuntime(t, authority, secrets, protocol)
			const id = "ca_paced_models"
			seedAccount(t, r, base, id, false)
			entered, release := make(chan struct{}, 3), make(chan struct{})
			var unblockOnce sync.Once
			unblock := func() { unblockOnce.Do(func() { close(release) }) }
			defer unblock()
			var calls atomic.Int32
			client, err := codearts.New(codearts.Config{
				HTTPClient: &http.Client{Transport: modelRequestRoundTripper(func(request *http.Request) (*http.Response, error) {
					calls.Add(1)
					// Read through the same authority while sending. A request must
					// never retain the authority lock acquired by its preflight check.
					if _, err := authority.View(request.Context(), stateKey); err != nil {
						return nil, err
					}
					var body string
					switch request.URL.Path {
					case "/agents":
						body = `{"agents":[{"agent_id":"primary","is_primary_agent":true}]}`
					case "/detail":
						body = `{"gpts":{"models":[{"model_name":"paced-model"}]}}`
					case "/builtin":
						body = `{"builtinModels":[]}`
					case "/benefit":
						body = `{"error_code":"0000","result":{"models":[]}}`
					default:
						t.Error("unexpected model endpoint")
						body = `{}`
					}
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
				})},
				Now:       func() time.Time { return base.now },
				Endpoints: codearts.Endpoints{AgentListURL: "http://127.0.0.1/agents", AgentDetailURL: "http://127.0.0.1/detail", BuiltinModelsURL: "http://127.0.0.1/builtin", BenefitConfigURL: "http://127.0.0.1/benefit"},
				BeforeModelRequest: func(ctx context.Context) error {
					select {
					case entered <- struct{}{}:
					default:
					}
					select {
					case <-release:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			protocol.discover = client.DiscoverModels
			done := make(chan error, 1)
			go func() {
				if change == "periodic-disable" {
					done <- r.RefreshDueModels(t.Context())
					return
				}
				_, err := r.RefreshModels(t.Context(), id)
				done <- err
			}()
			for range 3 {
				select {
				case <-entered:
				case <-time.After(3 * time.Second):
					t.Fatal("all directory sources did not reach pacing")
				}
			}
			if calls.Load() != 0 {
				t.Fatal("model request escaped the blocked pacer")
			}
			switch change {
			case "delete":
				err = r.Delete(t.Context(), id)
			case "rotate":
				err = r.update(t.Context(), func(s *runtimeState) error {
					s.Accounts[id].RefreshRequired = s.Accounts[id].Generation
					return nil
				})
				if err == nil {
					_, err = r.credentials(t.Context(), id)
				}
				if err == nil && base.refreshes.Load() != 1 {
					t.Fatal("fixture did not commit a credential successor")
				}
			case "periodic-disable", "manual-disable":
				err = r.SetEnabled(t.Context(), id, false)
			case "attempt":
				err = r.update(t.Context(), func(s *runtimeState) error {
					s.Accounts[id].ModelTask.AttemptID = "replacement-model-attempt"
					return nil
				})
			case "attempt-publication":
				err = r.update(t.Context(), func(s *runtimeState) error {
					s.Accounts[id].ModelTask.Generation++
					return nil
				})
			case "attempt-expired":
				err = r.update(t.Context(), func(s *runtimeState) error {
					s.Accounts[id].ModelTask.Deadline = base.now
					return nil
				})
			case "handoff":
				err = r.update(t.Context(), func(s *runtimeState) error {
					handoffID := "cah_" + strings.Repeat("a", 40)
					s.Version = 2
					s.Handoffs[handoffID] = &handoffRecord{HandoffStatus: HandoffStatus{HandoffID: handoffID, Role: "source", SourceAccountID: id, Phase: "waiting_for_work"}, TokenHash: strings.Repeat("b", 64)}
					s.Accounts[id].Handoff = &accountHandoff{ID: handoffID, Role: "source", Phase: "waiting_for_work"}
					return nil
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			unblock()
			select {
			case err = <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("paced model task did not finish")
			}
			manualAllowed := change == "manual-disable" || change == "manual-unchanged"
			if manualAllowed {
				if err != nil || calls.Load() != 4 {
					t.Fatalf("compatible manual discovery: calls=%d err=%v", calls.Load(), err)
				}
				account, getErr := r.Get(t.Context(), id)
				if getErr != nil || account.Enabled != (change == "manual-unchanged") || !hasModel(account, "paced-model") {
					t.Fatal("manual discovery changed enablement or lost its catalog")
				}
			} else if err == nil || calls.Load() != 0 {
				t.Fatalf("revoked discovery sent old requests: calls=%d err=%v", calls.Load(), err)
			}
			if change == "attempt" {
				state, viewErr := r.view(t.Context())
				if viewErr != nil || state.Accounts[id].ModelTask == nil || state.Accounts[id].ModelTask.AttemptID != "replacement-model-attempt" {
					t.Fatal("old task cleared the replacement attempt")
				}
			}
		})
	}
}
