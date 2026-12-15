package codeartsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/providers/codearts"
)

type handoffTestSecrets struct {
	*fakeSecrets
	identity   string
	failDelete atomic.Bool
}

func (s *handoffTestSecrets) Identity() string { return s.identity }
func (s *handoffTestSecrets) Delete(ctx context.Context, ref string) error {
	if s.failDelete.Load() {
		return credentialstore.ErrUnavailable
	}
	return s.fakeSecrets.Delete(ctx, ref)
}

type localHandoffPeer struct {
	target       *Runtime
	bind         HandoffBindGroups
	loseReceive  bool
	loseFinalize bool
	loseRevoke   bool
	finalizes    int
}

func (p *localHandoffPeer) Status(ctx context.Context, id, token string) (HandoffStatus, error) {
	return p.target.PeerHandoffStatus(ctx, id, token)
}
func (p *localHandoffPeer) Receive(ctx context.Context, id, token string, b HandoffBundle) (HandoffStatus, error) {
	status, err := p.target.ReceiveHandoff(ctx, id, token, b, p.bind)
	if err == nil && p.loseReceive {
		p.loseReceive = false
		return HandoffStatus{}, ErrHandoffUnknown
	}
	return status, err
}
func (p *localHandoffPeer) Resume(ctx context.Context, id, token string) (HandoffStatus, error) {
	return p.target.ResumeReceiveHandoff(ctx, id, token, p.bind)
}
func (p *localHandoffPeer) Finalize(ctx context.Context, id, token string, c HandoffCommit) (HandoffStatus, error) {
	p.finalizes++
	status, err := p.target.FinalizeReceiveHandoff(ctx, id, token, c, p.bind)
	if err == nil && p.loseFinalize {
		p.loseFinalize = false
		return HandoffStatus{}, ErrHandoffUnknown
	}
	return status, err
}

func (p *localHandoffPeer) Revoke(ctx context.Context, id, token string, v HandoffRevocation) (HandoffStatus, error) {
	status, err := p.target.RevokeReceiveHandoff(ctx, id, token, v)
	if err == nil && p.loseRevoke {
		p.loseRevoke = false
		return HandoffStatus{}, ErrHandoffUnknown
	}
	return status, err
}

