package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"workbuddy2api/internal/groups"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

func TestRaccoonExportImport(t *testing.T) {
	rt := testRaccoon()
	gs, err := groups.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = gs.Create("sale"); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Groups: gs, Raccoon: rt, RaccoonEnabled: true})
	c := fakeRaccoon("123")
	id, exp, _ := c.Identity(time.Now())
	doc := fmt.Sprintf(`{"version":1,"realm":"raccoon","exported_at":"2026-12-13T13:33:56+08:00","count":1,"accounts":[{"uid":"123","nickname":"Example","email":"hidden@example.invalid","access_token":%q,"refresh_token":"discard-me","expires_at":%d,"client_device_id":"test-device","proxy_slot":"slot-12","note":"my note","group":"sale","weight":2.5,"reserve_credits":3,"disabled_models":["paid","raccoon/paid"]}]}`, c.AccessToken, exp*1000)
	call := func(path, raw string, expected ...string) {
		t.Helper()
		res := codeArtsRequest(h, "POST", "/admin/providers/raccoon/accounts/"+path, testAPIKey, raw)
		body := res.Body.String()
		if res.Code != 200 || res.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected response %d", res.Code)
		}
		for _, v := range []string{c.AccessToken, "discard-me", "hidden@example.invalid", "test-device"} {
			if strings.Contains(body, v) {
				t.Fatal("secret in response")
			}
		}
		for _, v := range expected {
			if !strings.Contains(body, v) {
				t.Fatalf("missing %s in %s", v, body)
			}
		}
	}
	call("import/preview", doc, `"status":"new"`, `"groups":["sale"]`, "slot_unmatched", `"renewable":true`)
	if list, e := rt.List(t.Context()); e != nil || len(list) != 0 || len(gs.RegisteredGroups("raccoon/"+id)) != 0 || len(rt.Secrets.(*codeArtsTestSecrets).records) != 0 {
		t.Fatal("preview wrote data")
	}
	call("import/preview", `{"document":`+doc+`,"groups":["default"]}`, `"groups":["default"]`)
	call("import/preview", strings.Replace(doc, "sale", "出售", 1), "group_fallback", `"groups":["default"]`)
	call("import", doc, `"success":1`, "slot_unmatched")
	a, e := rt.Get(t.Context(), id)
	if e != nil || a.Enabled || a.Label != "Example · my note" || a.Expires != exp || !slices.Equal(gs.RegisteredGroups("raccoon/"+id), []string{"sale"}) {
		t.Fatal("wrong imported state")
	}
	if a.Scheduling.WeightFactor() != 2.5 || a.Scheduling.ReserveCredits == nil || *a.Scheduling.ReserveCredits != 3 || !slices.Equal(a.Scheduling.DisabledModels, []string{"paid"}) {
		t.Fatal("missing policy")
	}
	rec, e := rt.Secrets.Load(t.Context(), a.Ref)
	var secret map[string]string
	if e != nil || json.Unmarshal(rec.Payload, &secret) != nil || len(secret) != 3 || secret["refresh_token"] != "discard-me" || secret["access_token"] != c.AccessToken || secret["device_id"] != "test-device" {
		t.Fatal("unexpected credential fields")
	}
	call("import", doc, "account_exists", `"success":0`)
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		return &http.Client{Transport: raccoonStub(func(*http.Request) (*http.Response, error) { return mockRaccoonResponse(200, testRaccoonCatalog) })}, nil
	}
	renewal := strings.Replace(doc, "my note", strings.Repeat("x", 201), 1)
	call("import/preview", renewal, "invalid_label")
	call(id+"/reauthorize", strings.Replace(renewal, `"weight":2.5`, `"weight":"unused"`, 1), `"success":1`)
	a, e = rt.Get(t.Context(), id)
	if e != nil || a.Scheduling.WeightFactor() != 2.5 || a.Enabled || a.Version != 2 {
		t.Fatal("replacement changed local policy")
	}
	if e = rt.Control(t.Context(), id, "enable", ""); e != nil {
		t.Fatal(e)
	}
	if _, e = rt.Acquire(t.Context(), "paid", "", nil); e == nil || rr.Failure(e).Code != "model_not_found" {
		t.Fatal("acquired disabled model")
	}
	if _, e = rt.Acquire(t.Context(), "free", "", nil); e != nil {
		t.Fatal(e)
	}
}

