package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"workbuddy2api/internal/collectionservice"
	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/groups"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

func renewableRaccoon(t *testing.T) (*rr.Runtime, string) {
	t.Helper()
	rt := testRaccoon()
	c := fakeRaccoon("rotating")
	c.RefreshToken = "mock-old"
	c.DeviceID = "original"
	id, err := rt.ImportWithScheduling(t.Context(), c, "kept", "", rr.Scheduling{Weight: 2})
	if err != nil {
		t.Fatal(err)
	}
	return rt, id
}

func TestRaccoonScheduledRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rt, id := renewableRaccoon(t)
		calls := 0
		rt.Transport = func(ctx context.Context, account, purpose string) (*http.Client, error) {
			return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
				calls++
				var body map[string]string
				if account != id || purpose != "collection" || req.Method != "POST" || req.URL.Path != rc.RefreshPath || req.Header.Get("Authorization") != "" || json.NewDecoder(req.Body).Decode(&body) != nil || len(body) != 1 || body["refresh_token"] != "mock-old" {
					t.Fatal("unexpected refresh request")
				}
				return mockRaccoonResponse(200, fmt.Sprintf(`{"data":{"access_token":%q,"refresh_token":"mock-new"}}`, fakeRaccoon("rotating").AccessToken))
			})}, nil
		}
		tick := func() {
			if err := rt.Renew(ctx, id, false); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(49 * time.Minute)
		tick()
		if err := rt.Control(ctx, id, "enable", ""); err != nil {
			t.Fatal(err)
		}
		tick()
		if calls != 0 {
			t.Fatal("early or disabled renewal")
		}
		old, _ := rt.Get(ctx, id)
		time.Sleep(time.Minute)
		tick()
		tick()
		a, _ := rt.Get(ctx, id)
		if calls != 1 || a.Version != 2 || a.Ref == old.Ref || a.Expires <= old.Expires || !a.Enabled || !a.Renewable || a.Label != "kept" || a.Scheduling.Weight != 2 || a.RenewAttempt != "" || len(a.PendingCleanup) != 0 {
			t.Fatal("rotation did not preserve policy or timing")
		}
		if _, err := rt.Secrets.Load(ctx, old.Ref); !errors.Is(err, credentialstore.ErrNotFound) {
			t.Fatal("old record retained")
		}
		rec, err := rt.Secrets.Load(ctx, a.Ref)
		var next rc.Credential
		if err != nil || json.Unmarshal(rec.Payload, &next) != nil || next.RefreshToken != "mock-new" || next.DeviceID != "original" {
			t.Fatal("new pair not stored")
		}
		raw, _ := rt.Authority.View(ctx, rr.StateKey)
		row, _ := json.Marshal(raccoonRow(a))
		for _, data := range [][]byte{raw, row} {
			for _, value := range []string{"mock-old", "mock-new", next.AccessToken} {
				if strings.Contains(string(data), value) {
					t.Fatal("secret outside secret store")
				}
			}
		}
	})
}

func TestRaccoonRenewalRejectAndUncertain(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"lost", 502, "not-json", "refresh_uncertain"},
		{"different subject", 200, fmt.Sprintf(`{"data":{"access_token":%q,"refresh_token":"mock-new"}}`, fakeRaccoon("other").AccessToken), "refresh_uncertain"},
		{"rejected", 401, `{"error":{"message":"mock-old"}}`, "refresh_rejected"},
		{"redirect", 307, "", "refresh_uncertain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rt, id := renewableRaccoon(t)
			if err := rt.Control(ctx, id, "enable", ""); err != nil {
				t.Fatal(err)
			}
			before, _ := rt.Get(ctx, id)
			calls := 0
			rt.Transport = func(context.Context, string, string) (*http.Client, error) {
				return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
					calls++
					return mockRaccoonResponse(tc.status, tc.body)
				})}, nil
			}
			if e := rt.Renew(ctx, id, true); e == nil || rr.Failure(e).Code != tc.want {
				t.Fatal("wrong failure")
			}
			_ = rt.Renew(ctx, id, true)
			after, _ := rt.Get(ctx, id)
			if after.Ref != before.Ref || after.Version != before.Version || calls != 1 || after.RenewError != tc.want || after.AuthFailed || after.RenewDue(time.Now().Add(time.Hour)) {
				t.Fatal("old access lost or refresh replayed")
			}
		})
	}
}

