package codearts

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func rightsTestClient(t *testing.T, s *httptest.Server, timeout time.Duration) *Client {
	t.Helper()
	c, err := New(Config{HTTPClient: s.Client(), Now: func() time.Time { return testNow }, PreflightTimeout: timeout, Endpoints: Endpoints{
		StatisticsURL: s.URL + "/statistics", ActivitiesURL: s.URL + "/delivery", ActivityClaimURL: s.URL + "/claim", ActivityConfirmURL: s.URL + "/confirm", BenefitClaimURL: s.URL + "/benefit-claim",
	}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Independently rebuild the rights canonical request. In particular these
// routing headers MUST exist on the wire without appearing in SignedHeaders.
func assertRightsSignature(t *testing.T, r *http.Request, expectedMethod, expectedBody string) {
	t.Helper()
	body, _ := io.ReadAll(r.Body)
	if r.Method != expectedMethod || string(body) != expectedBody {
		t.Errorf("unexpected method/body: %s %s", r.Method, body)
	}
	if r.Header.Get("X-Language") != "zh-cn" || r.URL.Path != "/benefit-claim" && r.Header.Get("Agent-Type") != "PromptCenter" {
		t.Error("missing routing headers")
	}
	if r.URL.Path == "/benefit-claim" && r.Header.Get("Agent-Type") != "" {
		t.Error("snap routing header crossed benefit boundary")
	}
	digest := sha256.Sum256(body)
	hash := hex.EncodeToString(digest[:])
	if r.Header.Get("X-Sdk-Content-Sha256") != hash || r.Header.Get("X-Security-Token") != "test-security" {
		t.Error("unsigned final request body or missing token")
	}
	const names = "content-type;host;x-sdk-content-sha256;x-sdk-date;x-security-token"
	headers := "content-type:application/json\nhost:" + r.Host + "\nx-sdk-content-sha256:" + hash + "\nx-sdk-date:20261208T010203Z\nx-security-token:test-security\n"
	canonical := expectedMethod + "\n" + r.URL.Path + "/\n" + r.URL.RawQuery + "\n" + headers + "\n" + names + "\n" + hash
	ch := sha256.Sum256([]byte(canonical))
	mac := hmac.New(sha256.New, []byte("test-sk"))
	_, _ = mac.Write([]byte("SDK-HMAC-SHA256\n20261208T010203Z\n" + hex.EncodeToString(ch[:])))
	if r.Header.Get("Authorization") != "SDK-HMAC-SHA256 Access=test-ak, SignedHeaders="+names+", Signature="+hex.EncodeToString(mac.Sum(nil)) {
		t.Error("incorrect rights SDK signature")
	}
}

func TestAccountSnapshotPreservesUnitsUnknownZeroAndOverlappingViews(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertRightsSignature(t, r, "GET", "")
		_, _ = io.WriteString(w, `{"end_date":"2026-12-31","package":{"is_credit_package":true,"is_token_package":"false","spec_code":"trial","package_name_cn":"套餐","status":"ACTIVE"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":100,"package_credit_used":"0","package_credit_remain":100},{"name":"usageBasicPackageCredit","package_credit_amount":60,"package_credit_remain":60,"package_credit_expiring_amount":0},{"name":"usageBonusPackageCredit","package_credit_amount":40,"package_credit_remain":40},{"name":"usageTokenChatMessages","usage_token_num":"123"}],"message":"private-upstream-message","access_key":"private-do-not-retain"}`)
	}))
	defer s.Close()
	out, err := rightsTestClient(t, s, 0).FetchAccountSnapshot(context.Background(), testCredential(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(out.CreditBuckets) != 3 || *out.CreditBuckets[0].Total != 100 || *out.CreditBuckets[0].Used != 0 || out.CreditBuckets[0].Expiring != nil || *out.CreditBuckets[1].Expiring != 0 {
		t.Fatal("unknown/zero/bucket semantics lost")
	}
	if out.TokenUsage == nil || out.TokenUsage.Unit != "token" || *out.TokenUsage.Used != 123 || out.TokenUsage.Total != nil || out.ResetAt != nil || out.ResetTimezone != "" || out.EndDate != "2026-12-31" {
		t.Fatal("invented totals or reset semantics")
	}
	if out.Package == nil || out.Package.IsCreditPackage == nil || !*out.Package.IsCreditPackage || *out.Package.IsTokenPackage {
		t.Fatal("package flags lost")
	}
	encoded, _ := json.Marshal(out)
	if strings.Contains(string(encoded), "private-") {
		t.Fatal("arbitrary upstream metadata retained")
	}
}

func TestAccountSnapshotTokenPackageAndKnownEmpty(t *testing.T) {
	for _, payload := range []string{`{"metrics":[],"package":{"is_token_package":true}}`, `{"metrics":[{"name":"usageTokenChatMessages","usage_token_num":0}]}`} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, payload) }))
		out, err := rightsTestClient(t, s, 0).FetchAccountSnapshot(context.Background(), testCredential(t))
		s.Close()
		if err != nil || out.CreditBuckets == nil || len(out.CreditBuckets) != 0 {
			t.Fatal("token-only or authoritative empty metrics falsely failed")
		}
	}
}

