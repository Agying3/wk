package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/collection"
)

type accountCleanupStore struct {
	fail atomic.Bool
}

func (s *accountCleanupStore) CollectionLoad() (map[string][]byte, error) {
	return map[string][]byte{"snapshot/a/models": []byte(`{"uid":"a","resource":"models","data":[{"ID":"kimi-k3-1"}]}`)}, nil
}
func (s *accountCleanupStore) CollectionSave(_ map[string][]byte, del []string) error {
	if len(del) > 0 && s.fail.Load() {
		return errors.New("injected snapshot failure")
	}
	return nil
}
func attachCatalogStore(t *testing.T, h *Handler) *accountCleanupStore {
	t.Helper()
	store := &accountCleanupStore{}
	m, err := collection.New(collection.Options{Store: store, Run: func(context.Context, collection.Target, collection.Snapshot) (json.RawMessage, error) {
		return nil, errors.New("unexpected online read")
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	h.cfg.Collection = m
	return store
}

func TestWorkBuddyModelVisibilityAndFallback(t *testing.T) {
	h, _ := testTransferHandler(t)
	attachCatalogStore(t, h)
	p := h.cfg.Pool
	p.Add(&auth.Auth{UID: "a"})
	req := httptest.NewRequest("GET", "/v1/models", nil)
	req = req.WithContext(context.WithValue(req.Context(), scopeKey{}, requestScope{kind: "admin"}))
	if got := h.workbuddyModelsForRequest(req); len(got) != 1 || got[0]["id"] != "kimi-k3-1" {
		t.Fatalf("unexpected catalog %v", got)
	}
	block := func(uid string) {
		st, _ := p.Status(uid)
		if err := p.UpdatePolicy(uid, st.PolicyRevision, &accountpolicy.Scheduling{DisabledModels: []string{"kimi-k3", "glm-5.2"}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	block("a")
	if got := h.workbuddyModelsForRequest(req); len(got) != 0 {
		t.Fatalf("disabled model returned via fallback %v", got)
	}
	st, _ := p.Status("a")
	models, catalog := workBuddyCatalog(st, "", h.cfg.Collection.Snapshot("a", "models").Data)
	if len(models) != 0 || len(catalog) != 1 || catalog[0]["reason"] != "model_disabled" {
		t.Fatal("catalog did not explain restriction")
	}
	p.Add(&auth.Auth{UID: "b"})
	if got := h.workbuddyModelsForRequest(req); len(got) != 1 {
		t.Fatal("another eligible account ignored")
	}
	block("b")
	if err := h.cfg.Collection.Forget("a"); err != nil {
		t.Fatal(err)
	}
	got := h.workbuddyModelsForRequest(req)
	if len(got) == 0 {
		t.Fatal("static fallback lost")
	}
	for _, item := range got {
		if item["id"] == "glm-5.2" {
			t.Fatal("disabled static model returned")
		}
	}
}

func TestAccountDeletionRetryAfterSnapshotFailure(t *testing.T) {
	h, _ := testTransferHandler(t)
	store := attachCatalogStore(t, h)
	h.cfg.Pool.Add(&auth.Auth{UID: "a"})
	store.fail.Store(true)
	remove := func() *httptest.ResponseRecorder {
		return codeArtsRequest(h, "DELETE", "/admin/accounts/workbuddy/a", "admin-key", "")
	}
	w := remove()
	st, ok := h.cfg.Pool.Status("a")
	if w.Code != 503 || !strings.Contains(w.Body.String(), "collection_cleanup_pending") || !ok || !st.Deleting {
		t.Fatalf("failure lost: %d %s", w.Code, w.Body.String())
	}
	store.fail.Store(false)
	if w = remove(); w.Code != 200 {
		t.Fatalf("retry failed: %d %s", w.Code, w.Body.String())
	}
}
