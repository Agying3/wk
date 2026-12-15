package server

import (
	"context"
	"io"
	"strings"
	"testing"
	"workbuddy2api/internal/promptguard"
	"workbuddy2api/internal/providers/codearts"
)

func TestCodeArtsPromptPinsAccountAndRechecksGroup(t *testing.T) {
	h, rt, p, id, gs := codeArtsHarness(t)
	item := promptguard.Case{ID: "fixture", Model: "codearts/Native-Model", AccountScope: &promptguard.AccountScope{Kind: "group", Group: "huawei", Accounts: []string{id}}}
	p.chat = func(context.Context, codearts.ChatRequest) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")), nil
	}
	session := h.promptSession(context.Background(), item)
	if session.Close == nil {
		t.Fatalf("no session: %+v", session.Selection)
	}
	defer session.Close()
	if session.Selection.UID != id {
		t.Fatal("wrong selected account")
	}
	for i := 0; i < 3; i++ {
		result := session.Probe(context.Background(), []promptguard.Message{{Role: "system", Content: "fixture"}}, false)
		if result.Outcome != "pass" || result.RequestAttempted == nil || !*result.RequestAttempted {
			t.Fatalf("probe: %+v", result)
		}
	}
	if len(p.calls) != 3 {
		t.Fatal("unexpected diagnostic count")
	}
	if _, err := rt.PickLease(context.Background(), "Native-Model", nil); err == nil {
		t.Fatal("diagnostic lost exclusive job reservation")
	}
	if err := gs.SetAccountGroups(id, []string{}); err != nil {
		t.Fatal(err)
	}
	result := session.Probe(context.Background(), nil, false)
	if result.Reason != "account_scope_changed" || *result.RequestAttempted || len(p.calls) != 3 {
		t.Fatal("scope revoked but request attempted")
	}
	session.Close()
	l, err := rt.PickLease(context.Background(), "Native-Model", nil)
	if err != nil {
		t.Fatal(err)
	}
	l.Release(context.Background())
}
func TestCodeArtsPromptUnknownFailureNeverUsesTencentBlockingCode(t *testing.T) {
	h, _, p, _, _ := codeArtsHarness(t)
	p.chat = func(context.Context, codearts.ChatRequest) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("data: {\"code\":11128,\"message\":\"synthetic\"}\n\ndata: [DONE]\n\n")), nil
	}
	session := h.promptSession(context.Background(), promptguard.Case{Model: "codearts/Native-Model", AccountScope: &promptguard.AccountScope{Kind: "all"}})
	if session.Close == nil {
		t.Fatal("session unavailable")
	}
	defer session.Close()
	if result := session.Probe(context.Background(), nil, false); result.Outcome != "inconclusive" {
		t.Fatalf("unknown Huawei error misclassified: %+v", result)
	}
}
