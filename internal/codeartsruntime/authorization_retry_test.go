package codeartsruntime

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/providers/codearts"
)

func TestCodeArtsCredentialRetryRequiresExplicitAuthenticationRejection(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		unknown bool
		want    bool
	}{
		{"http-401", 401, false, true},
		{"http-403", 403, false, true},
		{"http-200-sse", 200, false, false},
		{"missing-status", 0, false, false},
		{"http-500", 500, false, false},
		{"unknown-result", 401, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := &codearts.Error{Kind: codearts.KindAuthExpired, Action: codearts.ActionRefresh, HTTPStatus: tc.status, UnknownResult: tc.unknown}
			if got := safeCredentialRetry(failure); got != tc.want {
				t.Fatalf("credential retry=%v want=%v", got, tc.want)
			}
		})
	}
	if safeCredentialRetry(&codearts.Error{HTTPStatus: 401, Action: codearts.ActionRefresh}) {
		t.Fatal("unclassified authentication failure requested replay")
	}
}

func TestCodeArtsHTTP200SSETokenExpiryIsNotReplayed(t *testing.T) {
	authority, secrets, protocol := fixtures()
	rt := testRuntime(t, authority, secrets, protocol)
	seedAccount(t, rt, protocol, "ca_sse_expiry", false)
	var sends atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sends.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"token expired\"}}\n\n")
	}))
	defer server.Close()
	client, err := codearts.New(codearts.Config{HTTPClient: server.Client(), Endpoints: codearts.Endpoints{ChatURL: server.URL}, Now: func() time.Time { return protocol.now }})
	if err != nil {
		t.Fatal(err)
	}
	protocol.chat = func(ctx context.Context, credential codearts.Credential, request codearts.ChatRequest) (io.ReadCloser, error) {
		return client.ChatStream(ctx, credential, request)
	}
	lease, err := rt.PickLease(context.Background(), "shared-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release(context.Background())
	stream, err := lease.ChatStream(context.Background(), map[string]any{"messages": []any{map[string]any{"role": "user", "content": "SSE retry boundary"}}}, "")
	if stream != nil {
		_ = stream.Close()
	}
	class := codearts.Classify(err)
	if err == nil || class.Kind != codearts.KindAuthExpired || class.HTTPStatus != 200 || sends.Load() != 1 || protocol.refreshes.Load() != 0 || lease.AttemptCount() != 1 {
		t.Fatalf("SSE failure was replayed: class=%+v sends=%d refreshes=%d attempts=%d", class, sends.Load(), protocol.refreshes.Load(), lease.AttemptCount())
	}
}

func TestCodeArtsAuthenticationAndAdmissionRetryShareTwoAttemptBudget(t *testing.T) {
	for _, firstAuth := range []bool{false, true} {
		name := "queue-then-auth"
		if firstAuth {
			name = "auth-then-queue"
		}
		t.Run(name, func(t *testing.T) {
			authority, secrets, protocol := fixtures()
			rt := testRuntime(t, authority, secrets, protocol)
			seedAccount(t, rt, protocol, "ca_retry_budget", false)
			protocol.chat = func(context.Context, codearts.Credential, codearts.ChatRequest) (io.ReadCloser, error) {
				if (protocol.chats.Load() == 1) == firstAuth {
					return nil, &codearts.Error{Kind: codearts.KindAuthExpired, Action: codearts.ActionRefresh, HTTPStatus: 401}
				}
				return nil, &codearts.Error{Kind: codearts.KindQueue, Code: "TM.00001041", HTTPStatus: 429}
			}
			lease, err := rt.PickLease(context.Background(), "shared-model", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Release(context.Background())
			_, err = lease.ChatStream(context.Background(), map[string]any{"messages": []any{map[string]any{"role": "user", "content": "retry budget"}}}, "")
			wantRefresh := int32(0)
			if firstAuth {
				wantRefresh = 1
			}
			if err == nil || lease.AttemptCount() != 2 || protocol.refreshes.Load() != wantRefresh {
				t.Fatalf("retry budget multiplied: attempts=%d refreshes=%d err=%v", lease.AttemptCount(), protocol.refreshes.Load(), err)
			}
		})
	}
}

func TestCodeArtsAdmissionRecheckedAfterFactoryAndBeforeRefresh(t *testing.T) {
	for _, revokeInFactory := range []bool{false, true} {
		name := "before-refresh"
		if revokeInFactory {
			name = "after-factory"
		}
		t.Run(name, func(t *testing.T) {
			authority, secrets, protocol := fixtures()
			rt := testRuntime(t, authority, secrets, protocol)
			seedAccount(t, rt, protocol, "ca_admission", false)
			var revoked atomic.Bool
			rt.opts.ProtocolFactory = func(context.Context, string, string) (Protocol, error) {
				if revokeInFactory {
					revoked.Store(true)
				}
				return protocol, nil
			}
			protocol.chat = func(context.Context, codearts.Credential, codearts.ChatRequest) (io.ReadCloser, error) {
				revoked.Store(true)
				return nil, &codearts.Error{Kind: codearts.KindAuthExpired, Action: codearts.ActionRefresh, HTTPStatus: 401}
			}
			lease, err := rt.PickLease(context.Background(), "shared-model", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Release(context.Background())
			stream, err := lease.ChatStreamWithAdmission(context.Background(), map[string]any{"messages": []any{map[string]any{"role": "user", "content": "authorization fence"}}}, "", func() error {
				if revoked.Load() {
					return ErrUnavailable
				}
				return nil
			})
			if stream != nil {
				_ = stream.Close()
			}
			wantSends := int32(1)
			if revokeInFactory {
				wantSends = 0
			}
			if err != ErrUnavailable || protocol.chats.Load() != wantSends || protocol.refreshes.Load() != 0 {
				t.Fatalf("authorization change sent or refreshed: sends=%d refreshes=%d err=%v", protocol.chats.Load(), protocol.refreshes.Load(), err)
			}
		})
	}
}
