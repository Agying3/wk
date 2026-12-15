package server

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"

	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/promptguard"
	"workbuddy2api/internal/providers/codearts"
)

func TestCodeArtsPromptRechecksScopeImmediatelyBeforeSend(t *testing.T) {
	for _, change := range []string{"delete-group", "remove-membership"} {
		t.Run(change, func(t *testing.T) {
			var gs *groups.Store
			var id string
			var revoke sync.Once
			h, rt, protocol, accountID, store, _ := codeArtsAuthorizationHarness(t, func(context.Context) {
				revoke.Do(func() {
					var err error
					if change == "delete-group" {
						err = gs.Delete("huawei")
					} else {
						err = gs.SetAccountGroups(id, []string{"other"})
					}
					if err != nil {
						t.Fatal(err)
					}
				})
			})
			gs, id = store, accountID
			if err := gs.SetAccountGroups(id, []string{"huawei", "other"}); err != nil {
				t.Fatal(err)
			}
			protocol.chat = func(context.Context, codearts.ChatRequest) (io.ReadCloser, error) {
				return io.NopCloser(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")), nil
			}
			item := promptguard.Case{Model: "codearts/Native-Model", AccountScope: &promptguard.AccountScope{Kind: "group", Group: "huawei", Accounts: []string{id}}}
			session := h.promptSession(context.Background(), item)
			if session.Close == nil {
				t.Fatal("diagnostic fixture did not reserve an account")
			}
			defer session.Close()
			messages := []promptguard.Message{{Role: "user", Content: "synthetic diagnostic"}}
			result := session.Probe(context.Background(), messages, false)
			account, err := rt.Get(context.Background(), id)
			if err != nil || !account.Enabled || gs.AccountsInGroup("huawei")[id] {
				t.Fatal("fixture did not remove only diagnostic authorization")
			}
			if len(protocol.calls) != 0 || result.RequestAttempted == nil || *result.RequestAttempted || result.Outcome != "inconclusive" || result.Reason != "account_scope_changed" {
				t.Fatalf("revoked diagnostic scope sent a request: sends=%d result=%+v", len(protocol.calls), result)
			}
			if change == "delete-group" {
				if err := gs.Create("huawei"); err != nil {
					t.Fatal(err)
				}
			}
			if err := gs.SetAccountGroups(id, []string{"huawei", "other"}); err != nil {
				t.Fatal(err)
			}
			result = session.Probe(context.Background(), messages, false)
			if result.Outcome != "pass" || len(protocol.calls) != 1 || result.RequestAttempted == nil || !*result.RequestAttempted {
				t.Fatalf("rejected send did not preserve the diagnostic reservation: %+v", result)
			}
		})
	}
}
