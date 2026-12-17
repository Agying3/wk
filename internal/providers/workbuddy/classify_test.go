package workbuddy

import (
	"testing"
	"workbuddy2api/internal/upstream"
)

func TestResponseClassKeepsDeterministicAndWAFBoundaries(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		kind   upstream.ErrKind
		waf    bool
	}{
		{400, `{"code":11128,"message":"request illegal"}`, upstream.ErrClient, false},
		{403, `{"code":11140,"message":"request illegal"}`, upstream.ErrAccountDisabled, false},
		{403, `{"code":11140,"message":"content review failed"}`, upstream.ErrRiskFlag, false},
		{403, `{"code":11141,"message":"request illegal"}`, upstream.ErrClient, false},
		{403, `<html>blocked by edge</html>`, upstream.ErrClient, true},
		{401, `{"message":"unauthorized"}`, upstream.ErrUnauthorized, false},
	} {
		got := ClassifyResponse(tc.status, []byte(tc.body))
		if got.Kind != tc.kind || got.WAF != tc.waf {
			t.Fatalf("response classification=%+v wanted kind=%v waf=%t", got, tc.kind, tc.waf)
		}
	}
}
