package server

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
	rr "workbuddy2api/internal/raccoonruntime"
)

type alignmentEditAuthority struct {
	rr.Authority
	inspect func(json.RawMessage) error
}

func (a alignmentEditAuthority) Update(ctx context.Context, key string, fn func(json.RawMessage) (json.RawMessage, error)) error {
	return a.Authority.Update(ctx, key, func(raw json.RawMessage) (json.RawMessage, error) {
		next, err := fn(raw)
		if err == nil && a.inspect != nil {
			err = a.inspect(next)
		}
		return next, err
	})
}

func TestAlignmentRaccoonCompoundPatchValidatesAndDisablesFirst(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	gs, err := groups.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = gs.Create("target"); err != nil {
		t.Fatal(err)
	}
	key := provider.GroupKey(provider.Raccoon, id)
	if err = gs.ChangeAccountGroups(key, provider.Raccoon, groups.RegionCN, []string{"default"}, "replace"); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: rt, RaccoonEnabled: true, Groups: gs})
	path := "/admin/accounts/raccoon/" + id
	for _, body := range []string{
		`{"enabled":false,"groups":["missing"]}`,
		`{"enabled":false,"groups":["target"],"label":"` + strings.Repeat("x", 201) + `"}`,
		`{"enabled":false,"groups":["target"],"label":"new","label_revision":"stale"}`,
	} {
		w := codeArtsRequest(h, "PATCH", path, testAPIKey, body)
		a, _ := rt.Get(t.Context(), id)
		if w.Code < 400 || !a.Enabled || !slices.Equal(gs.RegisteredGroups(key), []string{"default"}) {
			t.Fatalf("invalid request mutated state: %d %s", w.Code, w.Body.String())
		}
	}
	observedDisable, observedLabel := false, false
	rt.Authority = alignmentEditAuthority{Authority: rt.Authority, inspect: func(raw json.RawMessage) error {
		var state struct{ Accounts map[string]*rr.Account }
		if err := json.Unmarshal(raw, &state); err != nil {
			return err
		}
		a := state.Accounts[id]
		if a.Label == "fail-label" {
			observedLabel = true
			if a.Enabled || !slices.Equal(gs.RegisteredGroups(key), []string{"target"}) {
				t.Error("group or label became visible before disable")
			}
			return errors.New("injected label persistence failure")
		}
		if !a.Enabled {
			observedDisable = true
			if !slices.Equal(gs.RegisteredGroups(key), []string{"default"}) {
				t.Error("groups changed before account was disabled")
			}
		}
		return nil
	}}
	w := codeArtsRequest(h, "PATCH", path, testAPIKey, `{"enabled":false,"groups":["target"],"label":"fail-label"}`)
	a, _ := rt.Get(t.Context(), id)
	if w.Code < 500 || !observedDisable || !observedLabel || a.Enabled || a.Label == "fail-label" || !slices.Equal(gs.RegisteredGroups(key), []string{"target"}) {
		t.Fatalf("unsafe partial result: %d %s", w.Code, w.Body.String())
	}
	var receipt struct {
		Completed []string `json:"completed_actions"`
		Failed    string   `json:"failed_action"`
		Partial   bool     `json:"partial"`
	}
	if json.Unmarshal(w.Body.Bytes(), &receipt) != nil || !slices.Equal(receipt.Completed, []string{"disable", "groups"}) || receipt.Failed != "label" || !receipt.Partial {
		t.Fatalf("missing partial receipt: %s", w.Body.String())
	}
}