func TestSnapshotMalformedMetadataNeverBecomesZero(t *testing.T) {
	for _, payload := range []string{`{}`, `{"metrics":null}`, `{"metrics":[null]}`, `{"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":"bad-private"}]}`, `{"metrics":[],"package":{"status":"ACTIVE\nprivate"}}`, `{"metrics":[{"name":"usageTokenChatMessages"},{"name":"usageTokenChatMessages"}]}`} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, payload) }))
		_, err := rightsTestClient(t, s, 0).FetchAccountSnapshot(context.Background(), testCredential(t))
		s.Close()
		if err == nil || strings.Contains(fmt.Sprint(err), "private") {
			t.Fatal("malformed response accepted or exposed")
		}
	}
}

func TestActivityListAndExplicitSingleSendWrites(t *testing.T) {
	var gets, claims, confirms, benefits atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/delivery":
			gets.Add(1)
			assertRightsSignature(t, r, "GET", "")
			if r.URL.RawQuery != "channel=IDE" {
				t.Error("wrong activity channel")
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"items":[{"campaignId":718,"type":"USER_LOGIN","title":"登录奖励","claimable":true,"status":"ELIGIBLE","benefitUnit":"credit","benefitAmount":0,"pendingTotalAmount":null,"extra":{"startTime":"2026-01-01T00:00:00Z","endTime":"2027-01-01T00:00:00Z"}}]}}`)
		case "/claim":
			claims.Add(1)
			assertRightsSignature(t, r, "POST", `{"campaignId":718,"channel":"IDE"}`)
			_, _ = io.WriteString(w, `{"code":0,"data":{"id":"claim-record","status":"CLAIMED","totalAmount":0,"message":"private-detail"}}`)
		case "/confirm":
			confirms.Add(1)
			assertRightsSignature(t, r, "POST", `{"campaignId":718}`)
			_, _ = io.WriteString(w, `{"code":0,"data":{}}`)
		case "/benefit-claim":
			benefits.Add(1)
			assertRightsSignature(t, r, "POST", `{}`)
			_, _ = io.WriteString(w, `{"error_code":"0000","result":{"private":"do-not-retain"}}`)
		default:
			t.Error("unexpected endpoint")
		}
	}))
	defer s.Close()
	c := rightsTestClient(t, s, 0)
	cred := testCredential(t)
	list, err := c.ListActivities(context.Background(), cred)
	if err != nil || len(list.Activities) != 1 || list.Activities[0].CampaignID != 718 || *list.Activities[0].BenefitAmount != 0 || list.Activities[0].PendingTotalAmount != nil {
		t.Fatal("activity evidence lost")
	}
	if claims.Load() != 0 || confirms.Load() != 0 || benefits.Load() != 0 {
		t.Fatal("read triggered a claim")
	}
	claim, err := c.ClaimActivity(context.Background(), cred, list.Activities[0].CampaignID)
	if err != nil || claim.RequiresConfirmation == nil || !*claim.RequiresConfirmation || claim.Amount == nil || *claim.Amount != 0 {
		t.Fatal("claim result semantics lost")
	}
	if confirms.Load() != 0 {
		t.Fatal("claim implicitly confirmed")
	}
	confirmed, err := c.ConfirmActivity(context.Background(), cred, 718)
	if err != nil || !confirmed.Confirmed {
		t.Fatal("confirmation failed")
	}
	benefit, err := c.ClaimBenefit(context.Background(), cred)
	if err != nil || !benefit.Success {
		t.Fatal("benefit acknowledgement failed")
	}
	if gets.Load() != 1 || claims.Load() != 1 || confirms.Load() != 1 || benefits.Load() != 1 {
		t.Fatal("unexpected retry or implicit request")
	}
}

func TestClaimConfirmationTristate(t *testing.T) {
	for _, tc := range []struct {
		data     string
		expected *bool
	}{{`{"id":null}`, boolPointer(false)}, {`{"id":9}`, boolPointer(true)}, {`{}`, nil}} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"code":0,"data":`+tc.data+`}`)
		}))
		out, err := rightsTestClient(t, s, 0).ClaimActivity(context.Background(), testCredential(t), 99)
		s.Close()
		if err != nil || (out.RequiresConfirmation == nil) != (tc.expected == nil) || tc.expected != nil && *out.RequiresConfirmation != *tc.expected {
			t.Fatal("confirmation state invented or lost")
		}
	}
}

