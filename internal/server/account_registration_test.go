package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/reqproxy"
)

func TestLoginRegistersDefaultForSelectionAndProxyRouting(t *testing.T) {
	h := newProxyGroupTestHandler(t)
	h.cfg.Pool = pool.New("")
	h.cfg.Region = "cn"
	key, err := h.cfg.Groups.CreateKey("synthetic-default", groups.DefaultGroup)
	if err != nil {
		t.Fatal(err)
	}
	cred := accountCredential{UID: "synthetic-new-login", AccessToken: "synthetic-at", RefreshToken: "synthetic-rt", Domain: "www.codebuddy.cn"}
	if _, code, err := h.persistAccount(cred, "cn"); err != nil || code != http.StatusOK {
		t.Fatalf("login status=%d err=%v", code, err)
	}
	if got := h.cfg.Groups.AccountGroups(cred.UID); !reflect.DeepEqual(got, []string{groups.DefaultGroup}) {
		t.Fatalf("display group=%v", got)
	}
	if got := h.cfg.Groups.RegisteredGroups(cred.UID); !reflect.DeepEqual(got, []string{groups.DefaultGroup}) {
		t.Fatalf("registered group=%v", got)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.Header.Set("Authorization", "Bearer "+key.Key)
	scope, ok := h.resolveScope(r)
	if !ok || !h.allowSet(scope)[cred.UID] {
		t.Fatal("default key cannot select newly logged-in account")
	}
	if got := (proxyGroupResolver{h: h}).AllowedProxyGroups(cred.UID); !reflect.DeepEqual(got, map[string]bool{reqproxy.DefaultProxyGroupID: true}) {
		t.Fatalf("default proxy constraint=%v", got)
	}
	if err := h.cfg.Groups.CreateWithRegion("custom", groups.RegionCN); err != nil {
		t.Fatal(err)
	}
	if err := h.cfg.Groups.SetAccountGroups(cred.UID, []string{"custom"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.persistAccount(cred, "cn"); err != nil {
		t.Fatal(err)
	}
	if got := h.cfg.Groups.RegisteredGroups(cred.UID); !reflect.DeepEqual(got, []string{"custom"}) {
		t.Fatalf("relogin replaced explicit groups: %v", got)
	}
	// An administrator can deliberately remove every group. Re-login must not
	// convert that admin-only account into a default-key account.
	clear := httptest.NewRequest(http.MethodPut, "/admin/accounts/"+cred.UID+"/groups", strings.NewReader(`{"groups":[]}`))
	clear.Header.Set("Authorization", "Bearer admin-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, clear)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear group status=%d", rec.Code)
	}
	if _, _, err := h.persistAccount(cred, "cn"); err != nil {
		t.Fatal(err)
	}
	if names, exists := h.cfg.Groups.SnapshotAccountGroups()[cred.UID]; !exists || len(names) != 0 {
		t.Fatal("re-login lost explicit empty registration")
	}
	if h.allowSet(scope)[cred.UID] {
		t.Fatal("re-login authorized an admin-only account to the default key")
	}
	reopened, err := groups.NewReadOnly(h.cfg.AuthDir)
	if err != nil {
		t.Fatal(err)
	}
	if names, exists := reopened.SnapshotAccountGroups()[cred.UID]; !exists || len(names) != 0 {
		t.Fatal("explicit empty registration was not durable")
	}
}

func TestAccountGroupRegionChangeCompatibilityMatrix(t *testing.T) {
	for _, target := range []string{groups.RegionCN, groups.RegionGlobal, groups.RegionAll} {
		for _, proxyRegion := range []string{groups.RegionCN, groups.RegionGlobal, groups.RegionAll} {
			t.Run(fmt.Sprintf("account=%s/proxy=%s", target, proxyRegion), func(t *testing.T) {
				h := newProxyGroupTestHandler(t)
				if err := h.cfg.Groups.CreateWithRegion("target", groups.RegionAll); err != nil {
					t.Fatal(err)
				}
				// Configure the original all-region group as the admin binding API permits.
				const proxyID = "synthetic-matrix-group"
				h.cfg.ReqProxy.Update(func(st *reqproxy.State) {
					st.ProxyGroups = append(st.ProxyGroups, reqproxy.ProxyGroup{ID: proxyID, Name: "matrix", Region: proxyRegion})
				})
				if err := h.cfg.Groups.SetProxyBindings("target", []string{proxyID}); err != nil {
					t.Fatal(err)
				}
				err := h.setGroupRegionChecked("target", target)
				wantOK := target == groups.RegionAll || proxyRegion == groups.RegionAll || target == proxyRegion
				if (err == nil) != wantOK {
					t.Fatalf("compatible=%t, err=%v", wantOK, err)
				}
				if wantOK && h.cfg.Groups.RegionOf("target") != target {
					t.Fatal("compatible region change not saved")
				}
				if !wantOK && h.cfg.Groups.RegionOf("target") != groups.RegionAll {
					t.Fatal("rejected region change altered state")
				}
			})
		}
	}
}
