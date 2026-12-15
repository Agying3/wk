package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
	"workbuddy2api/internal/providers/codearts"
)

func codeArtsAuthorizationHarness(t *testing.T, beforeChat func(context.Context)) (authedHandler, *codeartsruntime.Runtime, *codeArtsTestProtocol, string, *groups.Store, *codeArtsTestAuthority) {
	t.Helper()
	p, authority := &codeArtsTestProtocol{}, &codeArtsTestAuthority{}
	rt, err := codeartsruntime.New(codeartsruntime.Options{
		Authority: authority,
		Secrets:   &codeArtsTestSecrets{records: map[string]credentialstore.Record{}},
		ProtocolFactory: func(ctx context.Context, _, purpose string) (codeartsruntime.Protocol, error) {
			if purpose == "chat" && beforeChat != nil {
				beforeChat(ctx)
			}
			return p, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := rt.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	login, err := rt.BeginLogin(context.Background(), "http://127.0.0.1/callback")
	if err != nil {
		t.Fatal(err)
	}
	result, err := rt.CompleteLogin(context.Background(), login.SessionID, "synthetic callback", "test", []string{"Native-Model"})
	if err != nil {
		t.Fatal(err)
	}
	gs, err := groups.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"huawei", "other"} {
		if err := gs.Create(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := gs.SetAccountGroups(result.AccountID, []string{"huawei"}); err != nil {
		t.Fatal(err)
	}
	if err := rt.SetEnabled(context.Background(), result.AccountID, true); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, CodeArts: rt, CodeArtsEnabled: true, Groups: gs})
	return h, rt, p, result.AccountID, gs, authority
}

func waitCodeArtsAuthorizationQueue(t *testing.T, authority *codeArtsTestAuthority) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		authority.mu.Lock()
		var state struct {
			Waiters map[string]json.RawMessage `json:"waiters"`
		}
		err := json.Unmarshal(authority.raw, &state)
		authority.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Waiters) == 1 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("request did not enter the admission queue")
}

