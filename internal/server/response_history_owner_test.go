package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/responsehistory"
	"workbuddy2api/internal/session"
)

func (h *Handler) testHistoryOwner() string {
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	r = r.WithContext(context.WithValue(r.Context(), scopeKey{}, requestScope{kind: "admin", adminKey: true}))
	return h.responseHistoryOwner(r)
}

func historyOwnerForKey(t *testing.T, h *Handler, key string) string {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	r.Header.Set("Authorization", "Bearer "+key)
	s, ok := h.resolveScope(r)
	if !ok {
		t.Fatal("synthetic key did not authenticate")
	}
	r = r.WithContext(context.WithValue(r.Context(), scopeKey{}, s))
	return h.responseHistoryOwner(r)
}

func historyOwnerRequest(h http.Handler, method, path, key, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// Keep the metadata endpoint's existing visibility: an observable ID is never
// authorization to read its transcript. All credentials and bodies are fixtures.
func TestResponseHistoryOwnerHTTPIsolation(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			h, keyA, keyB := newGroupTestHandler(t)
			const canary = "synthetic-history-owner-canary"
			calls := 0
			up := newFakeUpstream(t, func(string) (int, string, bool) {
				calls++
				return 200, strings.ReplaceAll(sseOK, "chatcmpl-1", fmt.Sprintf("owner-%d", calls)), true
			})
			base := up.HTTP.Transport
			up.HTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				if r.Header.Get("Authorization") == "Bearer t2" && strings.Contains(string(body), canary) {
					t.Error("foreign transcript reached the other group's synthetic account")
				}
				r.Body = io.NopCloser(strings.NewReader(string(body)))
				return base.RoundTrip(r)
			})
			h.cfg.Upstream, h.cfg.RequestLogStore = up, &captureRequestLogStore{}
			if a, b := h.allowSet(requestScope{kind: "group", group: "vip"}), h.allowSet(requestScope{kind: "group", group: "default"}); !a["u1"] || a["u2"] || !b["u2"] || b["u1"] {
				t.Fatal("fixture account groups overlap")
			}
			first := historyOwnerRequest(h, "POST", "/v1/responses", keyA, `{"model":"glm-5.2","input":"`+canary+`"}`)
			if first.Code != 200 {
				t.Fatal(first.Code, first.Body.String())
			}
			logs := historyOwnerRequest(h, "GET", "/requests", keyB, "")
			var list struct {
				Data []RequestLog `json:"data"`
			}
			if logs.Code != 200 || json.Unmarshal(logs.Body.Bytes(), &list) != nil || len(list.Data) != 1 || list.Data[0].ID != "owner-1" {
				t.Fatal("fixture did not expose the expected metadata ID")
			}
			body, _ := json.Marshal(map[string]any{"model": "glm-5.2", "input": "continue", "previous_response_id": list.Data[0].ID, "stream": stream})
			other, err := h.cfg.Groups.CreateKey("same group different key", "vip")
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{keyB, other.Key, "admin-key"} {
				w := historyOwnerRequest(h, "POST", "/v1/responses", key, string(body))
				if w.Code != 400 || !strings.Contains(w.Body.String(), "previous_response_scope_mismatch") || calls != 1 {
					t.Fatalf("foreign identity accepted: status=%d calls=%d", w.Code, calls)
				}
			}
			w := historyOwnerRequest(h, "POST", "/v1/responses", keyA, string(body))
			if w.Code != 200 || calls != 2 {
				t.Fatal("same identity continuation failed", w.Code, calls)
			}
		})
	}
}

