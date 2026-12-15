package server

import (
	"encoding/json"
	"strings"
	"testing"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

func TestWorkBuddyResumeHTTPMembershipChoices(t *testing.T) {
	for _, choice := range []string{"absent", "same", "empty", "different"} {
		t.Run(choice, func(t *testing.T) {
			h, _ := testTransferHandler(t)
			for _, name := range []string{"a", "z"} {
				if err := h.cfg.Groups.Create(name); err != nil {
					t.Fatal(err)
				}
			}
			original := &auth.Auth{UID: "u1", AccessToken: "original"}
			if ok, err := h.cfg.Pool.AddPending(original, "imported; pending", []string{"z", "a"}); !ok || err != nil {
				t.Fatal(err)
			}
			var names []string
			switch choice {
			case "same":
				names = []string{"a", "z"}
			case "different":
				names = []string{"a"}
			}
			if choice != "absent" {
				if err := h.cfg.Groups.SetAccountGroups("u1", names); err != nil {
					t.Fatal(err)
				}
			}
			req := accountImportRequest{Credential: testTransferDoc().Accounts[0].Credential, UIDs: []string{"u1"}}
			preview := transferRequest(t, h, "/admin/accounts/import/preview", req)
			if preview.Code != 200 {
				t.Fatal(preview.Code, preview.Body.String())
			}
			conflict := choice == "empty" || choice == "different"
			if strings.Contains(preview.Body.String(), "account_groups_changed") != conflict {
				t.Fatal(preview.Body.String())
			}
			if err := json.Unmarshal(preview.Body.Bytes(), &req); err != nil {
				t.Fatal(err)
			}
			out := transferRequest(t, h, "/admin/accounts/import", req)
			st, _ := h.cfg.Pool.Status("u1")
			if out.Code != 200 || (len(st.PendingGroups) > 0) != conflict || !st.Disabled || h.cfg.Pool.AuthByUID("u1") != original {
				t.Fatalf("unsafe resume: %d %s pending=%v", out.Code, out.Body.String(), st.PendingGroups)
			}
			if conflict {
				got, exists, err := h.cfg.Groups.RegisteredMembership("u1")
				if err != nil || !exists || !groups.EqualMemberships(got, names) {
					t.Fatalf("administrator choice changed: %v %v %v", got, exists, err)
				}
			}
		})
	}
}

func TestRaccoonResumeHTTPMembershipChoices(t *testing.T) {
	for _, choice := range []string{"absent", "same", "empty", "different"} {
		t.Run(choice, func(t *testing.T) {
			rt := testRaccoon()
			gs, err := groups.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"a", "z"} {
				if err := gs.CreateWithRegion(name, groups.RegionCN); err != nil {
					t.Fatal(err)
				}
			}
			credential := fakeRaccoon("resume-choice")
			id, err := rt.ImportPending(t.Context(), credential, "saved", "", rr.Scheduling{Weight: 3}, nil, []string{"z", "a"})
			if err != nil {
				t.Fatal(err)
			}
			key := provider.GroupKey(provider.Raccoon, id)
			var names []string
			switch choice {
			case "same":
				names = []string{"a", "z"}
			case "different":
				names = []string{"a"}
			}
			if choice != "absent" {
				if err := gs.SetAccountGroups(key, names); err != nil {
					t.Fatal(err)
				}
			}
			h := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: rt, Groups: gs, RaccoonEnabled: true})
			raw, _ := json.Marshal(map[string]any{"accounts": []rc.Credential{credential}, "groups": []string{"a", "z"}})
			root := "/admin/providers/raccoon/accounts/"
			preview := codeArtsRequest(h, "POST", root+"import/preview", testAPIKey, string(raw))
			conflict := choice == "empty" || choice == "different"
			if preview.Code != 200 || strings.Contains(preview.Body.String(), "pending_groups_changed") != conflict {
				t.Fatal(preview.Code, preview.Body.String())
			}
			out := codeArtsRequest(h, "POST", root+"import", testAPIKey, string(raw))
			a, err := rt.Get(t.Context(), id)
			if out.Code != 200 || err != nil || (len(a.PendingGroups) > 0) != conflict || a.Enabled || a.Version != 1 || a.Scheduling.Weight != 3 {
				t.Fatalf("unsafe resume: %d %s error=%v", out.Code, out.Body.String(), err)
			}
			if conflict {
				got, exists, err := gs.RegisteredMembership(key)
				if err != nil || !exists || !groups.EqualMemberships(got, names) {
					t.Fatalf("administrator choice changed: %v %v %v", got, exists, err)
				}
			}
		})
	}
}

func TestManualEmptyGroupsCompletesWorkBuddyPending(t *testing.T) {
	h, _ := testTransferHandler(t)
	if ok, err := h.cfg.Pool.AddPending(&auth.Auth{UID: "pending"}, "imported; pending", []string{"default"}); !ok || err != nil {
		t.Fatal(err)
	}
	w := codeArtsRequest(h, "PUT", "/admin/accounts/pending/groups", "admin-key", `{"groups":[]}`)
	st, _ := h.cfg.Pool.Status("pending")
	names, exists, err := h.cfg.Groups.RegisteredMembership("pending")
	if w.Code != 200 || err != nil || !exists || len(names) != 0 || len(st.PendingGroups) != 0 || !st.Disabled {
		t.Fatalf("manual empty assignment failed: %d %s pending=%v groups=%v exists=%v error=%v", w.Code, w.Body.String(), st.PendingGroups, names, exists, err)
	}
}

func TestWorkBuddyPendingPreviewWithoutGroupStore(t *testing.T) {
	h, _ := testTransferHandler(t)
	h.cfg.Groups = nil
	if ok, err := h.cfg.Pool.AddPending(&auth.Auth{UID: "u1"}, "imported; pending", []string{"default"}); !ok || err != nil {
		t.Fatal(err)
	}
	req := accountImportRequest{Credential: testTransferDoc().Accounts[0].Credential, UIDs: []string{"u1"}}
	w := transferRequest(t, h, "/admin/accounts/import/preview", req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "group_store_unavailable") {
		t.Fatal(w.Code, w.Body.String())
	}
	st, _ := h.cfg.Pool.Status("u1")
	if !st.Disabled || len(st.PendingGroups) != 1 {
		t.Fatal("preview changed pending account")
	}
}