func TestRaccoonProfileUIDImportAndRenewal(t *testing.T) {
	rt := testRaccoon()
	gs, err := groups.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = gs.Create("test"); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Groups: gs, Raccoon: rt, RaccoonEnabled: true})
	c := fakeRaccoon("pu-00000000-0000-4000-8000-000000000001")
	id, exp, _ := c.Identity(time.Now())
	doc := fmt.Sprintf(`{"document":{"version":1,"realm":"raccoon","count":1,"accounts":[{"uid":"1234567","nickname":"fixture","access_token":%q,"expires_at":%d,"proxy_slot":"slot-12","group":"出售","weight":1,"reserve_credits":null,"disabled_models":[]}]},"groups":["test"]}`, c.AccessToken, exp*1000)
	call := func(path, body string, want ...string) {
		t.Helper()
		w := codeArtsRequest(h, "POST", "/admin/providers/raccoon/accounts/"+path, testAPIKey, body)
		if w.Code != 200 || strings.Contains(w.Body.String(), c.AccessToken) || strings.Contains(w.Body.String(), `"1234567"`) {
			t.Fatal("bad status or private data in import result")
		}
		for _, s := range want {
			if !strings.Contains(w.Body.String(), s) {
				t.Fatalf("%s missing %s", path, s)
			}
		}
	}
	call("import/preview", doc, `"success":1`, id, `"groups":["test"]`, "slot_unmatched")
	call("import", doc, `"success":1`, id)
	a, err := rt.Get(t.Context(), id)
	if err != nil || a.ExportUID != "1234567" || a.Enabled || a.Version != 1 || !slices.Equal(gs.RegisteredGroups("raccoon/"+id), []string{"test"}) {
		t.Fatal("profile UID or subject-based membership lost")
	}
	bare := fmt.Sprintf(`{"accounts":[%q]}`, c.AccessToken)
	call("import", bare, "account_exists", `"success":0`)
	call("import", strings.Replace(doc, "1234567", "7654321", 1), "account_exists")
	path := id + "/reauthorize"
	calls := 0
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		calls++
		return &http.Client{Transport: raccoonStub(func(*http.Request) (*http.Response, error) { return mockRaccoonResponse(200, testRaccoonCatalog) })}, nil
	}
	call(path, strings.Replace(doc, "1234567", "7654321", 1), "identity_mismatch")
	other := fakeRaccoon("pu-00000000-0000-4000-8000-000000000002")
	otherDoc := fmt.Sprintf(`{"accounts":[{"uid":1234567,"access_token":%q}]}`, other.AccessToken)
	call("import/preview", otherDoc, `"success":1`, `"status":"new"`)
	call(path, otherDoc, "identity_mismatch")
	if calls != 0 {
		t.Fatal("mismatch triggered catalog request")
	}
	call(path, strings.Replace(doc, `"1234567"`, "1234567", 1), `"success":1`)
	call(path, bare, `"success":1`)
	a, err = rt.Get(t.Context(), id)
	if err != nil || calls != 2 || a.Version != 3 || a.ExportUID != "1234567" || a.Enabled {
		t.Fatal("reauthorization lost metadata or changed account state")
	}
}