func TestCodeArtsRechecksKeyAuthorizationAtQueueSendAndRetry(t *testing.T) {
	mutations := []struct {
		name  string
		apply func(*groups.Store, groups.Key) error
	}{
		{"delete", func(gs *groups.Store, key groups.Key) error { return gs.DeleteKey(key.ID) }},
		{"revoke-provider", func(gs *groups.Store, key groups.Key) error {
			grants := []string{provider.WorkBuddy}
			return gs.UpdateKeyWithProviders(key.ID, "", "huawei", &grants)
		}},
		{"rebind-group", func(gs *groups.Store, key groups.Key) error { return gs.UpdateKey(key.ID, "", "other") }},
	}
	for _, phase := range []string{"queue", "before-send", "retry"} {
		for _, mutation := range mutations {
			t.Run(phase+"/"+mutation.name, func(t *testing.T) {
				entered, release := make(chan struct{}), make(chan struct{})
				var once sync.Once
				unblock := func() { once.Do(func() { close(release) }) }
				defer unblock()
				gate := func(ctx context.Context) {
					if phase == "before-send" {
						close(entered)
						select {
						case <-release:
						case <-ctx.Done():
						}
					}
				}
				h, rt, protocol, _, gs, authority := codeArtsAuthorizationHarness(t, gate)
				key, err := gs.CreateKeyWithProviders("request-key", "huawei", []string{provider.CodeArts})
				if err != nil {
					t.Fatal(err)
				}
				mutationResult := make(chan error, 1)
				if phase == "retry" {
					var mutationOnce sync.Once
					protocol.chat = func(context.Context, codearts.ChatRequest) (io.ReadCloser, error) {
						mutationOnce.Do(func() { mutationResult <- mutation.apply(gs, key) })
						return nil, &codearts.Error{Kind: codearts.KindQueue, HTTPStatus: 429, Code: "TM.00001041"}
					}
				}
				var held *codeartsruntime.Lease
				if phase == "queue" {
					held, err = rt.PickLease(context.Background(), "Native-Model", nil)
					if err != nil {
						t.Fatal(err)
					}
					defer held.Release(context.Background())
				}
				done := make(chan *httptest.ResponseRecorder, 1)
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				go func() {
					r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"codearts/Native-Model","messages":[{"role":"user","content":"authorization regression"}]}`)).WithContext(ctx)
					r.Header.Set("Authorization", "Bearer "+key.Key)
					r.Header.Set("Content-Type", "application/json")
					w := httptest.NewRecorder()
					h.ServeHTTP(w, r)
					done <- w
				}()
				if phase == "queue" {
					waitCodeArtsAuthorizationQueue(t, authority)
				} else if phase == "before-send" {
					select {
					case <-entered:
					case <-ctx.Done():
						t.Fatal("request did not reach the protocol factory")
					}
				}
				if phase != "retry" {
					if err := mutation.apply(gs, key); err != nil {
						t.Fatal(err)
					}
					unblock()
					if held != nil {
						if err := held.Release(context.Background()); err != nil {
							t.Fatal(err)
						}
					}
				}
				select {
				case w := <-done:
					if w.Code != http.StatusServiceUnavailable {
						t.Fatalf("revoked request status=%d body=%s", w.Code, w.Body.String())
					}
				case <-ctx.Done():
					t.Fatal("revoked request did not finish")
				}
				wantCalls := 0
				if phase == "retry" {
					wantCalls = 1
					if err := <-mutationResult; err != nil {
						t.Fatal(err)
					}
				}
				protocol.mu.Lock()
				calls := len(protocol.calls)
				protocol.mu.Unlock()
				if calls != wantCalls {
					t.Fatalf("revoked authorization reached protocol: sends=%d want=%d", calls, wantCalls)
				}
			})
		}
	}
}

func TestCodeArtsCurrentAuthorizationPreservesAdminAndPlaygroundScope(t *testing.T) {
	h, _, _, id, gs := codeArtsHarness(t)
	for _, cookie := range []bool{false, true} {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		scope := requestScope{kind: "admin", adminKey: !cookie}
		if cookie {
			h.sessionsMu.Lock()
			h.sessions[sessionDigest("codearts-console")] = time.Now().Add(time.Hour)
			h.sessionsMu.Unlock()
			r.AddCookie(&http.Cookie{Name: "wb2api_frontend", Value: "codearts-console"})
		} else {
			r.Header.Set("Authorization", "Bearer "+testAPIKey)
		}
		r = r.WithContext(context.WithValue(r.Context(), scopeKey{}, scope))
		if allow, err := h.codeArtsCurrentAllow(r); err != nil || allow != nil {
			t.Fatalf("admin authorization narrowed unexpectedly: allow=%v err=%v", allow, err)
		}
		scope.kind, scope.group, scope.accountUID = "playground", "huawei", id
		scope.selection = map[string]bool{id: true}
		r = r.WithContext(context.WithValue(r.Context(), scopeKey{}, scope))
		if allow, err := h.codeArtsCurrentAllow(r); err != nil || len(allow) != 1 || !allow[id] {
			t.Fatalf("playground selection lost: allow=%v err=%v", allow, err)
		}
		if err := gs.SetAccountGroups(id, nil); err != nil {
			t.Fatal(err)
		}
		if allow, err := h.codeArtsCurrentAllow(r); err != nil || len(allow) != 0 {
			t.Fatalf("playground selection expanded or kept removed membership: allow=%v err=%v", allow, err)
		}
		if err := gs.SetAccountGroups(id, []string{"huawei"}); err != nil {
			t.Fatal(err)
		}
		if cookie {
			h.sessionsMu.Lock()
			delete(h.sessions, sessionDigest("codearts-console"))
			h.sessionsMu.Unlock()
		} else {
			r.Header.Set("Authorization", "Bearer revoked-admin-key")
		}
		if _, err := h.codeArtsCurrentAllow(r); err != codeartsruntime.ErrUnavailable {
			t.Fatalf("revoked playground administrator retained admission: %v", err)
		}
	}
}
