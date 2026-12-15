package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/collection"
	"workbuddy2api/internal/collectionservice"
	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/provider"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

type raccoonStub func(*http.Request) (*http.Response, error)

func (f raccoonStub) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func fakeRaccoon(subject string) rc.Credential {
	b, _ := json.Marshal(map[string]any{"iss": "xiaohuanxiong.com/iam", "sub": subject, "exp": time.Now().Add(time.Hour).Unix()})
	return rc.Credential{AccessToken: "synthetic." + base64.RawURLEncoding.EncodeToString(b) + ".test"}
}
func testRaccoon() *rr.Runtime {
	return &rr.Runtime{Authority: &codeArtsTestAuthority{}, Secrets: &codeArtsTestSecrets{records: map[string]credentialstore.Record{}}, MaxInFlight: 1}
}
func TestRaccoonLifecycleAndProtocols(t *testing.T) {
	rt := testRaccoon()
	gs, e := groups.New(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	c := fakeRaccoon("one")
	id, _, _ := c.Identity(time.Now())
	count := 0
	echo := "demo"
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		return &http.Client{Transport: raccoonStub(func(r *http.Request) (*http.Response, error) {
			count++
			if r.URL.Host != "xiaohuanxiong.com" || r.Header.Get("Authorization") != "Bearer "+c.AccessToken {
				t.Fatal("wrong upstream identity")
			}
			var body string
			switch r.URL.Path {
			case rc.CatalogPath:
				body = `{"data":{"categories":[{"models":[{"name":"demo","billing_effective_multiplier":1},{"model_name":"demo"}]}]}}`
			case rc.BalancePath:
				body = `{"data":{"available_points":12.5}}`
			case rc.ChatPath:
				var doc map[string]any
				if json.NewDecoder(r.Body).Decode(&doc) != nil || doc["model"] != "demo" || doc["stream"] != true || doc["stream_options"] == nil {
					t.Fatal("incorrect chat request")
				}
				body = fmt.Sprintf("data: "+`{"id":"chatcmpl-abc","object":"chat.completion.chunk","model":%q,"choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`+"\n\ndata: [DONE]\n\n", echo)
			default:
				t.Fatal("unexpected upstream call")
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		})}, nil
	}
	h := newTestHandler(t, Config{APIKey: testAPIKey, Groups: gs, Raccoon: rt, RaccoonEnabled: true, AnthropicAPI: true})
	call := func(method, path, key, body string, want int) string {
		t.Helper()
		w := codeArtsRequest(h, method, path, key, body)
		if strings.Contains(w.Body.String(), c.AccessToken) {
			t.Fatal("secret escaped")
		}
		if w.Code != want {
			t.Fatalf("%s got %d want %d: %s", path, w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}
	raw, _ := json.Marshal(map[string]any{"accounts": []rc.Credential{c, c}})
	base := "/admin/providers/raccoon/accounts/"
	path := "/admin/accounts/raccoon/" + id
	if !strings.Contains(call("POST", base+"import/preview", testAPIKey, string(raw), 200), "account_exists") {
		t.Fatal("preview deduplication")
	}
	if _, e := rt.Get(t.Context(), id); e == nil {
		t.Fatal("preview wrote account")
	}
	if !strings.Contains(call("POST", base+"import", testAPIKey, string(raw), 200), `"success":1`) {
		t.Fatal("import")
	}
	if !strings.Contains(call("GET", path, testAPIKey, "", 200), `"enabled":false`) || count != 0 {
		t.Fatal("import enabled or contacted provider")
	}
	old, e := gs.CreateKey("legacy", "default")
	if e != nil {
		t.Fatal(e)
	}
	key, e := gs.CreateKeyWithProviders("raccoon", "default", []string{provider.Raccoon})
	if e != nil {
		t.Fatal(e)
	}
	for _, resource := range []string{"models", "balance"} {
		call("POST", base+id+"/refresh", testAPIKey, fmt.Sprintf(`{"resource":%q,"include_disabled":true}`, resource), 200)
	}
	if strings.Contains(call("GET", "/v1/models", key.Key, "", 200), "demo") {
		t.Fatal("disabled account visible")
	}
	call("PATCH", path, testAPIKey, `{"enabled":true}`, 200)
	if !strings.Contains(call("GET", "/v1/models", key.Key, "", 200), "raccoon/demo") {
		t.Fatal("model hidden")
	}
	chat := `{"model":"raccoon/demo","messages":[{"role":"user","content":"hi"}]}`
	call("POST", "/v1/chat/completions", old.Key, chat, 403)
	call("POST", "/v1/chat/completions", key.Key, strings.Replace(chat, "demo", "other", 1), 404)
	if count != 2 {
		t.Fatal("unexpected request")
	}
	for _, p := range []struct{ route, body string }{
		{"/v1/chat/completions", chat},
		{"/v1/responses", `{"model":"raccoon/demo","input":"hi"}`},
		{"/v1/messages", `{"model":"raccoon/demo","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`},
	} {
		for _, stream := range []bool{false, true} {
			b := p.body[:len(p.body)-1] + fmt.Sprintf(`,"stream":%t}`, stream)
			if got := call("POST", p.route, key.Key, b, 200); !strings.Contains(got, "hello") {
				t.Fatalf("bad output: %s", got)
			}
		}
	}
	if err := gs.Create("second"); err != nil {
		t.Fatal(err)
	}
	call("PATCH", path, testAPIKey, `{"groups":["second"]}`, 200)
	call("POST", "/v1/chat/completions", key.Key, chat, 503)
	call("POST", "/admin/accounts/batch", testAPIKey, fmt.Sprintf(`{"action":"groups","mode":"remove","groups":["second"],"accounts":[{"provider":"raccoon","account_id":%q}]}`, id), 200)
	if got := call("GET", path, testAPIKey, "", 200); !strings.Contains(got, `"enabled":true`) || !strings.Contains(got, `"default"`) {
		t.Fatal("lost group or enabled state")
	}
	meta := call("POST", "/admin/accounts/export/v2", testAPIKey, fmt.Sprintf(`{"accounts":[{"provider":"raccoon","account_id":%q}]}`, id), 200)
	if strings.Contains(meta, "access_token") || strings.Contains(meta, "credential_ref") {
		t.Fatal("metadata leaked secret")
	}
	echo = "wrong"
	call("POST", "/v1/chat/completions", key.Key, chat, 502)
	lease, e := rt.Acquire(t.Context(), "demo", "sticky", nil)
	if e != nil {
		t.Fatal(e)
	}
	call("DELETE", path, testAPIKey, "", 409)
	call("PATCH", path, testAPIKey, `{"enabled":false}`, 200)
	if e = lease.Finish(nil, false); e != nil {
		t.Fatal(e)
	}
	call("DELETE", path, testAPIKey, "", 200)
	if len(gs.RegisteredGroups("raccoon/"+id)) != 0 || strings.Contains(string(rt.Authority.(*codeArtsTestAuthority).raw), c.AccessToken) {
		t.Fatal("state cleanup or credential leak")
	}
	request := `{"document":` + meta + "}"
	if got := call("POST", "/admin/accounts/import/preview/v2", testAPIKey, request, 200); !strings.Contains(got, `"ready"`) {
		t.Fatal(got)
	}
	if got := call("POST", "/admin/accounts/import/v2", testAPIKey, request, 200); !strings.Contains(got, `"success"`) {
		t.Fatal(got)
	}
	call("PATCH", path, testAPIKey, `{"enabled":true}`, 409)
	input, _ := json.Marshal(map[string]any{"accounts": []rc.Credential{c}})
	if got := call("POST", base+id+"/reauthorize", testAPIKey, string(input), 200); !strings.Contains(got, `"success":1`) {
		t.Fatal(got)
	}
	a, e := rt.Get(t.Context(), id)
	if e != nil || a.Enabled || a.AuthFailed || len(a.Models) != 1 {
		t.Fatal("metadata reauthorization changed account state")
	}
}
func TestRaccoonAuthorizationReplacementAndLogs(t *testing.T) {
	rt := testRaccoon()
	ctx := t.Context()
	c := fakeRaccoon("owner")
	id, err := rt.Import(ctx, c, "before", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = rt.Control(ctx, id, "enable", ""); err != nil {
		t.Fatal(err)
	}
	before, _ := rt.Get(ctx, id)
	replacement := c
	replacement.AccessToken += "new"
	valid := false
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		return &http.Client{Transport: raccoonStub(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != rc.CatalogPath || r.Header.Get("Authorization") != "Bearer "+replacement.AccessToken {
				t.Fatal("unexpected validation request")
			}
			status, payload := 401, "{}"
			if valid {
				status, payload = 200, `{"data":{"categories":[{"models":[{"name":"m"}]}]}}`
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(payload))}, nil
		})}, nil
	}
	if _, err = rt.Import(ctx, fakeRaccoon("wrong"), "", id); rr.Failure(err).Code != "identity_mismatch" {
		t.Fatal(err)
	}
	if _, err = rt.Import(ctx, replacement, "", id); rr.Failure(err).Code != "authorization_required" {
		t.Fatal(err)
	}
	after, _ := rt.Get(ctx, id)
	if after.Ref != before.Ref || after.AuthFailed || !after.Enabled {
		t.Fatal("failed replacement affected account")
	}
	if _, err = rt.Secrets.Load(ctx, before.Ref); err != nil {
		t.Fatal("lost prior credential")
	}
	valid = true
	if _, err = rt.Import(ctx, replacement, "", id); err != nil {
		t.Fatal(err)
	}
	after, _ = rt.Get(ctx, id)
	if after.Ref == before.Ref || after.Label != "before" || after.Reason("m") != "" {
		t.Fatal("invalid replacement")
	}
	if _, err = rt.Secrets.Load(ctx, before.Ref); err == nil {
		t.Fatal("old credential retained")
	}
	entry := RequestLog{Model: "raccoon/m", AccountUID: "raccoon/" + id}.WithProviderMetadata()
	if entry.CostUnit != "unknown" || entry.AccountID != id || entry.NativeModel != "m" || entry.AccountUID != "raccoon/"+id {
		t.Fatal("wrong provider metadata")
	}
}

func TestRaccoonCollectionJobs(t *testing.T) {
	ctx := t.Context()
	rt := testRaccoon()
	id, err := rt.Import(ctx, fakeRaccoon("jobs"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	rt.Transport = func(context.Context, string, string) (*http.Client, error) {
		return &http.Client{Transport: raccoonStub(func(r *http.Request) (*http.Response, error) {
			data := `{"data":{"available_points":0}}`
			switch r.URL.Path {
			case rc.CatalogPath:
				data = `{"data":{"categories":[{"models":[{"name":"free","billing_effective_multiplier":0},{"name":"paid","billing_effective_multiplier":2}]}]}}`
			case rc.BillsPath:
				data = `{"data":{"items":[]}}`
			case rc.SettingsPath:
				data = `{"data":{"daily_point_claim":{"status":"claimed"}}}`
			case rc.BalancePath:
			default:
				return nil, fmt.Errorf("unexpected request")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
		})}, nil
	}
	svc, err := collectionservice.NewWithOptions(growthSnapshotFixture{}, pool.New(""), nil, nil, nil, false, rt)
	if err != nil {
		t.Fatal(err)
	}
	m := svc.Manager
	defer m.Close()
	uid := "raccoon/" + id
	req := collection.Request{UIDs: []string{uid}, Resources: []string{"models", "balance", "usage", "tasks"}}
	if j, e := m.Submit(req); e != nil || j.Skipped != 4 {
		t.Fatal("disabled account collection", e, j.Skipped)
	}
	req.IncludeDisabled = true
	j, err := m.Submit(req)
	if err != nil {
		t.Fatal(err)
	}
	end := time.Now().Add(10 * time.Second)
	for j.Done < 4 && time.Now().Before(end) {
		time.Sleep(10 * time.Millisecond)
		j, _ = m.Job(j.ID)
	}
	if j.Success != 4 || m.Snapshot(uid, "usage").LastSuccess == 0 || m.Snapshot(uid, "tasks").LastSuccess == 0 || m.Snapshot(uid, "models").LastSuccess == 0 || m.Snapshot(uid, "balance").LastSuccess == 0 {
		t.Fatalf("collection failed: %+v", j)
	}
	a, e := rt.Get(ctx, id)
	if e != nil || a.Enabled || a.BillsAt == 0 || a.Claim == nil || a.Claim.Status != "claimed" || a.Balance == nil || *a.Balance != 0 {
		t.Fatal("lost zero balance or changed enablement")
	}
	if e = rt.Control(ctx, id, "enable", ""); e != nil {
		t.Fatal(e)
	}
	a, e = rt.Get(ctx, id)
	if e != nil || a.Reason("free") != "" || a.Reason("paid") != "insufficient_balance" {
		t.Fatal("free and paid models were not distinguished")
	}
	m.Forget(uid)
	if m.Snapshot(uid, "models").LastSuccess != 0 {
		t.Fatal("old snapshot remained")
	}
}

func TestRaccoonSharedLeasesAndIsolation(t *testing.T) {
	rt := testRaccoon()
	ctx := t.Context()
	for _, name := range []string{"one", "two"} {
		id, e := rt.Import(ctx, fakeRaccoon(name), "", "")
		if e != nil {
			t.Fatal(e)
		}
		if e = rt.Control(ctx, id, "enable", ""); e != nil {
			t.Fatal(e)
		}
		rt.Transport = func(context.Context, string, string) (*http.Client, error) {
			return &http.Client{Transport: raccoonStub(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":{"categories":[{"models":[{"name":"a"},{"name":"b"}]}]}}`))}, nil
			})}, nil
		}
		if e = rt.Refresh(ctx, id, "models", false); e != nil {
			t.Fatal(e)
		}
	}
	second := *rt
	first, e := rt.Acquire(ctx, "a", "same", nil)
	if e != nil {
		t.Fatal(e)
	}
	borrowed, e := second.Acquire(ctx, "a", "same", nil)
	if e != nil || borrowed.Account.ID == first.Account.ID {
		t.Fatal("shared capacity")
	}
	if _, e = rt.Acquire(ctx, "a", "third", nil); e == nil {
		t.Fatal("oversubscribed")
	}
	_ = first.Finish(nil, false)
	_ = borrowed.Finish(nil, false)
	again, e := second.Acquire(ctx, "a", "same", nil)
	if e != nil || again.Account.ID != first.Account.ID {
		t.Fatal("borrow replaced affinity")
	}
	_ = again.Finish(rc.Fail(429, "model_rate_limited"), false)
	allow := map[string]bool{first.Account.ID: true}
	if _, e = rt.Acquire(ctx, "a", "same", allow); e == nil {
		t.Fatal("ignored model limit")
	}
	other, e := rt.Acquire(ctx, "b", "same", allow)
	if e != nil {
		t.Fatal(e)
	}
	_ = other.Finish(rc.Fail(429, "account_restricted"), false)
	if err := rt.Control(ctx, first.Account.ID, "clear-cooldown", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Acquire(ctx, "b", "same", allow); err == nil || rr.Failure(err).Code != "no_healthy_account" {
		t.Fatal("clear-cooldown must not re-enable an auto-disabled account")
	}
	if _, e = rt.Acquire(ctx, "a", "x", map[string]bool{}); e == nil {
		t.Fatal("empty grants")
	}
}