func TestRaccoonImportFailuresAreIsolated(t *testing.T) {
	rt := testRaccoon()
	gs, e := groups.New(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Groups: gs, Raccoon: rt, RaccoonEnabled: true})
	c := fakeRaccoon("321")
	_, exp, _ := c.Identity(time.Now())
	raw := fmt.Sprintf(`{"accounts":[{"access_token":%[1]q,"uid":123},{"access_token":%[1]q,"expires_at":123},{"access_token":%[1]q,"weight":-1},{"other":true},{"access_token":%[1]q,"client_device_id":"a","device_id":"b"},{"access_token":%[1]q,"uid":321,"expires_at":%[2]d,"reserve_credits":null,"disabled_models":[]},%[1]q]}`, c.AccessToken, exp)
	w := codeArtsRequest(h, "POST", "/admin/providers/raccoon/accounts/import", testAPIKey, raw)
	for _, s := range []string{"identity_mismatch", "expiry_mismatch", "invalid_raccoon_policy", "invalid_raccoon_import_item", "device_mismatch", "account_exists", `"success":1`} {
		if w.Code != 200 || !strings.Contains(w.Body.String(), s) {
			t.Fatalf("missing %s", s)
		}
	}
	for _, bad := range []string{
		`{"realm":"other","version":1,"count":1,"accounts":[{}]}`,
		`{"realm":"raccoon","version":2,"count":1,"accounts":[{}]}`,
		`{"realm":"raccoon","version":1,"count":2,"accounts":[{}]}`,
		`{"realm":"raccoon","accounts":[{}]}`,
		`{"accounts":[{"uid":"1","uid":"2"}]}`,
		`{"accounts":[{}],"Accounts":[]}`,
		`{"document":{"realm":"raccoon","version":1,"count":1,"accounts":[{}]},"accounts":null}`,
		`{"accounts":[]}`, `{"accounts":[{}]}{}`, `{"accounts":[` + strings.Repeat("{},", 1000) + `{}]}`,
	} {
		if _, ok := parseRaccoonImport([]byte(bad)); ok {
			t.Fatal("accepted malformed document")
		}
	}
}

func TestRaccoonCreditReserve(t *testing.T) {
	reserve, zero := 3.0, 0.0
	a := rr.Account{Enabled: true, Expires: time.Now().Add(time.Hour).Unix(), Models: []rc.Model{{Name: "paid"}, {Name: "free", Rate: &zero}}, Scheduling: rr.Scheduling{ReserveCredits: &reserve}}
	if a.Reason("paid") != "reserve_credits" || a.Reason("") != "" {
		t.Fatal("unknown balance must allow only known free models")
	}
	a.Balance = &reserve
	a.Scheduling.DisabledModels = []string{"free"}
	if a.Reason("") != "reserve_credits" || a.Reason("free") != "model_disabled" {
		t.Fatal("reserve threshold not honored")
	}
	high := 4.0
	a.Balance = &high
	if a.Reason("") != "" || a.Reason("paid") != "" || a.Scheduling.WeightFactor() != 1 {
		t.Fatal("default weight or availability")
	}
}