func TestAlignmentRaccoonLabelRevisionIndependentAndCompatible(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	h := newTestHandler(t, Config{APIKey: testAPIKey, Raccoon: rt, RaccoonEnabled: true})
	path := "/admin/accounts/raccoon/" + id
	a, _ := rt.Get(t.Context(), id)
	initialLabel, policyRevision := a.LabelRevision(), a.PolicyRevision()
	patch := func(label, revision string) int {
		body, _ := json.Marshal(map[string]string{"label": label, "label_revision": revision})
		return codeArtsRequest(h, "PATCH", path, testAPIKey, string(body)).Code
	}
	if patch("first", initialLabel) != 200 || patch("stale", initialLabel) != 409 {
		t.Fatal("stale editor overwrote label")
	}
	a, _ = rt.Get(t.Context(), id)
	if a.Label != "first" || a.PolicyRevision() != policyRevision {
		t.Fatal("label edit changed policy")
	}
	if patch("review", a.LabelRevision()) != 200 || patch("ABA stale", initialLabel) != 409 {
		t.Fatal("label generation allowed ABA overwrite")
	}
	a, _ = rt.Get(t.Context(), id)
	labelRevision := a.LabelRevision()
	if err := rt.SetScheduling(t.Context(), id, rr.Scheduling{Weight: 2}, policyRevision); err != nil {
		t.Fatal(err)
	}
	if patch("after policy", labelRevision) != 200 {
		t.Fatal("unrelated scheduling invalidated label editor")
	}
	if patch("legacy", "") != 200 {
		t.Fatal("legacy client rejected")
	}
	if patch("ABA", labelRevision) != 409 {
		t.Fatal("stale revision accepted")
	}
	listed := codeArtsRequest(h, "GET", path, testAPIKey, "")
	if listed.Code != 200 || !strings.Contains(listed.Body.String(), `"label_revision"`) {
		t.Fatalf("revision absent: %d", listed.Code)
	}
}

func TestAlignmentRaccoonDisabledOrigins(t *testing.T) {
	rt := testRaccoon()
	id, err := rt.Import(t.Context(), fakeRaccoon("origin"), "new", "")
	if err != nil {
		t.Fatal(err)
	}
	a, _ := rt.Get(t.Context(), id)
	if a.Enabled || a.DisabledReason != "import_pending" || a.DisabledAt == 0 {
		t.Fatal("missing import origin")
	}
	if err = rt.Control(t.Context(), id, "enable", ""); err != nil {
		t.Fatal(err)
	}
	a, _ = rt.Get(t.Context(), id)
	if a.DisabledReason != "" || a.DisabledAt != 0 {
		t.Fatal("enabled account retains disable marker")
	}
	if err = rt.Control(t.Context(), id, "disable", ""); err != nil {
		t.Fatal(err)
	}
	a, _ = rt.Get(t.Context(), id)
	if a.DisabledReason != "manual" || a.DisabledAt == 0 {
		t.Fatal("missing manual origin")
	}
	metadataID, _, _ := fakeRaccoon("metadata-origin").Identity(time.Now())
	if err = rt.StageMetadata(t.Context(), metadataID, "metadata"); err != nil {
		t.Fatal(err)
	}
	a, _ = rt.Get(t.Context(), metadataID)
	if a.DisabledReason != "import_pending" || a.DisabledAt == 0 {
		t.Fatal("missing metadata import origin")
	}
}

func TestAlignmentWorkBuddyEnablePendingErrors(t *testing.T) {
	h, _ := testTransferHandler(t)
	if ok, err := h.cfg.Pool.AddPending(&auth.Auth{UID: "pending"}, "imported; pending", []string{"default"}); !ok || err != nil {
		t.Fatal(err)
	}
	h.cfg.Pool.Add(&auth.Auth{UID: "deleting"})
	if a, busy, err := h.cfg.Pool.BeginDelete("deleting"); a == nil || busy || err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		id, code string
		status   int
	}{{"pending", "group_required", 409}, {"deleting", "deletion_pending", 409}, {"absent", "account_not_found", 404}} {
		for _, path := range []string{"/admin/accounts/workbuddy/" + tt.id, "/admin/account/" + tt.id + "/enable"} {
			method, body := "PATCH", `{"enabled":true}`
			if strings.HasSuffix(path, "/enable") {
				method, body = "POST", ""
			}
			w := codeArtsRequest(h, method, path, "admin-key", body)
			if w.Code != tt.status || !strings.Contains(w.Body.String(), tt.code) {
				t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
			}
		}
		for _, field := range []string{`"uids":["` + tt.id + `"]`, `"accounts":[{"provider":"workbuddy","account_id":"` + tt.id + `"}]`} {
			w := codeArtsRequest(h, "POST", "/admin/accounts/batch", "admin-key", `{"action":"enable",`+field+`}`)
			if w.Code != 200 || !strings.Contains(w.Body.String(), tt.code) {
				t.Fatalf("batch %s: %d %s", tt.id, w.Code, w.Body.String())
			}
		}
	}
}
