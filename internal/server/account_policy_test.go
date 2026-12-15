package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

func TestWorkBuddyManagementPolicy(t *testing.T) {
	h, _ := testTransferHandler(t)
	p := h.cfg.Pool
	p.Add(&auth.Auth{UID: "w", Nickname: "original", RefreshToken: "synthetic"})
	st, _ := p.Status("w")
	body := func(model string) string {
		b, _ := json.Marshal(map[string]any{"weight": 2, "policy_revision": st.PolicyRevision, "reserve_credits": nil, "disabled_models": []string{model}})
		return string(b)
	}
	put := func(model string) int {
		return codeArtsRequest(h, "PUT", "/admin/providers/workbuddy/accounts/w/scheduling", "admin-key", body(model)).Code
	}
	if got := put("raccoon/foreign"); got != 400 {
		t.Fatalf("foreign policy %d", got)
	}
	if got := put("kimi-k3-1"); got != 200 {
		t.Fatalf("save %d", got)
	}
	if got := put("glm-5.2"); got != 409 {
		t.Fatalf("stale policy %d", got)
	}
	st, _ = p.Status("w")
	if !slices.Contains(st.Scheduling.DisabledModels, upstream.NormalizeModelID("kimi-k3-1")) || p.PickByUIDForModel("w", upstream.NormalizeModelID("kimi-k3-1")) != nil {
		t.Fatal("alias bypass")
	}
	b, _ := json.Marshal(map[string]string{"label": "custom", "policy_revision": st.PolicyRevision})
	result := codeArtsRequest(h, "PATCH", "/admin/accounts/workbuddy/w", "admin-key", string(b))
	if result.Code != 200 {
		t.Fatalf("label %d", result.Code)
	}
	p.Disable("w", "12153 session dead")
	st, _ = p.Status("w")
	if st.Nickname != "original" || st.Label != "custom" || workBuddyDisabledReason(st) != "session_expired" || slices.Contains(workBuddyActions(st), "keepalive") {
		t.Fatal("projection or capability mismatch")
	}
	if workBuddyDisabledReason(pool.Status{Disabled: true, Reason: "legacy detail"}) != "disabled_unknown" {
		t.Fatal("unknown origin inferred")
	}
}

func TestWorkBuddyPreviewAndGroupResume(t *testing.T) {
	h, _ := testTransferHandler(t)
	raw := testTransferDoc().Accounts[0].Credential
	req := accountImportRequest{Credential: raw, UIDs: []string{"u1"}}
	preview := func() {
		out := transferRequest(t, h, "/admin/accounts/import/preview", req)
		var response accountImportRequest
		if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &response) != nil || response.PreviewID == "" {
			t.Fatalf("preview %d", out.Code)
		}
		req.PreviewID = response.PreviewID
	}
	preview()
	original := &auth.Auth{UID: "u1", Nickname: "stored", AccessToken: "original"}
	if ok, err := h.cfg.Pool.AddPending(original, "imported; pending", []string{"default"}); !ok || err != nil {
		t.Fatal(err)
	}
	if out := transferRequest(t, h, "/admin/accounts/import", req); out.Code != 409 {
		t.Fatalf("stale preview %d", out.Code)
	}
	preview()
	out := transferRequest(t, h, "/admin/accounts/import", req)
	st, _ := h.cfg.Pool.Status("u1")
	if out.Code != 200 || !strings.Contains(out.Body.String(), `"success":1`) || !st.Disabled || len(st.PendingGroups) != 0 || h.cfg.Pool.AuthByUID("u1") != original || !slices.Equal(h.cfg.Groups.RegisteredGroups("u1"), []string{"default"}) {
		t.Fatalf("resume %d pending=%v", out.Code, st.PendingGroups)
	}
}

func TestWorkBuddyDeletionRetry(t *testing.T) {
	h, _ := testTransferHandler(t)
	path := filepath.Join(h.cfg.AuthDir, "workbuddy-w.json")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	block := filepath.Join(path, "block")
	if err := os.WriteFile(block, []byte("stub"), 0600); err != nil {
		t.Fatal(err)
	}
	h.cfg.Pool.Add(&auth.Auth{UID: "w", FilePath: path})
	remove := func() int { return codeArtsRequest(h, "DELETE", "/admin/accounts/workbuddy/w", "admin-key", "").Code }
	if code := remove(); code < 500 {
		t.Fatalf("cleanup should fail: %d", code)
	}
	st, ok := h.cfg.Pool.Status("w")
	if !ok || !st.Deleting || !st.Disabled || h.cfg.Pool.Enable("w") {
		t.Fatal("unrecoverable or active after failure")
	}
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	if code := remove(); code != 200 || h.cfg.Pool.AuthByUID("w") != nil {
		t.Fatalf("retry %d", code)
	}
}

