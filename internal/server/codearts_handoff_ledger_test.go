package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/codeartsruntime"
)

func handoffHTTPReviewBundle(t *testing.T) codeartsruntime.HandoffBundle {
	t.Helper()
	protocol := &handoffServerProtocol{}
	credential, err := protocol.CompleteOAuth(context.Background(), nil, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	subject, err := protocol.VerifySubject(context.Background(), credential)
	if err != nil {
		t.Fatal(err)
	}
	return codeartsruntime.HandoffBundle{
		OriginID: strings.Repeat("a", 64), SourceAccountID: "ca_http_ledger_source", SourceGeneration: 1,
		Subject: subject, Credential: credential, Label: "HTTP ledger fixture", ManualModels: []string{"Native-Model"},
		RewardLedgerVersion: 1,
		RewardLedger:        &codeartsruntime.HandoffRewardLedger{Tasks: map[string]codeartsruntime.HandoffRewardTask{}},
	}
}

func TestCodeArtsHandoffHTTPCarriesMaximumRewardLedger(t *testing.T) {
	ctx := context.Background()
	authority := &codeArtsTestAuthority{}
	target, runtime, _, _ := newHandoffServerWithAuthority(t, "http-large-ledger", false, authority)
	ticket, err := runtime.CreateReceiveTicket(ctx, []string{"huawei"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	bundle := handoffHTTPReviewBundle(t)
	for campaign := int64(1); campaign <= 1000; campaign++ {
		task := codeartsruntime.HandoffRewardTask{Kind: "claim", CampaignID: campaign, Status: "unknown", UpdatedAt: time.Now().UTC(), NextClaimNotBefore: time.Now().UTC().Add(24 * time.Hour)}
		bundle.RewardLedger.Tasks[fmt.Sprintf("claim/%d", campaign)] = task
	}
	raw, err := json.Marshal(bundle)
	if err != nil || len(raw) <= 128<<10 || len(raw) > codeartsruntime.MaxHandoffReceiveBytes {
		t.Fatalf("maximum-ledger fixture size outside its intended bounds: bytes=%d err=%v", len(raw), err)
	}
	remote := httptest.NewServer(target)
	defer remote.Close()
	peer, err := codeartsruntime.NewHTTPHandoffPeer(remote.URL, remote.Client())
	if err != nil {
		t.Fatal(err)
	}
	status, err := peer.Receive(ctx, ticket.HandoffID, ticket.Token, bundle)
	if err != nil || status.Phase != "received_pending" || status.RewardLedgerVersion != 1 {
		t.Fatalf("maximum ledger could not traverse the real HTTP adapter: phase=%s err=%v", status.Phase, err)
	}
	state, err := runtime.Entitlements(ctx, status.TargetAccountID)
	if err != nil || len(state.Tasks) != 1000 || state.Settings.Enabled || state.Settings.AutoClaim || state.Tasks["claim/1"].Status != "unknown" {
		t.Fatalf("receiver lost reward guards or enabled automation: tasks=%d err=%v", len(state.Tasks), err)
	}
	authority.mu.Lock()
	stored := string(authority.raw)
	authority.mu.Unlock()
	for _, marker := range []string{"handoff-test-secret", "handoff-test-security", "handoff-test-refresh", "handoff-test-private-key"} {
		if strings.Contains(stored, marker) {
			t.Fatal("credential material entered authority metadata")
		}
	}
}

func TestCodeArtsHandoffHTTPRejectsUnknownLedgerFields(t *testing.T) {
	ctx := context.Background()
	target, runtime, _, _ := newHandoffServer(t, "http-strict-ledger", false)
	ticket, err := runtime.CreateReceiveTicket(ctx, []string{"huawei"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	bundle := handoffHTTPReviewBundle(t)
	raw, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	document["reward_ledger"] = map[string]any{"tasks": map[string]any{"claim/57": map[string]any{
		"kind": "claim", "campaign_id": 57, "status": "unknown", "updated_at": time.Now().UTC(), "raw_response": "forbidden-free-text",
	}}}
	raw, err = json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	w := handoffServerRequest(target, "POST", "/admin/providers/codearts/handoffs/"+ticket.HandoffID+"/receive", ticket.Token, string(raw))
	if w.Code != 400 {
		t.Fatalf("unknown nested ledger field accepted: HTTP=%d", w.Code)
	}
	accounts, err := runtime.List(ctx)
	if err != nil || len(accounts) != 0 {
		t.Fatal("invalid ledger allocated an account", err)
	}
	status, err := runtime.PeerHandoffStatus(ctx, ticket.HandoffID, ticket.Token)
	if err != nil || status.Phase != "waiting" {
		t.Fatal("invalid body consumed its receive ticket", err)
	}
}