type reacquireStore struct{ credentialstore.Store }

func (s reacquireStore) Save(ctx context.Context, ref string, rec credentialstore.Record) error {
	if err := s.Store.Save(ctx, ref, rec); err != nil {
		return err
	}
	return credentialstore.ErrUnavailable
}

func TestRaccoonRenewalOverlapAndReconcile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, id := renewableRaccoon(t)
		rt.Secrets = reacquireStore{rt.Secrets}
		ctx := t.Context()
		if err := rt.Control(ctx, id, "enable", ""); err != nil {
			t.Fatal(err)
		}
		calls := 0
		rt.Transport = func(context.Context, string, string) (*http.Client, error) {
			return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
				calls++
				other := *rt
				if e := other.Renew(ctx, id, true); e == nil || rr.Failure(e).Code != "account_busy" {
					t.Fatal("second writer admitted")
				}
				if e := other.Control(ctx, id, "disable", ""); e != nil {
					t.Fatal(e)
				}
				return mockRaccoonResponse(200, fmt.Sprintf(`{"data":{"access_token":%q,"refresh_token":"mock-new"}}`, fakeRaccoon("rotating").AccessToken))
			})}, nil
		}
		time.Sleep(time.Minute)
		if e := rt.Renew(ctx, id, true); e == nil || rr.Failure(e).Code != "refresh_uncertain" {
			t.Fatal("lost write acknowledgement ignored")
		}
		time.Sleep(3 * time.Minute)
		restarted := *rt
		if err := restarted.Renew(ctx, id, false); err != nil {
			t.Fatal(err)
		}
		after, _ := rt.Get(ctx, id)
		if calls != 1 || after.Version != 2 || after.RenewAttempt != "" || after.Enabled || after.DisabledReason != "manual" {
			t.Fatal("recovery replayed or undid manual stop")
		}
	})
}

func TestRaccoon401TriggersRenewal(t *testing.T) {
	ctx := t.Context()
	rt, id := renewableRaccoon(t)
	if err := rt.Control(ctx, id, "enable", ""); err != nil {
		t.Fatal(err)
	}
	calls := 0
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == rc.CatalogPath {
				return mockRaccoonResponse(200, testRaccoonCatalog)
			}
			calls++
			return mockRaccoonResponse(200, fmt.Sprintf(`{"data":{"access_token":%q,"refresh_token":"mock-new"}}`, strings.Replace(fakeRaccoon("rotating").AccessToken, ".test", ".new", 1)))
		})}, nil
	}
	if e := rt.Refresh(ctx, id, "models", false); e != nil {
		t.Fatal(e)
	}
	lease, e := rt.Acquire(ctx, "free", "", nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = lease.Finish(rc.Classify(401, nil, ""), false); e != nil {
		t.Fatal(e)
	}
	a, _ := rt.Get(ctx, id)
	if !a.AuthFailed || !a.RenewDue(time.Now()) {
		t.Fatal("missing recovery")
	}
	if e = collectionservice.ScheduleRaccoon(ctx, rt, nil, a, time.Now()); e != nil {
		t.Fatal(e)
	}
	a, _ = rt.Get(ctx, id)
	if a.AuthFailed || a.Reason("free") != "" || a.RenewRequested || calls != 1 {
		t.Fatal("401 not recovered")
	}
	if rc.Classify(401, []byte(`{"code":200811}`), "").Renewable401 || rc.Classify(403, nil, "").Renewable401 {
		t.Fatal("wrong auth failure retried")
	}
}