func TestWorkBuddyRechecksGrantAfterReservation(t *testing.T) {
	h, _ := testTransferHandler(t)
	a := &auth.Auth{UID: "w"}
	h.cfg.Pool.Add(a)
	key, err := h.cfg.Groups.CreateKey("synthetic", "default")
	if err != nil {
		t.Fatal(err)
	}
	if err = h.cfg.Groups.SetAccountGroups("w", []string{"default"}); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r.Header.Set("Authorization", "Bearer "+key.Key)
	initial, ok := h.resolveScope(r)
	if !ok {
		t.Fatal("cannot resolve")
	}
	r = r.WithContext(context.WithValue(r.Context(), scopeKey{}, initial))
	if !h.cfg.Pool.Acquire("w") {
		t.Fatal("reserve")
	}
	defer h.cfg.Pool.Release("w")
	if !h.canDispatchWorkBuddy(r, a, "m") {
		t.Fatal("valid grant refused")
	}
	if err = h.cfg.Groups.SetAccountGroups("w", []string{}); err != nil {
		t.Fatal(err)
	}
	if h.canDispatchWorkBuddy(r, a, "m") {
		t.Fatal("empty grant widened")
	}
	if err = h.cfg.Groups.SetAccountGroups("w", []string{"default"}); err != nil {
		t.Fatal(err)
	}
	if err = h.cfg.Groups.DeleteKey(key.ID); err != nil {
		t.Fatal(err)
	}
	if h.canDispatchWorkBuddy(r, a, "m") {
		t.Fatal("deleted key accepted")
	}
}