func newHandoffTestRuntime(t *testing.T, identity string) (*Runtime, *fakeAuthority, *handoffTestSecrets, *fakeProtocol) {
	t.Helper()
	a, s, p := fixtures()
	p.subject = codearts.VerifiedSubject{Subject: "ca_source", Tenant: "tenant", Scope: "authority"}
	secrets := &handoffTestSecrets{fakeSecrets: s, identity: identity}
	r, err := New(Options{Authority: a, Secrets: secrets, Now: func() time.Time { return p.now }, ProtocolFactory: func(context.Context, string, string) (Protocol, error) { return p, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if e := r.Shutdown(ctx); e != nil {
			t.Error(e)
		}
	})
	return r, a, secrets, p
}

func handoffTestPair(t *testing.T) (*Runtime, *Runtime, *handoffTestSecrets, *fakeProtocol, ReceiveTicket, *localHandoffPeer) {
	t.Helper()
	source, _, secrets, sp := newHandoffTestRuntime(t, "source-secure-backend")
	seedAccount(t, source, sp, "ca_source", false)
	target, _, _, _ := newHandoffTestRuntime(t, "target-secure-backend")
	ticket, err := target.CreateReceiveTicket(context.Background(), []string{"huawei"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	peer := &localHandoffPeer{target: target, bind: func(context.Context, string, []string) error { return nil }}
	return source, target, secrets, sp, ticket, peer
}

func destinationFor(ticket ReceiveTicket) HandoffDestination {
	return HandoffDestination{URL: "https://target.invalid", HandoffID: ticket.HandoffID, Token: ticket.Token}
}

func TestHandoffMovesCompleteBundleAndLostAcknowledgements(t *testing.T) {
	source, target, secrets, p, ticket, peer := handoffTestPair(t)
	peer.loseReceive = true
	peer.loseFinalize = true
	status, err := source.TransferAccount(context.Background(), "ca_source", destinationFor(ticket), peer)
	if err != nil || status.Phase != "complete" || !status.SourceRetired || status.TargetAccountID == "" {
		t.Fatalf("move phase=%s err=%v", status.Phase, err)
	}
	from, err := source.Get(context.Background(), "ca_source")
	if err != nil || from.Enabled || from.State != "handoff_retired" {
		t.Fatal("source was not retired")
	}
	to, err := target.Get(context.Background(), status.TargetAccountID)
	if err != nil || to.Enabled || to.State != "ready" {
		t.Fatal("target must finish disabled")
	}
	if err = source.SetEnabled(context.Background(), from.ID, true); !errors.Is(err, ErrHandoff) {
		t.Fatal("retired source was enabled")
	}
	if err = target.SetEnabled(context.Background(), to.ID, true); err != nil {
		t.Fatal(err)
	}
	secrets.mu.Lock()
	remaining := len(secrets.values)
	secrets.mu.Unlock()
	if remaining != 0 || p.refreshes.Load() != 0 {
		t.Fatal("source credential remained or refresh token was consumed")
	}
	if _, err = source.TransferAccount(context.Background(), "ca_source", destinationFor(ticket), peer); err != nil {
		t.Fatal("completed recovery was not idempotent")
	}
	state, err := target.view(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rec, err := target.opts.Secrets.Load(context.Background(), state.Accounts[to.ID].CredentialRef)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeCredential(rec)
	if err != nil || got.ClientID != p.credential.ClientID || got.RefreshToken != p.credential.RefreshToken || got.PKCEVerifier != p.credential.PKCEVerifier || got.DPoPPrivateJWK != p.credential.DPoPPrivateJWK {
		t.Fatal("complete bound OAuth bundle was not retained")
	}
}

func TestHandoffReceivedAccountCanMoveToThirdRuntime(t *testing.T) {
	ctx := context.Background()
	source, middle, sourceSecrets, sourceProtocol, firstTicket, firstPeer := handoffTestPair(t)
	first, err := source.TransferAccount(ctx, "ca_source", destinationFor(firstTicket), firstPeer)
	if err != nil || first.Phase != "complete" || !first.SourceRetired {
		t.Fatalf("first move phase=%s err=%v", first.Phase, err)
	}
	if err := middle.SetEnabled(ctx, first.TargetAccountID, true); err != nil {
		t.Fatal(err)
	}
	third, _, thirdSecrets, thirdProtocol := newHandoffTestRuntime(t, "third-secure-backend")
	secondTicket, err := third.CreateReceiveTicket(ctx, []string{"huawei"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	secondPeer := &localHandoffPeer{target: third, bind: func(context.Context, string, []string) error { return nil }}
	second, err := middle.TransferAccount(ctx, first.TargetAccountID, destinationFor(secondTicket), secondPeer)
	if err != nil || second.Phase != "complete" || !second.SourceRetired || second.TargetAccountID == "" {
		t.Fatalf("second move phase=%s err=%v", second.Phase, err)
	}
	old, err := middle.GetHandoff(ctx, firstTicket.HandoffID)
	if err != nil || old.Role != "target" || old.Phase != "complete" || old.TargetAccountID != first.TargetAccountID {
		t.Fatal("second move did not preserve the original target receipt")
	}
	commit := HandoffCommit{OriginID: first.OriginID, SourceAccountID: "ca_source", SourceGeneration: first.SourceGeneration, TargetAccountID: first.TargetAccountID, RetirementID: first.RetirementID}
	if _, err = middle.FinalizeReceiveHandoff(ctx, firstTicket.HandoffID, firstTicket.Token, commit, func(context.Context, string, []string) error {
		t.Fatal("old finalize rebound groups after a subsequent move")
		return ErrAuthority
	}); err != nil {
		t.Fatal("original finalize was no longer idempotent")
	}
	for _, from := range []struct {
		runtime *Runtime
		id      string
	}{{source, "ca_source"}, {middle, first.TargetAccountID}} {
		account, err := from.runtime.Get(ctx, from.id)
		if err != nil || account.Enabled || account.State != "handoff_retired" {
			t.Fatal("a prior source was reactivated")
		}
		if err := from.runtime.SetEnabled(ctx, from.id, true); !errors.Is(err, ErrHandoff) {
			t.Fatal("a retired source could be enabled")
		}
	}
	to, err := third.Get(ctx, second.TargetAccountID)
	if err != nil || to.Enabled || to.State != "ready" {
		t.Fatal("third runtime did not receive a disabled ready account")
	}
	middleSecrets := middle.opts.Secrets.(*handoffTestSecrets)
	for _, store := range []*handoffTestSecrets{sourceSecrets, middleSecrets} {
		store.mu.Lock()
		remaining := len(store.values)
		store.mu.Unlock()
		if remaining != 0 {
			t.Fatal("a prior source retained credential material")
		}
	}
	thirdSecrets.mu.Lock()
	remaining := len(thirdSecrets.values)
	thirdSecrets.mu.Unlock()
	if remaining != 1 || sourceProtocol.refreshes.Load() != 0 || thirdProtocol.refreshes.Load() != 0 {
		t.Fatal("continuous handoff lost credentials or consumed a refresh token")
	}
	freshTicket, err := third.CreateReceiveTicket(ctx, []string{"huawei"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, from := range []struct {
		runtime *Runtime
		id      string
	}{{source, "ca_source"}, {middle, first.TargetAccountID}} {
		if _, err := from.runtime.TransferAccount(ctx, from.id, destinationFor(freshTicket), secondPeer); !errors.Is(err, ErrHandoff) {
			t.Fatal("retired source could start another handoff")
		}
	}
}

func TestHandoffCleanupFailureBlocksFinalizeAndRecoversSameID(t *testing.T) {
	source, target, secrets, p, ticket, peer := handoffTestPair(t)
	secrets.failDelete.Store(true)
	status, err := source.TransferAccount(context.Background(), "ca_source", destinationFor(ticket), peer)
	if !errors.Is(err, ErrHandoffCleanup) || !status.SourceRetired || status.Phase != "source_retired" || status.ErrorCode != "credential_cleanup_pending" || peer.finalizes != 0 {
		t.Fatal("cleanup failure reached target finalize")
	}
	received, _ := target.GetHandoff(context.Background(), ticket.HandoffID)
	if received.Phase != "received_pending" {
		t.Fatal("target did not remain pending")
	}
	secrets.failDelete.Store(false)
	status, err = source.TransferAccount(context.Background(), "ca_source", destinationFor(ticket), peer)
	if err != nil || status.Phase != "complete" || status.ErrorCode != "" || p.refreshes.Load() != 0 {
		t.Fatal("retired source cleanup did not recover without refresh")
	}
}

func TestHandoffGroupBindingFailureCannotRetireSource(t *testing.T) {
	source, target, _, _, ticket, peer := handoffTestPair(t)
	peer.bind = func(context.Context, string, []string) error { return ErrAuthority }
	status, err := source.TransferAccount(context.Background(), "ca_source", destinationFor(ticket), peer)
	if err == nil || status.SourceRetired || status.Phase != "sending" || peer.finalizes != 0 {
		t.Fatal("source retired without target group binding")
	}
	if err = source.SetEnabled(context.Background(), "ca_source", true); !errors.Is(err, ErrHandoff) {
		t.Fatal("paused source reenabled")
	}
	if _, err = source.AbortHandoff(context.Background(), ticket.HandoffID); !errors.Is(err, ErrHandoffUnknown) {
		t.Fatal("sending handoff could abort")
	}
	peer.bind = func(context.Context, string, []string) error { return nil }
	status, err = source.TransferAccount(context.Background(), "ca_source", destinationFor(ticket), peer)
	if err != nil || status.Phase != "complete" {
		t.Fatal("group repair did not resume same receipt")
	}
	accounts, _ := target.List(context.Background())
	if len(accounts) != 1 {
		t.Fatal("recovery duplicated target account")
	}
}

func TestHandoffPreparedReceiptRecoversAfterSourceSTSExpires(t *testing.T) {
	source, _, _, p, ticket, peer := handoffTestPair(t)
	authority := source.opts.Authority.(*fakeAuthority)
	blockRetire := true
	authority.failCommit = func(raw json.RawMessage) bool {
		var state runtimeState
		if json.Unmarshal(raw, &state) != nil {
			return true
		}
		h := state.Handoffs[ticket.HandoffID]
		return blockRetire && h != nil && h.SourceRetired
	}
	status, err := source.TransferAccount(context.Background(), "ca_source", destinationFor(ticket), peer)
	if err == nil || status.Phase != "sending" || status.SourceRetired {
		t.Fatal("fixture did not stop before source retirement")
	}
	blockRetire = false
	p.now = p.now.Add(2 * time.Hour)
	peer.target.opts.Now = func() time.Time { return p.now }
	ticket, err = peer.target.RotateReceiveTicket(context.Background(), ticket.HandoffID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	status, err = source.TransferAccount(context.Background(), "ca_source", destinationFor(ticket), peer)
	if err != nil || status.Phase != "complete" || p.refreshes.Load() != 0 {
		t.Fatal("prepared receipt could not recover after temporary credential expiry")
	}
}

func TestHandoffTargetSecretSaveSurvivesPublicationFailure(t *testing.T) {
	source, target, _, _, ticket, peer := handoffTestPair(t)
	authority := target.opts.Authority.(*fakeAuthority)
	blockPublication := true
	authority.failCommit = func(raw json.RawMessage) bool {
		var state runtimeState
		if json.Unmarshal(raw, &state) != nil {
			return true
		}
		h := state.Handoffs[ticket.HandoffID]
		return blockPublication && h != nil && h.Phase == "received_pending"
	}
	status, err := source.TransferAccount(context.Background(), "ca_source", destinationFor(ticket), peer)
	if err == nil || status.SourceRetired {
		t.Fatal("source retired before receiver publication")
	}
	state, err := target.view(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	receipt := state.Handoffs[ticket.HandoffID]
	if receipt.ReceiveRef == "" {
		t.Fatal("receiver reservation missing")
	}
	if _, err = target.opts.Secrets.Load(context.Background(), receipt.ReceiveRef); err != nil {
		t.Fatal("saved target record missing after metadata failure")
	}
	blockPublication = false
	status, err = source.TransferAccount(context.Background(), "ca_source", destinationFor(ticket), peer)
	if err != nil || status.Phase != "complete" {
		t.Fatal("saved target did not recover after metadata repair")
	}
	accounts, _ := target.List(context.Background())
	if len(accounts) != 1 {
		t.Fatal("target publication recovery duplicated identity")
	}
}

func TestHandoffDuplicateFinalizeDoesNotRewriteGroupsOrActivation(t *testing.T) {
	source, target, _, _, ticket, peer := handoffTestPair(t)
	binds := 0
	peer.bind = func(context.Context, string, []string) error { binds++; return nil }
	status, err := source.TransferAccount(context.Background(), "ca_source", destinationFor(ticket), peer)
	if err != nil {
		t.Fatal(err)
	}
	if err = target.SetEnabled(context.Background(), status.TargetAccountID, true); err != nil {
		t.Fatal(err)
	}
	before := binds
	commit := HandoffCommit{OriginID: status.OriginID, SourceAccountID: status.SourceAccountID, SourceGeneration: status.SourceGeneration, TargetAccountID: status.TargetAccountID, RetirementID: status.RetirementID}
	if _, err = target.FinalizeReceiveHandoff(context.Background(), ticket.HandoffID, ticket.Token, commit, func(context.Context, string, []string) error { t.Fatal("finalize rewrote ticket groups"); return nil }); err != nil {
		t.Fatal(err)
	}
	account, _ := target.Get(context.Background(), status.TargetAccountID)
	if !account.Enabled || binds != before {
		t.Fatal("duplicate finalize changed activated target")
	}
}

func TestHandoffTicketHashExpiryRotationAndVersionFence(t *testing.T) {
	r, a, _, p := newHandoffTestRuntime(t, "ticket-backend")
	ticket, err := r.CreateReceiveTicket(context.Background(), []string{"huawei"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := a.View(context.Background(), stateKey)
	if strings.Contains(string(raw), ticket.Token) {
		t.Fatal("receiver capability persisted in metadata")
	}
	var state runtimeState
	if json.Unmarshal(raw, &state) != nil || state.Version != 2 {
		t.Fatal("handoff did not promote metadata version")
	}
	state.Version = 1
	legacy, _ := json.Marshal(state)
	if _, err = r.decode(legacy); !errors.Is(err, ErrAuthority) {
		t.Fatal("v1 metadata carrying handoff state accepted")
	}
	p.now = p.now.Add(time.Minute)
	if _, err = r.PeerHandoffStatus(context.Background(), ticket.HandoffID, ticket.Token); !errors.Is(err, ErrHandoffTicket) {
		t.Fatal("expired receiver capability accepted")
	}
	rotated, err := r.RotateReceiveTicket(context.Background(), ticket.HandoffID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if rotated.Token == ticket.Token {
		t.Fatal("rotation reused token")
	}
	if _, err = r.PeerHandoffStatus(context.Background(), ticket.HandoffID, ticket.Token); !errors.Is(err, ErrHandoffTicket) {
		t.Fatal("old capability accepted after rotation")
	}
	if _, err = r.PeerHandoffStatus(context.Background(), ticket.HandoffID, rotated.Token); err != nil {
		t.Fatal(err)
	}
}

func TestHandoffFirstVersionCommitRequiresGlobalQuiet(t *testing.T) {
	for _, kind := range []string{"lease", "refresh", "install", "model", "rights-check", "rights-send"} {
		t.Run(kind, func(t *testing.T) {
			r, a, _, p := newHandoffTestRuntime(t, "quiet-"+kind)
			seedAccount(t, r, p, "ca_source", false)
			if err := r.update(context.Background(), func(s *runtimeState) error {
				v := s.Accounts["ca_source"]
				switch kind {
				case "lease":
					s.Leases["active"] = leaseRecord{ID: "active", AccountID: v.ID, ExpiresAt: p.now.Add(time.Minute)}
				case "refresh":
					v.Refresh = &refreshIntent{AttemptID: "refresh", Deadline: p.now.Add(-time.Minute), Phase: "pending"}
				case "install":
					v.InstallAttempt = "install"
					v.CredentialRef = credentialRef(v.ID, "install")
					v.InstallDeadline = p.now.Add(-time.Minute)
				case "model":
					v.ModelTask = &modelDiscoveryIntent{AttemptID: "model", Deadline: p.now.Add(time.Minute)}
				case "rights-check":
					v.EntitlementTask = &entitlementIntent{AttemptID: "check", Phase: "checking", Deadline: p.now.Add(time.Minute)}
				case "rights-send":
					v.EntitlementTask = &entitlementIntent{AttemptID: "send", Kind: "claim", CampaignID: 57, Phase: "sending", Deadline: p.now.Add(time.Minute)}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := r.CreateReceiveTicket(context.Background(), []string{"huawei"}, time.Minute); !errors.Is(err, ErrBusy) {
				t.Fatal("busy v1 state promoted")
			}
			raw, _ := a.View(context.Background(), stateKey)
			var s runtimeState
			_ = json.Unmarshal(raw, &s)
			if s.Version != 1 || len(s.Handoffs) != 0 {
				t.Fatal("failed quiet check wrote handoff state")
			}
		})
	}
}

func TestHandoffExpiredReadOnlyAttemptsAreFenced(t *testing.T) {
	r, _, _, p := newHandoffTestRuntime(t, "readonly-backend")
	seedAccount(t, r, p, "ca_source", false)
	if err := r.update(context.Background(), func(s *runtimeState) error {
		a := s.Accounts["ca_source"]
		a.ModelTask = &modelDiscoveryIntent{AttemptID: "old-model", Deadline: p.now.Add(-time.Second)}
		a.EntitlementTask = &entitlementIntent{AttemptID: "old-check", Phase: "checking", Deadline: p.now.Add(-time.Second)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateReceiveTicket(context.Background(), []string{"huawei"}, time.Minute); err != nil {
		t.Fatal(err)
	}
	s, _ := r.view(context.Background())
	if s.Accounts["ca_source"].ModelTask != nil || s.Accounts["ca_source"].EntitlementTask != nil {
		t.Fatal("expired read-only attempts were not fenced")
	}
}

func TestHTTPHandoffPeerRejectsRedirectsAndUnsafeDestinations(t *testing.T) {
	for _, url := range []string{"http://example.invalid", "https://user@example.invalid", "https://example.invalid?token=x", "https://example.invalid/path"} {
		if _, err := NewHTTPHandoffPeer(url, nil); err == nil {
			t.Fatal("unsafe peer URL accepted")
		}
	}
	var redirected atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected.Add(1) }))
	defer trap.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, trap.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	peer, err := NewHTTPHandoffPeer(origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = peer.Status(context.Background(), "cah_"+strings.Repeat("a", 40), "ht_"+strings.Repeat("b", 40)); err == nil || redirected.Load() != 0 {
		t.Fatal("peer followed redirect with capability")
	}
}

func TestHTTPHandoffPeerResponseBoundsAndCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(strings.Repeat(" ", 129<<10)))
	}))
	defer server.Close()
	peer, err := NewHTTPHandoffPeer(server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	id, token := "cah_"+strings.Repeat("a", 40), "ht_"+strings.Repeat("b", 40)
	if _, err = peer.Status(context.Background(), id, token); !errors.Is(err, ErrHandoffUnknown) {
		t.Fatal("oversized peer response accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = peer.Status(ctx, id, token); !errors.Is(err, ErrHandoffUnknown) {
		t.Fatal("cancelled peer request continued")
	}
}