func TestRaccoonUpdateExistingSelection(t *testing.T) {
	rt, id := renewableRaccoon(t)
	ctx := t.Context()
	gs, e := groups.New(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Groups: gs, Raccoon: rt, RaccoonEnabled: true})
	second, err := rt.Import(ctx, fakeRaccoon("two"), "other", "")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		calls++
		return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) { return mockRaccoonResponse(200, testRaccoonCatalog) })}, nil
	}
	raw := fmt.Sprintf(`{"update_existing":true,"accounts":[{"access_token":%q,"refresh_token":"mock-new","weight":99},{"access_token":%q,"refresh_token":"mock-second"},{"access_token":%q}]}`, fakeRaccoon("rotating").AccessToken, fakeRaccoon("two").AccessToken, fakeRaccoon("unknown").AccessToken)
	path := "/admin/providers/raccoon/accounts/import"
	w := codeArtsRequest(h, "POST", path+"/preview", testAPIKey, raw)
	var preview struct {
		ID      string `json:"preview_id"`
		Success int
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &preview) != nil || preview.Success != 2 || len(preview.ID) != 64 || calls != 0 || strings.Contains(w.Body.String(), "mock-new") {
		t.Fatal("unsafe preview")
	}
	commit := func(selection string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", path, strings.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		req.Header.Set("X-Raccoon-Preview", "selected."+preview.ID)
		req.Header.Set("X-Raccoon-Selection", selection)
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		return res
	}
	for _, bad := range []string{"[0,0]", "[2]", "[]", "[-1]", "[null]", "[0,null]"} {
		if commit(bad).Code != 400 || calls != 0 {
			t.Fatal("bad selection committed")
		}
	}
	w = commit("[0]")
	if w.Code != 200 || calls != 1 || !strings.Contains(w.Body.String(), `"success":1`) || commit("[0]").Code != 409 {
		t.Fatal("selection or stale guard failed")
	}
	all, _ := rt.List(ctx)
	if len(all) != 2 || all[second].Version != 1 || all[id].Version != 2 || all[id].Enabled || all[id].Label != "kept" || all[id].Scheduling.Weight != 2 {
		t.Fatal("wrong account or policy updated")
	}
}

func TestRaccoonRecoveryReloadsInvalidCatalog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rt, id, _ := raccoonRegressionFixture(t)
		rt.RecoveryInterval = time.Minute
		restrictRaccoon(t, rt, id, "")
		chats, catalogs := 0, 0
		rt.Transport = func(context.Context, string, string) (*http.Client, error) {
			return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == rc.CatalogPath {
					catalogs++
					return mockRaccoonResponse(200, strings.Replace(testRaccoonCatalog, `"free"`, `"new-free"`, 1))
				}
				chats++
				if chats == 1 {
					return mockRaccoonResponse(422, `{"message":"private"}`)
				}
				var doc struct{ Model string }
				if json.NewDecoder(req.Body).Decode(&doc) != nil || doc.Model != "new-free" {
					t.Fatal("did not use updated catalog")
				}
				return mockRaccoonResponse(200, recoveryStream("new-free"))
			})}, nil
		}
		time.Sleep(time.Minute)
		if err := rt.CheckRecovery(ctx, id); err != nil {
			t.Fatal(err)
		}
		a, _ := rt.Get(ctx, id)
		if a.Enabled || a.RecoveryModel != "free" || a.RecoveryStatus != 422 || a.RecoveryError != "invalid_request" || chats != 1 || catalogs != 0 {
			t.Fatal("bad request wrongly classified or replayed")
		}
		time.Sleep(time.Minute)
		if err := rt.CheckRecovery(ctx, id); err != nil {
			t.Fatal(err)
		}
		a, _ = rt.Get(ctx, id)
		if !a.Enabled || a.RecoveryStatus != 0 || a.RecoveryModel != "" || chats != 2 || catalogs != 1 || a.Reason("new-free") != "" {
			t.Fatal("fresh valid chat did not restore account")
		}
	})
}