func TestWorkBuddyUncertainDeliveryStopsRotation(t *testing.T) {
	a := func(id string) *auth.Auth {
		return &auth.Auth{UID: id, AccessToken: "synthetic", ExpiresAt: 9999999999}
	}
	p := testPoolWith(a("one"), a("two"))
	var calls atomic.Int32
	u := &upstream.Client{ChatBaseCN: "https://fake.example", ChatBaseGlobal: "https://fake.example", HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) { calls.Add(1); return nil, errors.New("response lost") })}}
	h := newTestHandler(t, Config{Upstream: u, Pool: p, MaxRotate: 3})
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"test"}]}`))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if calls.Load() != 1 || w.Code != 503 || !strings.Contains(w.Body.String(), "upstream_result_unknown") {
		t.Fatalf("calls=%d status=%d", calls.Load(), w.Code)
	}
	unknown := 0
	for _, st := range p.List() {
		unknown += st.UnknownCharges
		if st.InFlight != 0 || st.ErrTotal != 0 {
			t.Fatal("lease leak or penalty")
		}
	}
	if unknown != 1 {
		t.Fatal("charge not flagged")
	}
}

func TestWorkBuddyReauthorizePreviewIdentityAndCommit(t *testing.T) {
	const path = "/admin/providers/workbuddy/accounts/reauthorize"
	for _, scenario := range []string{"ok", "other", "missing", "mismatched_refresh", "stale", "concurrent", "busy", "disk"} {
		t.Run(scenario, func(t *testing.T) {
			h, _ := testTransferHandler(t)
			original := json.RawMessage(`{"uid":"u1","nickname":"kept","accessToken":"before","refreshToken":"before-rt","enterpriseId":"e","expiresAt":1999999940,"extra":"extension"}`)
			imported := transferRequest(t, h, "/admin/accounts/import", accountImportRequest{Credential: original, UIDs: []string{"u1"}})
			a := h.cfg.Pool.AuthByUID("u1")
			if a == nil || imported.Code != 200 {
				t.Fatalf("fixture %d", imported.Code)
			}
			before := a.Snapshot()
			var calls atomic.Int32
			h.cfg.Upstream = newFakeUpstream(t, func(header string) (int, string, bool) {
				n := calls.Add(1)
				if n == 1 {
					if header != "Bearer after" {
						t.Error("wrong staged credential")
					}
					if scenario != "other" && scenario != "missing" {
						return 200, `{"code":0,"data":{"uid":"u1","enterpriseId":"e"}}`, false
					}
				} else if n == 2 {
					return 200, `{"code":0,"data":{"accessToken":"verified","refreshToken":"verified-rt","expiresIn":3600}}`, false
				} else if header != "Bearer verified" {
					t.Error("did not recheck rotated credential")
				}
				switch scenario {
				case "mismatched_refresh":
					return 200, `{"code":0,"data":{"uid":"different","enterpriseId":"e"}}`, false
				case "other":
					return 200, `{"code":0,"data":{"uid":"u1","enterpriseId":"other"}}`, false
				case "missing":
					return 200, `{"code":0,"data":{}}`, false
				case "concurrent":
					a.ApplyRefresh("newer", "newer-rt", "", 2000000001)
				case "busy":
					if !h.cfg.Pool.Acquire("u1") {
						t.Error("reserve")
					}
					t.Cleanup(func() { h.cfg.Pool.Release("u1") })
				case "disk":
					raw, err := os.ReadFile(before.FilePath)
					if err != nil {
						t.Fatal(err)
					}
					if err = os.WriteFile(before.FilePath, []byte(strings.ReplaceAll(string(raw), "before", "external")), 0600); err != nil {
						t.Fatal(err)
					}
				}
				return 200, `{"code":0,"data":{"uid":"u1","enterpriseId":"e"}}`, false
			})
			req := accountImportRequest{Credential: json.RawMessage(`{"uid":"u1","nickname":"ignored","accessToken":"after","refreshToken":"after-rt","enterpriseId":"e","expiresAt":2000000000}`), UIDs: []string{"u1"}}
			preview := transferRequest(t, h, path+"/preview", req)
			var receipt accountImportRequest
			if preview.Code != 200 || json.Unmarshal(preview.Body.Bytes(), &receipt) != nil || receipt.PreviewID == "" || calls.Load() != 0 || strings.Contains(preview.Body.String(), "after-rt") {
				t.Fatalf("local preview %d", preview.Code)
			}
			if res := transferRequest(t, h, path, req); res.Code != 409 || calls.Load() != 0 {
				t.Fatal("missing confirmation accepted")
			}
			req.PreviewID = receipt.PreviewID
			if scenario == "stale" {
				a.ApplyRefresh("newer", "newer-rt", "", 2000000001)
			}
			result := transferRequest(t, h, path, req)
			if scenario == "stale" {
				if result.Code != 409 || calls.Load() != 0 {
					t.Fatal("stale confirmation accepted")
				}
				return
			}
			expected := int32(3)
			if scenario == "other" || scenario == "missing" {
				expected = 1
			}
			if calls.Load() != expected || result.Code != 200 || strings.Contains(result.Body.String(), "after-rt") {
				t.Fatalf("response %d calls %d", result.Code, calls.Load())
			}
			raw, err := os.ReadFile(before.FilePath)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := auth.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "ok" {
				c := a.Snapshot()
				if !strings.Contains(result.Body.String(), `"success":1`) || c.AccessToken != "verified" || saved.RefreshToken != "verified-rt" || c.Nickname != "kept" || c.DeviceID != before.DeviceID || !h.cfg.Pool.IsDisabled("u1") || !strings.Contains(string(raw), "extension") {
					t.Fatal("replacement or metadata preservation failed")
				}
				if again := transferRequest(t, h, path, req); again.Code != 409 || calls.Load() != 3 {
					t.Fatal("replayed receipt")
				}
			} else if !strings.Contains(result.Body.String(), `"success":0`) || saved.AccessToken == "verified" || a.Snapshot().AccessToken == "verified" {
				t.Fatal("invalid replacement committed")
			}
		})
	}
}

func TestWorkBuddyFailedStreamSettlement(t *testing.T) {
	for _, known := range []bool{true, false} {
		s := newChatStatWithOptions(time.Now(), map[string]any{"model": "m"}, true, nil, nil, CreditPolicy{InputPer1K: 1}, false, "/v1/chat/completions")
		s.uid = "w"
		s.chargePossible = true
		s.status = 502
		s.inputTokens = 1000
		if known {
			s.creditSource = "upstream"
			s.creditsConsumed = 2.5
		}
		count := 0
		s.chargeHook = func(_ string, amount float64, ok bool) {
			if count != 0 || ok != known || known && amount != 2.5 {
				t.Error("incorrect partial settlement")
			}
			count++
		}
		s.releaseChargeLease = func() {
			if count != 1 {
				t.Error("released before settlement")
			}
			count++
		}
		s.done()
		s.done()
		if count != 2 {
			t.Fatal("duplicate or skipped settlement")
		}
	}
}

func TestRaccoonInterruptedSettlement(t *testing.T) {
	rt, id, _ := raccoonRegressionFixture(t)
	ctx := t.Context()
	for _, known := range []bool{true, false} {
		lease, err := rt.Acquire(ctx, "paid", "interrupted", map[string]bool{id: true})
		if err != nil {
			t.Fatal(err)
		}
		if err = lease.SettleDispatched(nil, true, 2, known); err != nil {
			t.Fatal(err)
		}
		if err = lease.SettleDispatched(nil, true, 2, known); err != nil {
			t.Fatal(err)
		}
	}
	a, err := rt.Get(ctx, id)
	if err != nil || a.Spent != 2 || a.UnknownCharges != 1 || a.Success != 0 || a.InFlight() != 0 {
		t.Fatal("invalid interrupted settlement")
	}
}

func TestWorkBuddyLegacyGroupCompletion(t *testing.T) {
	for _, batch := range []bool{true, false} {
		h, _ := testTransferHandler(t)
		if ok, err := h.cfg.Pool.AddPending(&auth.Auth{UID: "pending"}, "imported; pending", []string{"default"}); !ok || err != nil {
			t.Fatal(err)
		}
		if batch {
			w := transferRequest(t, h, "/admin/accounts/batch", accountBatchRequest{UIDs: []string{"pending"}, Groups: []string{"default"}, Mode: "replace", Action: "groups"})
			if w.Code != 200 {
				t.Fatal(w.Code)
			}
		} else {
			w := codeArtsRequest(h, "PUT", "/admin/accounts/pending/groups", "admin-key", `{"groups":["default"]}`)
			if w.Code != 200 {
				t.Fatal(w.Code)
			}
		}
		st, _ := h.cfg.Pool.Status("pending")
		if !st.Disabled || len(st.PendingGroups) > 0 || !h.cfg.Pool.Enable("pending") {
			t.Fatal("legacy assignment did not finish pending groups")
		}
	}
}
