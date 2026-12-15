package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"workbuddy2api/internal/reqproxy"
)

func TestSubscriptionMaskedURLRoundTrip(t *testing.T) {
	h := newProxyGroupTestHandler(t)
	const original = "https://subscription.invalid/path?token=fake-token&key=fake-key&auth=fake-auth&password=fake-password&pass=fake-pass&secret=fake-secret&format=links"
	h.cfg.ReqProxy.Update(func(st *reqproxy.State) {
		st.Subscriptions = append(st.Subscriptions, reqproxy.Subscription{ID: "sub-roundtrip", Name: "before", URL: original})
	})
	do := func(method, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/admin/reqproxy/subscriptions/sub-roundtrip", strings.NewReader(body))
		r.SetPathValue("id", "sub-roundtrip")
		w := httptest.NewRecorder()
		h.reqproxySubPutDelete(w, r)
		return w
	}
	// This is the old page's complete edit payload, including the GET mask.
	payload, _ := json.Marshal(map[string]any{"name": "after", "url": maskSubURL(original), "auto_refresh": false})
	if w := do(http.MethodPut, string(payload)); w.Code != http.StatusOK {
		t.Fatalf("put: %d", w.Code)
	}
	assertURL := func(want string) {
		t.Helper()
		h.cfg.ReqProxy.View(func(st *reqproxy.State) {
			if st.Subscriptions[0].URL != want {
				t.Fatal("subscription URL was overwritten")
			}
		})
	}
	assertURL(original)
	changedMask := strings.Replace(maskSubURL(original), "format=links", "format=changed", 1)
	payload, _ = json.Marshal(map[string]string{"url": changedMask, "name": "must not apply"})
	if w := do(http.MethodPut, string(payload)); w.Code != http.StatusBadRequest {
		t.Fatal("accepted placeholder as a new credential")
	}
	assertURL(original)
	h.cfg.ReqProxy.View(func(st *reqproxy.State) {
		if st.Subscriptions[0].Name != "after" {
			t.Fatal("rejected URL partially changed subscription")
		}
	})
	if w := do(http.MethodPut, `{"interval":"2h"}`); w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	assertURL(original)
	const replacement = "https://subscription.invalid/new?token=new-fake-token"
	payload, _ = json.Marshal(map[string]string{"url": replacement})
	if w := do(http.MethodPut, string(payload)); w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	assertURL(replacement)
	w := httptest.NewRecorder()
	h.reqproxySubsGet(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.Contains(w.Body.String(), "new-fake-token") {
		t.Fatal("GET exposed the new token")
	}
}

func TestSubscriptionPreviewDoesNotExposeMalformedNode(t *testing.T) {
	h := newProxyGroupTestHandler(t)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("host:bad-port:fake-preview-user:fake-preview-password"))
	}))
	defer fake.Close()
	payload, _ := json.Marshal(map[string]string{"url": fake.URL + "?token=fake-preview-token"})
	w := httptest.NewRecorder()
	h.reqproxySubPreview(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(payload))))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("preview: %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "fake-preview-") {
		t.Fatal("preview exposed credentials")
	}
}