func TestResponseHistoryOwnerKeyLifecycle(t *testing.T) {
	h, key, _ := newGroupTestHandler(t)
	owner := historyOwnerForKey(t, h, key)
	k, err := h.cfg.Groups.LookupKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = h.storeResponse("owned", historyMessages("fixture"), "route", "", owner); err != nil {
		t.Fatal(err)
	}
	if err = h.cfg.Groups.UpdateKey(k.ID, "new display name", "vip"); err != nil {
		t.Fatal(err)
	}
	if historyOwnerForKey(t, h, key) != owner {
		t.Fatal("display name changed identity")
	}
	if err = h.cfg.Groups.UpdateKey(k.ID, "", "default"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = h.readResponseHistory("owned", historyOwnerForKey(t, h, key)); !errors.Is(err, errResponseHistoryOwner) {
		t.Fatal("group rebind retained old scope", err)
	}
	if err = h.cfg.Groups.DeleteKey(k.ID); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/v1/responses", nil)
	r.Header.Set("Authorization", "Bearer "+key)
	if _, ok := h.resolveScope(r); ok {
		t.Fatal("deleted key still authenticated")
	}
	replacement, err := h.cfg.Groups.CreateKey("replacement", "vip")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = h.readResponseHistory("owned", historyOwnerForKey(t, h, replacement.Key)); !errors.Is(err, errResponseHistoryOwner) {
		t.Fatal("replacement key inherited history", err)
	}
}

func TestResponseHistoryOwnerAdminAndPlaygroundIdentity(t *testing.T) {
	h, _, _ := newGroupTestHandler(t)
	admin := historyOwnerForKey(t, h, "admin-key")
	makeOwner := func(scope requestScope) string {
		r := httptest.NewRequest("POST", "/admin/playground/responses", nil)
		r = r.WithContext(context.WithValue(r.Context(), scopeKey{}, scope))
		return h.responseHistoryOwner(r)
	}
	if makeOwner(requestScope{kind: "admin"}) != admin {
		t.Fatal("console and global administrator should share their principal")
	}
	play := makeOwner(requestScope{kind: "playground", group: "vip", accountUID: "u1"})
	if play == admin || play == makeOwner(requestScope{kind: "playground", group: "vip", accountUID: "u2"}) || play == makeOwner(requestScope{kind: "playground", group: "default", accountUID: "u1"}) {
		t.Fatal("playground scope not isolated")
	}
	// Rotating the credential invalidates history even with an explicit unchanged
	// session salt; display/key IDs alone are not sufficient owner identities.
	salt := []byte("synthetic-fixed-salt-for-history")
	one := NewHandler(Config{APIKey: "synthetic-admin-one"})
	two := NewHandler(Config{APIKey: "synthetic-admin-two"})
	one.sessionResolver, two.sessionResolver = session.NewResolver(salt), session.NewResolver(salt)
	if one.testHistoryOwner() == two.testHistoryOwner() {
		t.Fatal("administrator credential rotation retained owner")
	}
}

func TestResponseHistoryOwnerPersistenceAndLegacy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	p := responsehistory.Default()
	s, err := responsehistory.OpenSQLite(path, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{ResponseStore: s})
	owner := h.testHistoryOwner()
	if err = h.storeResponse("root", historyMessages("synthetic retained text"), "route", "", owner); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = responsehistory.OpenSQLite(path, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h = newTestHandler(t, Config{ResponseStore: s})
	if h.testHistoryOwner() != owner {
		t.Fatal("owner changed across reopen")
	}
	if _, _, err = h.readResponseHistory("root", owner); err != nil {
		t.Fatal(err)
	}
	if _, _, err = h.readResponseHistory("root", "other-synthetic-owner"); !errors.Is(err, errResponseHistoryOwner) {
		t.Fatal(err)
	}
	if err = h.storeResponse("child", historyMessages("next"), "route", "root", owner); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	legacy, _ := json.Marshal(storedResponseWire{Messages: historyMessages("legacy fixture"), RouteKey: "route", CreatedAt: now.UnixMilli(), ExpiresAt: now.Add(time.Hour).UnixMilli()})
	if ok, err := s.PersistResponse("legacy", legacy, time.Hour); !ok || err != nil {
		t.Fatal(ok, err)
	}
	for _, identity := range []string{owner, "other-synthetic-owner", ""} {
		if _, _, err = h.readResponseHistory("legacy", identity); !errors.Is(err, errResponseHistoryOwner) {
			t.Fatal("legacy record was adopted", err)
		}
	}
	if err = h.storeResponse("legacy-child", historyMessages("next"), "route", "legacy", owner); !errors.Is(err, errResponseHistoryOwner) {
		t.Fatal("appended to unowned parent", err)
	}
	if _, ok := s.LoadResponse("legacy-child"); ok {
		t.Fatal("rejected child persisted")
	}
	// Remote/Redis-compatible fallback must enforce the same rule as SQL.
	remote := newTestHandler(t, Config{ResponseStore: staticHistoryStore{raw: legacy}})
	if _, _, err = remote.readResponseHistory("legacy", remote.testHistoryOwner()); !errors.Is(err, errResponseHistoryOwner) {
		t.Fatal("legacy remote refill accepted", err)
	}
}

func TestResponseHistoryOwnerChecksEveryAncestorAndAppend(t *testing.T) {
	h := newTestHandler(t, Config{})
	owner := h.testHistoryOwner()
	if err := h.storeResponse("parent", historyMessages("parent fixture"), "route", "", "different-owner"); err != nil {
		t.Fatal(err)
	}
	// Simulate an inconsistent persisted chain without invoking a real service.
	now := time.Now()
	raw, _ := json.Marshal(storedResponseWire{Owner: owner, Messages: historyMessages("leaf fixture"), ParentID: "parent", RouteKey: "route", CreatedAt: now.UnixMilli(), ExpiresAt: now.Add(time.Hour).UnixMilli()})
	if !h.cacheResponse("leaf", raw, now, now.Add(time.Hour)) {
		t.Fatal("fixture cache failed")
	}
	if _, _, err := h.readResponseHistory("leaf", owner); !errors.Is(err, errResponseHistoryOwner) {
		t.Fatal("foreign ancestor restored", err)
	}
	if err := h.storeResponse("next", historyMessages("next"), "route", "leaf", owner); !errors.Is(err, errResponseHistoryOwner) {
		t.Fatal("foreign ancestor appended", err)
	}
	if _, ok := h.loadResponseRecord("next"); ok {
		t.Fatal("rejected append stored")
	}
	if err := h.storeResponse("unowned", historyMessages("fixture"), "route", "", ""); !errors.Is(err, errResponseHistoryOwner) {
		t.Fatal("unowned write accepted", err)
	}
}
