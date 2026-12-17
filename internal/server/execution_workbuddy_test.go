package server

import (
	"fmt"
	"net/http"
	"testing"

	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/pool"
	wb "workbuddy2api/internal/providers/workbuddy"
)

func TestExecutionWorkBuddyDeliveryEvidence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		delivery accountpolicy.Delivery
		retry    bool
	}{
		{"500", 500, `{"error":"server failure"}`, accountpolicy.Uncertain, false},
		{"502", 502, `bad gateway`, accountpolicy.Uncertain, false},
		{"503", 503, `service unavailable`, accountpolicy.Uncertain, false},
		{"wrapped rate limit", 503, `{"code":6004,"msg":"rate limit"}`, accountpolicy.Uncertain, false},
		{"wrapped credit", 503, `{"code":14018,"msg":"credit exhausted"}`, accountpolicy.Uncertain, false},
		{"404", 404, `not found`, accountpolicy.Uncertain, false},
		{"unknown forbidden", 403, `unrecognized failure`, accountpolicy.Uncertain, false},
		{"truncated forbidden", 403, `{"error":`, accountpolicy.Uncertain, false},
		{"WAF refusal", 403, `<html>Forbidden</html>`, accountpolicy.Refused, true},
		{"authentication", 401, `{"error":"authentication required"}`, accountpolicy.Refused, true},
		{"credit", 402, `{"error":"insufficient credit"}`, accountpolicy.Refused, true},
		{"rate refusal", 429, `{"code":6004,"msg":"rate limit"}`, accountpolicy.Refused, true},
		{"generic rate", 429, `too many requests`, accountpolicy.Uncertain, false},
		{"request error", 400, `{"code":11128,"msg":"first message must be system"}`, accountpolicy.Refused, false},
		{"tool choice", 400, `{"code":11101,"msg":"invalid tool choice"}`, accountpolicy.Refused, false},
		{"tool history", 400, `{"code":11148,"msg":"incomplete tool history"}`, accountpolicy.Refused, false},
		{"structured request", 400, `{"error":{"type":"invalid_request_error","message":"bad body"}}`, accountpolicy.Refused, false},
		{"restriction", 403, `{"code":11140,"msg":"request illegal"}`, accountpolicy.Refused, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			class := wb.ClassifyResponse(tc.status, []byte(tc.body))
			got, retry := class.Delivery, class.AllowsRetry
			if got != tc.delivery || retry != tc.retry {
				t.Fatalf("delivery=%v retry=%t want=%v/%t", got, retry, tc.delivery, tc.retry)
			}
		})
	}
}

func TestExecutionWorkBuddyUncertainHTTPDoesNotReplay(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{500, `{"error":"server failure"}`}, {502, `bad gateway`}, {503, `service unavailable`},
		{503, `{"code":6004,"msg":"rate limit"}`}, {503, `{"code":14018,"msg":"credit exhausted"}`},
		{403, `unrecognized failure`}, {404, `not found`}, {429, `{"error":"too many requests"}`},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/%s/stream=%t", tc.status, tc.body, stream), func(t *testing.T) {
				calls := 0
				up := newFakeUpstream(t, func(string) (int, string, bool) { calls++; return tc.status, tc.body, false })
				p := testPoolWith(riskTestAccounts()...)
				h := newTestHandler(t, Config{Pool: p, Upstream: up, MaxRotate: 3})
				w := riskChatRequest(h, stream)
				unknown := 0
				for _, account := range p.List() {
					unknown += account.UnknownCharges
					if account.InFlight != 0 {
						t.Fatal("lease leaked")
					}
				}
				if calls != 1 || unknown != 1 {
					t.Fatalf("sends=%d unknown charges=%d", calls, unknown)
				}
				if (tc.status >= 500 || tc.status == http.StatusTooManyRequests) && w.Code != http.StatusServiceUnavailable {
					t.Fatalf("downstream status=%d", w.Code)
				}
			})
		}
	}
}

func TestExecutionWorkBuddyRejectionCreditIsSettledOnce(t *testing.T) {
	for _, credit := range []string{"0", "2.5"} {
		for _, wire := range []string{"http", "http-credit-refusal", "first-sse", "json200"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", credit, wire, stream), func(t *testing.T) {
					payload := fmt.Sprintf(`{"code":11140,"msg":"request illegal","usage":{"credit":%s}}`, credit)
					status, body, sse := http.StatusForbidden, payload, false
					wantStatus := http.StatusForbidden
					if wire == "http-credit-refusal" {
						status, wantStatus = http.StatusPaymentRequired, http.StatusPaymentRequired
						body = fmt.Sprintf(`{"code":14018,"msg":"credit exhausted","usage":{"credit":%s}}`, credit)
					} else if wire != "http" {
						status = http.StatusOK
					}
					if wire == "first-sse" {
						body, sse = "data: "+payload+"\n\n", true
					}
					calls := 0
					up := newFakeUpstream(t, func(string) (int, string, bool) { calls++; return status, body, sse })
					p := testPoolWith(riskTestAccounts()...)
					before := map[string]pool.BalanceRead{}
					for _, account := range p.List() {
						read, ok := p.BeginBalance(p.AuthByUID(account.UID))
						if !ok {
							t.Fatal("could not capture charge epoch")
						}
						before[account.UID] = read
					}
					h := newTestHandler(t, Config{Pool: p, Upstream: up, MaxRotate: 3})
					w := riskChatRequest(h, stream)
					spent, unknown, changed := 0.0, 0, 0
					for _, account := range p.List() {
						spent += account.EstimatedSpent
						unknown += account.UnknownCharges
						if account.InFlight != 0 {
							t.Fatal("lease leaked")
						}
						read, ok := p.BeginBalance(p.AuthByUID(account.UID))
						if !ok {
							t.Fatal("could not inspect charge epoch")
						}
						if read != before[account.UID] {
							changed++
						}
					}
					want := 0.0
					if credit == "2.5" {
						want = 2.5
					}
					if calls != 1 || unknown != 0 || spent != want || changed != 1 || w.Code != wantStatus {
						t.Fatalf("sends=%d unknown=%d spent=%v changed epochs=%d status=%d", calls, unknown, spent, changed, w.Code)
					}
				})
			}
		}
	}
}

func TestExecutionWorkBuddyRequestRefusalDoesNotBillUnknown(t *testing.T) {
	for _, payload := range []string{
		`{"code":11128,"msg":"first message must be system"}`,
		`{"code":11101,"msg":"invalid tool choice"}`,
		`{"code":11148,"msg":"incomplete tool history"}`,
		`{"error":{"type":"invalid_request_error","message":"invalid request body"}}`,
	} {
		t.Run(payload, func(t *testing.T) {
			calls := 0
			up := newFakeUpstream(t, func(string) (int, string, bool) { calls++; return http.StatusBadRequest, payload, false })
			p := testPoolWith(riskTestAccounts()...)
			h := newTestHandler(t, Config{Pool: p, Upstream: up, MaxRotate: 3})
			w := riskChatRequest(h, false)
			if calls != 1 || w.Code != http.StatusBadRequest {
				t.Fatalf("sends=%d status=%d", calls, w.Code)
			}
			for _, account := range p.List() {
				if account.UnknownCharges != 0 || account.InFlight != 0 {
					t.Fatalf("refusal state=%+v", account)
				}
			}
		})
	}
}
