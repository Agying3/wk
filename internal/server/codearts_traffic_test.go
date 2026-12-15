package server

import (
	"context"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/providers/codearts"
	"workbuddy2api/internal/upstream"
)

type codeArtsTrafficProtocol struct{ *codeArtsTestProtocol }

func (p *codeArtsTrafficProtocol) CompleteOAuth(ctx context.Context, session *codearts.OAuthSession, callback string) (codearts.Credential, error) {
	credential, err := p.codeArtsTestProtocol.CompleteOAuth(ctx, session, callback)
	credential.ClientID = "SYNTHETIC_CLIENT"
	credential.PKCEVerifier = "SYNTHETIC_PKCE"
	return credential, err
}

func (p *codeArtsTrafficProtocol) Refresh(_ context.Context, old codearts.Credential) (codearts.Credential, error) {
	old.RefreshToken = "SYNTHETIC_REFRESH_NEXT"
	old.SecurityToken = "SYNTHETIC_TOKEN_NEXT"
	old.ExpiresAt = time.Now().Add(2 * time.Hour)
	return old, nil
}

func TestCodeArtsTrafficSettlesEveryProtocolAttempt(t *testing.T) {
	for _, kind := range []string{"queue", "auth", "queue-failed", "setup-failed"} {
		t.Run(kind, func(t *testing.T) {
			var sends atomic.Int32
			p := &codeArtsTrafficProtocol{&codeArtsTestProtocol{}}
			p.chat = func(context.Context, codearts.ChatRequest) (io.ReadCloser, error) {
				if sends.Add(1) == 1 || kind == "queue-failed" {
					if kind == "auth" {
						return nil, &codearts.Error{Kind: codearts.KindAuthExpired, HTTPStatus: 401, Action: codearts.ActionRefresh, Scope: codearts.ScopeAccount}
					}
					return nil, &codearts.Error{Kind: codearts.KindQueue, HTTPStatus: 429, Code: "TM.00001041", Action: codearts.ActionWait, Scope: codearts.ScopeAccount}
				}
				return io.NopCloser(strings.NewReader(sseOK)), nil
			}
			rt, err := codeartsruntime.New(codeartsruntime.Options{
				Authority: &codeArtsTestAuthority{}, Secrets: &codeArtsTestSecrets{records: map[string]credentialstore.Record{}},
				ProtocolFactory: func(ctx context.Context, _, purpose string) (codeartsruntime.Protocol, error) {
					if purpose == "chat" {
						// Match the production transport: selection happens during setup.
						upstream.ObserveSelectedProxy(ctx, nil)
						if kind == "setup-failed" {
							return nil, codeartsruntime.ErrUnavailable
						}
					}
					return p, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if err := rt.Shutdown(ctx); err != nil {
					t.Error(err)
				}
			})
			login, err := rt.BeginLogin(context.Background(), "http://127.0.0.1:18686/oauth/callback")
			if err != nil {
				t.Fatal(err)
			}
			account, err := rt.CompleteLogin(context.Background(), login.SessionID, "synthetic callback", "test", []string{"Native-Model"})
			if err != nil {
				t.Fatal(err)
			}
			if err := rt.SetEnabled(context.Background(), account.AccountID, true); err != nil {
				t.Fatal(err)
			}
			h := newTestHandler(t, Config{APIKey: testAPIKey, CodeArts: rt, CodeArtsEnabled: true})
			response := codeArtsRequest(h, "POST", "/v1/chat/completions", testAPIKey, `{"model":"codearts/Native-Model","messages":[{"role":"user","content":"hello"}]}`)
			wantSuccess := int64(1)
			wantAttempts := int64(2)
			if kind == "queue-failed" || kind == "setup-failed" {
				wantSuccess = 0
			}
			if kind == "setup-failed" {
				wantAttempts = 0
			}
			if (response.Code == 200) != (wantSuccess == 1) || int64(sends.Load()) != wantAttempts {
				t.Fatalf("status=%d sends=%d", response.Code, sends.Load())
			}
			snapshot, err := h.cfg.Traffic.Snapshot(context.Background(), time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			for _, entity := range [][2]string{{"account", account.AccountID}, {"proxy", "direct"}, {"proxy_group", "direct"}} {
				if wantAttempts == 0 {
					for _, row := range snapshot.Rows {
						if row.Dimension == entity[0] && row.ID == entity[1] && (row.Requests != 0 || row.CurrentConcurrency != 0) {
							t.Fatalf("setup counted as an attempt: %+v", row)
						}
					}
					continue
				}
				row := trafficRow(t, snapshot, entity[0], entity[1])
				if row.Requests != wantAttempts || row.Completed != wantAttempts || row.CurrentConcurrency != 0 || row.Successes != wantSuccess || row.Failures != wantAttempts-wantSuccess {
					t.Fatalf("unsettled attempts for %v: %+v", entity, row)
				}
			}
			total := trafficRow(t, snapshot, "total", "all")
			if total.Requests != 1 || total.Completed != 1 || total.CurrentConcurrency != 0 || total.Successes != wantSuccess {
				t.Fatalf("client request counted as attempts: %+v", total)
			}
		})
	}
}