func boolPointer(value bool) *bool { return &value }

func TestActivityUnknownWriteResultsAreNeverReplayed(t *testing.T) {
	for _, tc := range []struct {
		status  int
		body    string
		unknown bool
		code    string
	}{
		{500, `{"message":"private-token"}`, true, ""},
		{200, `{"code":0,"data":null}`, true, ""},
		{200, `{"code":0,"data":{"id":{}}}`, true, ""},
		{200, `{"code":40001,"message":"private-token","data":null}`, false, "codearts_activity_not_refreshable"},
		{401, `{"message":"private-token"}`, false, ""},
	} {
		var calls atomic.Int32
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}))
		_, err := rightsTestClient(t, s, 0).ClaimActivity(context.Background(), testCredential(t), 99)
		s.Close()
		if err == nil || Classify(err).UnknownResult != tc.unknown || Classify(err).Code != tc.code || calls.Load() != 1 || strings.Contains(err.Error(), "private") || Classify(err).Action == ActionRefresh {
			t.Fatalf("unsafe write handling: %+v", Classify(err))
		}
	}
}

func TestRightsRedirectBoundsCancelAndTimeout(t *testing.T) {
	var targetCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetCalls.Add(1) }))
	defer target.Close()
	for _, mode := range []string{"redirect", "bounds", "cancel", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			stop := make(chan struct{})
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				calls.Add(1)
				switch mode {
				case "redirect":
					http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
				case "bounds":
					_, _ = io.WriteString(w, strings.Repeat(" ", responseLimit+1))
				case "timeout":
					select {
					case <-r.Context().Done():
					case <-stop:
					}
				default:
					t.Error("cancelled request was sent")
				}
			}))
			defer s.Close()
			defer close(stop)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "cancel" {
				cancel()
			}
			timeout := 3 * time.Second
			if mode == "timeout" {
				timeout = 30 * time.Millisecond
			}
			_, err := rightsTestClient(t, s, timeout).ClaimBenefit(ctx, testCredential(t))
			if err == nil || mode == "cancel" && calls.Load() != 0 || mode != "cancel" && calls.Load() != 1 {
				t.Fatal("request boundary failed")
			}
			if (mode == "bounds" || mode == "timeout" || mode == "redirect") && !Classify(err).UnknownResult {
				t.Fatal("ambiguous write considered safe to replay")
			}
			if mode == "bounds" && Classify(err).Kind != KindProtocol {
				t.Fatal("size boundary was masked by another failure")
			}
		})
	}
	if targetCalls.Load() != 0 {
		t.Fatal("credentials followed redirect")
	}
}

func TestRightsEndpointsOnlyAllowLoopbackOverrides(t *testing.T) {
	for _, e := range []Endpoints{{StatisticsURL: "https://untrusted.invalid/statistics"}, {ActivitiesURL: "https://untrusted.invalid/delivery"}, {ActivityClaimURL: "https://untrusted.invalid/claim"}, {ActivityConfirmURL: "https://untrusted.invalid/confirm"}, {BenefitClaimURL: "https://untrusted.invalid/benefit"}} {
		if _, err := New(Config{Endpoints: e}); err == nil {
			t.Fatal("external rights override accepted")
		}
	}
}