func TestRaccoonPreviewChangesRequireReconfirmation(t *testing.T) {
	rt := testRaccoon()
	gs, err := groups.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = gs.Create("private"); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Groups: gs, Raccoon: rt, RaccoonEnabled: true})
	path := "/admin/providers/raccoon/accounts/import"
	first, second := fakeRaccoon("one"), fakeRaccoon("two")
	raw := fmt.Sprintf(`{"realm":"raccoon","version":1,"count":2,"accounts":[{"access_token":%q},{"access_token":%q,"group":"private"}]}`, first.AccessToken, second.AccessToken)
	preview := func() string {
		t.Helper()
		w := codeArtsRequest(h, "POST", path+"/preview", testAPIKey, raw)
		var reply struct {
			ID string `json:"preview_id"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || len(reply.ID) != 64 {
			t.Fatal("missing preview ID")
		}
		return reply.ID
	}
	commit := func(id, body string, want int) {
		t.Helper()
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		req.Header.Set("X-Raccoon-Preview", id)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("commit status %d want %d", w.Code, want)
		}
	}
	before := preview()
	if err = gs.Delete("private"); err != nil {
		t.Fatal(err)
	}
	commit(before, raw, 409)
	commit("", raw, 409)
	after := preview()
	if after == before {
		t.Fatal("same preview after group deletion")
	}
	commit(after, strings.Replace(raw, "private", "other", 1), 409)
	if list, e := rt.List(t.Context()); e != nil || len(list) != 0 || len(rt.Secrets.(*codeArtsTestSecrets).records) != 0 {
		t.Fatal("stale confirmation wrote partial batch")
	}
	commit(after, raw, 200)
	id, _, _ := second.Identity(time.Now())
	if !slices.Equal(gs.RegisteredGroups("raccoon/"+id), []string{"default"}) {
		t.Fatal("confirmed fallback failed")
	}
	commit(after, raw, 409)
}

func TestRaccoonPolicyEditingAndLegacyFence(t *testing.T) {
	rt := testRaccoon()
	gs, err := groups.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Groups: gs, Raccoon: rt, RaccoonEnabled: true})
	id, err := rt.Import(t.Context(), fakeRaccoon("policy"), "original", "")
	if err != nil {
		t.Fatal(err)
	}
	path := "/admin/providers/raccoon/accounts/" + id + "/scheduling"
	legacyReadable := func() bool {
		raw, err := rt.Authority.View(t.Context(), rr.StateKey)
		if err != nil {
			t.Fatal(err)
		}
		var old struct {
			Backend  string
			Accounts map[string]json.RawMessage
		}
		return json.Unmarshal(raw, &old) == nil && old.Backend == rt.Secrets.Kind()+":"+rt.Secrets.Identity() && old.Accounts[id] != nil
	}
	if !legacyReadable() {
		t.Fatal("legacy defaults not readable")
	}
	get := func() *rr.Account {
		a, e := rt.Get(t.Context(), id)
		if e != nil {
			t.Fatal(e)
		}
		return a
	}
	put := func(raw string, want int) {
		t.Helper()
		w := codeArtsRequest(h, "PUT", path, testAPIKey, raw)
		if w.Code != want {
			t.Fatalf("status %d want %d", w.Code, want)
		}
	}
	initial := get()
	body := fmt.Sprintf(`{"policy_revision":%q,"weight":2,"reserve_credits":5,"disabled_models":["raccoon/paid","paid"]}`, initial.PolicyRevision())
	put(strings.Replace(body, `"weight":2`, `"weight":0`, 1), 400)
	put(strings.Replace(body, `"reserve_credits":5,`, "", 1), 400)
	put(strings.Replace(body, `"weight":2`, `"weight":2,"weight":1`, 1), 400)
	put(body, 200)
	if legacyReadable() {
		t.Fatal("old runtime could overwrite protected pool")
	}
	put(body, 409)
	if err = rt.Control(t.Context(), id, "label", "edited"); err != nil {
		t.Fatal(err)
	}
	a := get()
	if a.Ref != initial.Ref || a.Enabled || a.Label != "edited" || a.Scheduling.Weight != 2 || a.Scheduling.ReserveCredits == nil || *a.Scheduling.ReserveCredits != 5 || !slices.Equal(a.Scheduling.DisabledModels, []string{"paid"}) {
		t.Fatal("policy missing or unrelated state changed")
	}
	put(fmt.Sprintf(`{"policy_revision":%q,"weight":1,"reserve_credits":null,"disabled_models":[]}`, a.PolicyRevision()), 200)
	if !legacyReadable() || get().Scheduling.ReserveCredits != nil || len(get().Scheduling.DisabledModels) != 0 {
		t.Fatal("reset failed")
	}
}

func TestRaccoonMultiFilePreviewAndImport(t *testing.T) {
	rt := testRaccoon()
	gs, err := groups.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Groups: gs, Raccoon: rt, RaccoonEnabled: true})
	c := fakeRaccoon("pu-synthetic-profile")
	id, exp, _ := c.Identity(time.Now())
	doc := fmt.Sprintf(`{"version":1,"realm":"raccoon","exported_at":"2026-12-13T04:51:08+08:00","count":1,"accounts":[{"uid":"1234567","nickname":"fixture","email":"","phone":"00000000000","access_token":%q,"refresh_token":"discard-refresh","expires_at":%d,"client_device_id":"synthetic-device","proxy_slot":"slot-99","device_state":"test-state","points":8765,"note":"","group":"sale","weight":1,"reserve_credits":null,"disabled_models":[]}]}`, c.AccessToken, exp*1000)
	path := "/admin/providers/raccoon/accounts/import"
	single := codeArtsRequest(h, "POST", path+"/preview", testAPIKey, doc)
	if single.Code != 200 || !strings.Contains(single.Body.String(), `"success":1`) {
		t.Fatal("extended export rejected")
	}
	second := fakeRaccoon("other")
	raw := fmt.Sprintf(`{"documents":[%s,[{"access_token":%q},{"other":true}],%s],"groups":["default"]}`, doc, second.AccessToken, doc)
	verify := func(w *httptest.ResponseRecorder, status string) string {
		t.Helper()
		var reply struct {
			PreviewID string             `json:"preview_id"`
			Success   int                `json:"success"`
			Results   []raccoonImportRow `json:"results"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.Success != 2 || len(reply.Results) != 4 {
			t.Fatal("wrong batch receipt")
		}
		rows := reply.Results
		if rows[0].Status != status || rows[1].Status != status || rows[2].Code != "invalid_raccoon_import_item" || rows[3].Status != "skipped" || rows[3].Code != "account_exists" {
			t.Fatal("wrong cross-file handling")
		}
		for _, hidden := range []string{c.AccessToken, second.AccessToken, "discard-refresh", "00000000000", "test-state", "synthetic-device", `"points"`} {
			if strings.Contains(w.Body.String(), hidden) {
				t.Fatal("private data leaked")
			}
		}
		return reply.PreviewID
	}
	preview := verify(codeArtsRequest(h, "POST", path+"/preview", testAPIKey, raw), "new")
	commit := func(body, confirmation string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		req.Header.Set("X-Raccoon-Preview", confirmation)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	if len(preview) != 64 || commit(raw, "").Code != 409 || commit(strings.Replace(raw, "8765", "9000", 1), preview).Code != 409 {
		t.Fatal("missing or changed preview accepted")
	}
	if list, err := rt.List(t.Context()); err != nil || len(list) != 0 {
		t.Fatal("wrote before confirmation")
	}
	verify(commit(raw, preview), "success")
	a, err := rt.Get(t.Context(), id)
	if err != nil || a.Enabled || a.Balance != nil || a.Label != "fixture" || a.ExportUID != "1234567" || !slices.Equal(gs.RegisteredGroups("raccoon/"+id), []string{"default"}) {
		t.Fatal("unexpected account state")
	}
	record, err := rt.Secrets.Load(t.Context(), a.Ref)
	var secret map[string]string
	if err != nil || json.Unmarshal(record.Payload, &secret) != nil || len(secret) != 3 || secret["refresh_token"] != "discard-refresh" || secret["access_token"] != c.AccessToken || secret["device_id"] != "synthetic-device" {
		t.Fatal("unexpected stored credential")
	}
}

func TestRaccoonMultiFileValidation(t *testing.T) {
	for _, raw := range []string{
		`{"documents":[]}`, `{"documents":[[],[{}]]}`, `{"documents":[[{}]],"accounts":null}`,
		`{"documents":[[{}]],"document":null}`, `{"documents":[[{}]],"realm":"raccoon"}`,
		`{"documents":[{"documents":[[{}]]}]}`, `{"documents":[[{"phone":"a","phone":"b"}]]}`,
		`{"documents":[[{}],{"realm":"raccoon","version":1,"count":2,"accounts":[{}]}]}`,
		`{"documents":[[{}],{"realm":"other","version":1,"count":1,"accounts":[{}]}]}`,
		`{"documents":[[` + strings.Repeat("{},", 999) + `{}],[{}]]}`,
	} {
		if _, ok := parseRaccoonImport([]byte(raw)); ok {
			t.Fatal("invalid batch accepted")
		}
	}
	if b, ok := parseRaccoonImport([]byte(`{"documents":[[` + strings.Repeat("{},", 998) + `{}],[{}]]}`)); !ok || len(b.Accounts) != 1000 {
		t.Fatal("1000-row batch rejected")
	}
	for _, raw := range []string{`{"phone":{}}`, `{"device_state":false}`, `{"points":"bad"}`, `{"unrecognized":1}`} {
		if _, err := parseRaccoonItem([]byte(raw), false); err == nil {
			t.Fatal("invalid export field accepted")
		}
	}
}