func TestRaccoonKeepaliveAPIAndImportOptions(t *testing.T) {
	ctx := t.Context()
	rt, id := renewableRaccoon(t)
	gs, _ := groups.New(t.TempDir())
	if e := gs.Create("extra"); e != nil {
		t.Fatal(e)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Groups: gs, Raccoon: rt, RaccoonEnabled: true})
	const root = "/admin/providers/raccoon/accounts/"
	calls := 0
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		calls++
		return &http.Client{Transport: raccoonStub(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == rc.RefreshPath {
				return mockRaccoonResponse(200, fmt.Sprintf(`{"data":{"access_token":%q,"refresh_token":"mock-new"}}`, strings.Replace(fakeRaccoon("rotating").AccessToken, ".test", ".new", 1)))
			}
			return mockRaccoonResponse(401, "{}")
		})}, nil
	}
	keep := func() int {
		return codeArtsRequest(h, "POST", root+id+"/refresh", testAPIKey, `{"resource":"keepalive","include_disabled":true}`).Code
	}
	if keep() != 409 || calls != 0 {
		t.Fatal("disabled account refreshed")
	}
	if e := rt.Control(ctx, id, "enable", ""); e != nil {
		t.Fatal(e)
	}
	if keep() != 200 || calls != 1 {
		t.Fatal("keepalive failed")
	}
	commit := func(raw string) *httptest.ResponseRecorder {
		w := codeArtsRequest(h, "POST", root+"import/preview", testAPIKey, raw)
		var preview struct {
			ID string `json:"preview_id"`
		}
		if json.Unmarshal(w.Body.Bytes(), &preview) != nil || len(preview.ID) != 64 {
			t.Fatal("bad preview")
		}
		req := httptest.NewRequest("POST", root+"import", strings.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		req.Header.Set("X-Raccoon-Preview", preview.ID)
		req.Header.Set("X-Raccoon-Stop-On-Error", "1")
		result := httptest.NewRecorder()
		h.ServeHTTP(result, req)
		return result
	}
	c := fakeRaccoon("other")
	w := commit(fmt.Sprintf(`{"accounts":[{"access_token":%q,"group":"extra"}],"append_groups":true,"groups":["default"],"override_label":"named"}`, c.AccessToken))
	other, _, _ := c.Identity(time.Now())
	a, e := rt.Get(ctx, other)
	if w.Code != 200 || e != nil || a.Label != "named" || len(gs.RegisteredGroups("raccoon/"+other)) != 2 {
		t.Fatal("label or appended membership lost")
	}
	w = commit(fmt.Sprintf(`{"accounts":[{"access_token":%q,"refresh_token":"mock-replacement"},{"access_token":%q,"refresh_token":"mock-other"}],"update_existing":true}`, fakeRaccoon("rotating").AccessToken, c.AccessToken))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "stopped_after_failure") || calls != 2 {
		t.Fatal("stop on failure ignored")
	}
	before, _ := rt.Get(ctx, id)
	if before.Version != 2 || !before.Renewable || !before.Enabled {
		t.Fatal("failed replacement altered original account")
	}
}

func TestRaccoonRefreshIdentityAndVersionFence(t *testing.T) {
	ctx := t.Context()
	c := fakeRaccoon("first")
	c.RefreshToken = fakeRaccoon("second").AccessToken
	if _, _, e := c.Identity(time.Now()); e == nil || rr.Failure(e).Code != "identity_mismatch" {
		t.Fatal("different refresh subject accepted")
	}
	rt, id := renewableRaccoon(t)
	raw, _ := rt.Authority.View(ctx, rr.StateKey)
	var envelope struct {
		Schema int `json:"schema"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Schema != 3 {
		t.Fatal("old writers could discard renewal state")
	}
	a, e := rt.Get(ctx, id)
	if e != nil || !a.Renewable {
		t.Fatal("new reader cannot load protected account")
	}
}
