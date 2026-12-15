package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
	"workbuddy2api/internal/providers/codearts"
)

type handoffServerSecrets struct {
	*codeArtsTestSecrets
	identity string
}

func (s *handoffServerSecrets) Identity() string { return s.identity }

type handoffServerProtocol struct{ codeArtsTestProtocol }

func (p *handoffServerProtocol) CompleteOAuth(context.Context, *codearts.OAuthSession, string) (codearts.Credential, error) {
	return codearts.Credential{AccessKey: "handoff-test-access", SecretKey: "handoff-test-secret", SecurityToken: "handoff-test-security", RefreshToken: "handoff-test-refresh", ClientID: "handoff-test-client", PKCEVerifier: "handoff-test-verifier", DPoPPrivateJWK: codearts.PrivateJWK{D: "handoff-test-private-key"}, ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func newHandoffServer(t *testing.T, identity string, source bool) (*Handler, *codeartsruntime.Runtime, *groups.Store, string) {
	return newHandoffServerWithAuthority(t, identity, source, &codeArtsTestAuthority{})
}

func newHandoffServerWithAuthority(t *testing.T, identity string, source bool, authority *codeArtsTestAuthority) (*Handler, *codeartsruntime.Runtime, *groups.Store, string) {
	t.Helper()
	p := &handoffServerProtocol{}
	rt, err := codeartsruntime.New(codeartsruntime.Options{Authority: authority, Secrets: &handoffServerSecrets{codeArtsTestSecrets: &codeArtsTestSecrets{records: map[string]credentialstore.Record{}}, identity: identity}, ProtocolFactory: func(context.Context, string, string) (codeartsruntime.Protocol, error) { return p, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if e := rt.Shutdown(ctx); e != nil {
			t.Error(e)
		}
	})
	gs, err := groups.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = gs.Create("huawei"); err != nil {
		t.Fatal(err)
	}
	id := ""
	if source {
		login, e := rt.BeginLogin(context.Background(), "http://127.0.0.1:18686/callback")
		if e != nil {
			t.Fatal(e)
		}
		result, e := rt.CompleteLogin(context.Background(), login.SessionID, "synthetic callback", "handoff", []string{"Native-Model"})
		if e != nil {
			t.Fatal(e)
		}
		id = result.AccountID
		if e = gs.SetAccountGroups(id, []string{"huawei"}); e != nil {
			t.Fatal(e)
		}
		if e = rt.SetEnabled(context.Background(), id, true); e != nil {
			t.Fatal(e)
		}
	}
	h := NewHandler(Config{APIKey: testAPIKey, CodeArts: rt, CodeArtsEnabled: true, Groups: gs})
	return h, rt, gs, id
}

func handoffServerRequest(h http.Handler, method, path, key, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:32123"
	r.Header.Set("Content-Type", "application/json")
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestCodeArtsHandoffHTTPMoveEndToEnd(t *testing.T) {
	target, targetRT, _, _ := newHandoffServer(t, "handoff-target", false)
	remote := httptest.NewServer(target)
	defer remote.Close()
	w := handoffServerRequest(target, "POST", "/admin/providers/codearts/handoffs/receive-tickets", testAPIKey, `{"groups":["huawei"],"expires_in_seconds":600}`)
	if w.Code != 200 {
		t.Fatalf("ticket status=%d", w.Code)
	}
	var ticket codeartsruntime.ReceiveTicket
	if json.Unmarshal(w.Body.Bytes(), &ticket) != nil || ticket.Token == "" {
		t.Fatal("ticket response missing capability")
	}
	source, sourceRT, _, id := newHandoffServer(t, "handoff-source", true)
	body, _ := json.Marshal(codeartsruntime.HandoffDestination{URL: remote.URL, HandoffID: ticket.HandoffID, Token: ticket.Token})
	w = handoffServerRequest(source, "POST", "/admin/providers/codearts/accounts/"+id+"/handoffs", testAPIKey, string(body))
	if w.Code != 200 {
		t.Fatalf("source transfer status=%d", w.Code)
	}
	var status codeartsruntime.HandoffStatus
	if json.Unmarshal(w.Body.Bytes(), &status) != nil || status.Phase != "complete" || !status.SourceRetired {
		t.Fatal("HTTP move did not complete")
	}
	from, _ := sourceRT.Get(context.Background(), id)
	to, err := targetRT.Get(context.Background(), status.TargetAccountID)
	if err != nil || from.Enabled || from.State != "handoff_retired" || to.Enabled || to.State != "ready" {
		t.Fatal("move activation boundary violated")
	}
	for _, h := range []http.Handler{source, target} {
		w = handoffServerRequest(h, "GET", "/admin/providers/codearts/handoffs/"+ticket.HandoffID, testAPIKey, "")
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("status unavailable or cacheable")
		}
		for _, secret := range []string{ticket.Token, "handoff-test-secret", "handoff-test-security", "handoff-test-refresh", "handoff-test-verifier", "handoff-test-private-key"} {
			if strings.Contains(w.Body.String(), secret) {
				t.Fatal("handoff status disclosed secret")
			}
		}
	}
}

func TestCodeArtsHandoffTicketAuthenticationAndTransport(t *testing.T) {
	h, _, gs, _ := newHandoffServer(t, "handoff-auth", false)
	groupKey, err := gs.CreateKeyWithProviders("codearts-only", "huawei", []string{provider.CodeArts})
	if err != nil {
		t.Fatal(err)
	}
	base := "/admin/providers/codearts/handoffs"
	if w := handoffServerRequest(h, "POST", base+"/receive-tickets", groupKey.Key, `{"groups":["huawei"]}`); w.Code != 401 {
		t.Fatal("provider key issued a handoff capability")
	}
	w := handoffServerRequest(h, "POST", base+"/receive-tickets", testAPIKey, `{"groups":["huawei"]}`)
	var ticket codeartsruntime.ReceiveTicket
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &ticket) != nil {
		t.Fatal("admin could not issue ticket")
	}
	peer := base + "/" + ticket.HandoffID + "/peer-status"
	if w = handoffServerRequest(h, "GET", peer, testAPIKey, ""); w.Code != 401 {
		t.Fatal("admin key substituted for receiver capability")
	}
	if w = handoffServerRequest(h, "GET", peer, ticket.Token, ""); w.Code != 200 {
		t.Fatal("scoped capability rejected")
	}
	if w = handoffServerRequest(h, "GET", base+"/"+ticket.HandoffID, ticket.Token, ""); w.Code != 401 {
		t.Fatal("receiver capability entered admin API")
	}
	if w = handoffServerRequest(h, "GET", peer+"?token="+ticket.Token, ticket.Token, ""); w.Code != 401 {
		t.Fatal("capability query accepted")
	}
	for _, path := range []string{base + "/receive-tickets", peer} {
		r := httptest.NewRequest("POST", path, strings.NewReader(`{"groups":["huawei"]}`))
		if path == peer {
			r.Method = "GET"
		}
		r.RemoteAddr = "192.0.2.10:1234"
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("Authorization", "Bearer "+testAPIKey)
		if path == peer {
			r.Header.Set("Authorization", "Bearer "+ticket.Token)
		}
		w = httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 && w.Code != 401 {
			t.Fatal("untrusted forwarded transport bypassed TLS/loopback requirement")
		}
	}
	if w = handoffServerRequest(h, "POST", base+"/"+ticket.HandoffID+"/receive", ticket.Token, strings.Repeat(" ", codeartsruntime.MaxHandoffReceiveBytes+1)+`{}`); w.Code != 400 {
		t.Fatal("unbounded peer body accepted")
	}
	if w = handoffServerRequest(h, "POST", base+"/"+ticket.HandoffID+"/rotate-ticket", testAPIKey, `{"expires_in_seconds":30}`); w.Code != 400 {
		t.Fatal("unsafe expiry accepted")
	}
}

func TestCodeArtsHandoffHTTPReclaimAfterTargetGroupFailure(t *testing.T) {
	target, targetRT, targetGroups, _ := newHandoffServer(t, "handoff-reclaim-target", false)
	remote := httptest.NewServer(target)
	defer remote.Close()
	base := "/admin/providers/codearts/handoffs"
	w := handoffServerRequest(target, "POST", base+"/receive-tickets", testAPIKey, `{"groups":["huawei"]}`)
	var ticket codeartsruntime.ReceiveTicket
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &ticket) != nil {
		t.Fatal("receiver ticket unavailable")
	}
	// Removing the selected group after ticket issuance makes the real target
	// binding fail. The source has already sent its bundle but cannot retire.
	if err := targetGroups.Delete("huawei"); err != nil {
		t.Fatal(err)
	}
	source, sourceRT, _, id := newHandoffServer(t, "handoff-reclaim-source", true)
	destination := codeartsruntime.HandoffDestination{URL: remote.URL, HandoffID: ticket.HandoffID, Token: ticket.Token}
	body, _ := json.Marshal(destination)
	w = handoffServerRequest(source, "POST", "/admin/providers/codearts/accounts/"+id+"/handoffs", testAPIKey, string(body))
	var pending codeartsruntime.HandoffStatus
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &pending) != nil || pending.Phase != "sending" || !pending.CanReclaim || pending.SourceRetired {
		t.Fatal("group failure did not leave an explicit reclaimable handoff")
	}
	path := base + "/" + ticket.HandoffID + "/reclaim"
	if wrong := handoffServerRequest(source, "POST", base+"/cah_"+strings.Repeat("f", 40)+"/reclaim", testAPIKey, string(body)); wrong.Code != 400 {
		t.Fatal("reclaim accepted a different path handoff identity")
	}
	if wrong := handoffServerRequest(source, "POST", path, ticket.Token, string(body)); wrong.Code != 401 {
		t.Fatal("scoped target ticket substituted for source admin authorization")
	}
	w = handoffServerRequest(source, "POST", path, testAPIKey, string(body))
	var reclaimed codeartsruntime.HandoffStatus
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reclaimed) != nil || reclaimed.State != "aborted" || reclaimed.Phase != "aborted" || !reclaimed.Revoked || reclaimed.CanReclaim {
		t.Fatal("HTTP reclaim did not confirm receiver cleanup")
	}
	from, err := sourceRT.Get(context.Background(), id)
	if err != nil || from.Enabled || from.State != "ready" {
		t.Fatal("reclaim did not leave the source disabled and recoverable")
	}
	accounts, err := targetRT.List(context.Background())
	if err != nil || len(accounts) != 0 {
		t.Fatal("revoked receiver remained active")
	}
	w = handoffServerRequest(target, "GET", base+"/"+ticket.HandoffID+"/peer-status", ticket.Token, "")
	var receipt codeartsruntime.HandoffStatus
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &receipt) != nil || !receipt.Revoked || receipt.CredentialDigest != reclaimed.CredentialDigest {
		t.Fatal("scoped peer did not retain a matching cleanup receipt")
	}
	for _, secret := range []string{ticket.Token, "handoff-test-secret", "handoff-test-refresh", "handoff-test-private-key"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatal("revocation receipt disclosed secret material")
		}
	}
}
