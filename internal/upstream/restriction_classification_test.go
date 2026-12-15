package upstream

import (
	"net/http"
	"testing"
)

func TestAccountRestrictionEnvelopeClassification(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		kind   ErrKind
		stop   bool
	}{
		{"request_illegal", 403, `{"code":11140,"msg":"REQUEST ILLEGAL"}`, ErrAccountDisabled, true},
		{"nested_string", 403, `{"error":{"data":{"code":"11140","message":"request illegal"}}}`, ErrAccountDisabled, true},
		{"zh_account", 403, `{"code":11140,"displayMsg":{"zh":"账号存在异常行为，已被限制使用"}}`, ErrAccountDisabled, true},
		{"zh_alternative", 200, `{"code":11140,"msg":"您的账户因异常活动已被限制使用"}`, ErrAccountDisabled, true},
		{"english", 200, `{"error":{"code":11140,"message":"Your account has been restricted due to unusual activity"}}`, ErrAccountDisabled, true},
		{"provider_limit", 403, `{"code":11140,"msg":"request illegal","displayMsg":{"en":"The model provider is rate-limiting requests."}}`, ErrSoftRate, false},
		{"provider_limit_200", 200, `{"code":"11140","message":"The model provider is rate limiting requests."}`, ErrSoftRate, false},
		{"request_rejection", 403, `{"code":11128,"msg":"request illegal"}`, ErrClient, false},
		{"generic_review", 403, `{"code":11140,"msg":"content failed safety review"}`, ErrRiskFlag, false},
		{"model_restricted", 403, `{"code":11140,"msg":"该模型已被限制使用"}`, ErrRiskFlag, false},
		{"code_only_success", 200, `{"code":11140}`, ErrNone, false},
		{"assistant_text", 200, `{"choices":[{"delta":{"content":"{\"code\":11140,\"msg\":\"request illegal\"}"}}]}`, ErrNone, false},
		{"tool_arguments", 200, `{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"code\":11140,\"msg\":\"request illegal\"}"}}]}}]}`, ErrNone, false},
		{"content_not_envelope", 403, `{"code":11140,"choices":[{"message":{"content":"request illegal"}}]}`, ErrRiskFlag, false},
		{"message_without_code", 403, `{"msg":"request illegal"}`, ErrClient, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.status, tc.body); got != tc.kind {
				t.Fatalf("Classify=%s want=%s", got, tc.kind)
			}
			if got := IsAccountRestriction(tc.body); got != tc.stop {
				t.Fatalf("stop=%t want=%t", got, tc.stop)
			}
		})
	}
}

func TestWAFRequiresUnstructuredForbiddenResponse(t *testing.T) {
	for _, tc := range []struct {
		body string
		waf  bool
	}{
		{"", true},
		{" \r\n ", true},
		{"<html><title>403 Forbidden</title></html>", true},
		{"Forbidden", true},
		{`{"code":11128,"msg":"request illegal"}`, false},
		{`{"error":{"message":"Forbidden"}}`, false},
		{`{"code":0,"msg":"Forbidden"}`, false},
		{`{"msg":"Forbidden"}`, false},
		{`{"code":11140`, false},
		{`[]`, false},
		{`null`, false},
		{`"Forbidden"`, false},
		{"data: {\"error\":{\"message\":\"Forbidden\"}}\n\n", false},
	} {
		if got := IsWAFBlock(http.StatusForbidden, []byte(tc.body)); got != tc.waf {
			t.Errorf("IsWAFBlock(%q)=%t want=%t", tc.body, got, tc.waf)
		}
		if IsWAFBlock(http.StatusBadGateway, []byte(tc.body)) {
			t.Errorf("non-403 misclassified as WAF: %q", tc.body)
		}
	}
}
