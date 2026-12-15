package raccoon

import (
	"encoding/base64"
	"io"
	"strings"
	"testing"
	"time"
)

func TestRaccoonErrorsAndRedaction(t *testing.T) {
	for _, tt := range []struct {
		status     int
		body, code string
	}{
		{429, `{"error":{"code":"user_model_rate_limited"}}`, "model_rate_limited"},
		{429, `{"error":{"code":200109,"message":"sensitive"}}`, "account_restricted"},
		{200, `{"code":"200108"}`, "account_restricted"},
		{401, `{}`, "authorization_required"},
		{402, `{}`, "insufficient_balance"},
		{400, `{"message":"unrelated number 200109"}`, "invalid_request"},
	} {
		f := Classify(tt.status, []byte(tt.body), "120")
		if f.Error() != tt.code || f.RetryAt <= time.Now().Unix() {
			t.Fatal(f)
		}
	}
}
func TestRaccoonStreamRejectsMalformedEchoAndLateErrors(t *testing.T) {
	first := "data: " + `{"model":"native","choices":[{"delta":{"reasoning_content":"step","tool_calls":[{"index":0}]}}]}` + "\n\n"
	for _, tt := range []struct{ suffix, code string }{
		{"data: " + `{"error":{"code":"user_model_rate_limited","message":"sensitive"}}` + "\n\n", "model_rate_limited"},
		{"data: " + `{"model":"wrong","choices":[{"delta":{"content":"sensitive"}}]}` + "\n\n", "model_echo_mismatch"},
		{"data: " + `{"choices":[{"delta":{"content":"sensitive"}}]}` + "\n\n", "model_echo_missing"},
		{"", "incomplete_upstream_stream"}, {"data: not-json\n\n", "invalid_upstream_stream"},
		{"data: [DONE]\n\n", ""},
	} {
		s, e := NewStream(strings.NewReader(first+tt.suffix), "native")
		if e != nil {
			t.Fatal(e)
		}
		raw, e := io.ReadAll(s)
		if e != nil {
			t.Fatal(e)
		}
		text := string(raw)
		if strings.Contains(text, "sensitive") || !strings.Contains(text, "raccoon/native") || !strings.Contains(text, "tool_calls") || !strings.Contains(text, "reasoning_content") {
			t.Fatal("unexpected content")
		}
		if tt.code == "" {
			if s.Failure != nil {
				t.Fatal(s.Failure)
			}
		} else if s.Failure == nil || s.Failure.Code != tt.code || strings.Contains(text, "[DONE]") {
			t.Fatal("missing stream error", tt.code)
		}
	}
}
func TestRaccoonFirstFrameRequiresModel(t *testing.T) {
	for _, frame := range []string{
		`{"choices":[{"delta":{"content":"unverified"}}]}`,
		`{"model":null,"choices":[]}`,
		`{"model":123,"choices":[]}`,
		`{"model":"  ","choices":[]}`,
		`{"model":"","usage":{"completion_tokens":1}}`,
	} {
		stream, err := NewStream(strings.NewReader("data: "+frame+"\n\ndata: [DONE]\n\n"), "native")
		if stream != nil || err == nil || err.Error() != "model_echo_missing" {
			t.Fatalf("frame without a verified model escaped: %v", err)
		}
	}
}

func TestRaccoonClaims(t *testing.T) {
	now := time.Unix(100, 0)
	for _, tc := range []struct {
		payload string
		err     error
	}{
		{`{"sub":123,"iss":"xiaohuanxiong.com/iam","exp":101}`, nil},
		{`{"uid":"123","iss":"https://xiaohuanxiong.com/iam","exp":101}`, nil},
		{`{"sub":"user","iss":"xiaohuanxiong.com/iam","exp":99}`, ErrExpired},
		{`{"sub":"user","iss":"other","exp":101}`, ErrCredential},
		{`{"iss":"xiaohuanxiong.com/iam","exp":101}`, ErrCredential},
	} {
		c := Credential{AccessToken: "mock." + base64.RawURLEncoding.EncodeToString([]byte(tc.payload)) + ".test"}
		_, _, err := c.Identity(now)
		if err != tc.err {
			t.Fatal("unexpected validation outcome", err)
		}
	}
}

func TestRaccoonExportUIDClaims(t *testing.T) {
	for _, tc := range []struct {
		claims, exported, subject, metadata string
		valid                               bool
	}{
		{`"sub":"pu-profile"`, `"123"`, "pu-profile", "123", true},
		{`"sub":"pu-profile"`, `123`, "pu-profile", "123", true},
		{`"sub":"pu-profile","uid":123`, `"123"`, "pu-profile", "123", true},
		{`"sub":"pu-profile","uid":"123"`, `456`, "pu-profile", "", false},
		{`"sub":"pu-profile","uid":false`, `123`, "pu-profile", "", false},
		{`"sub":"pu-profile"`, `"pu-other"`, "pu-profile", "", false},
		{`"sub":"pu-profile"`, `"pu-profile"`, "pu-profile", "", true},
		{`"sub":123`, `"456"`, "123", "", false},
		{`"uid":123`, `123`, "123", "123", true},
		{`"uid":"123"`, `456`, "123", "", false},
		{`"sub":"pu-profile"`, `null`, "pu-profile", "", false},
		{`"sub":"pu-profile"`, `"0"`, "pu-profile", "", false},
		{`"sub":"pu-profile"`, `-1`, "pu-profile", "", false},
		{`"sub":"pu-profile"`, `1.5`, "pu-profile", "", false},
		{`"sub":"pu-profile"`, `" 123"`, "pu-profile", "", false},
	} {
		raw := `{"iss":"xiaohuanxiong.com/iam","exp":101,` + tc.claims + `}`
		c := Credential{AccessToken: "mock." + base64.RawURLEncoding.EncodeToString([]byte(raw)) + ".test"}
		id, exp, uid, err := c.ImportIdentity(time.Unix(100, 0), []byte(tc.exported))
		if (err == nil) != tc.valid || id != AccountID(tc.subject) || exp != 101 || uid != tc.metadata {
			t.Errorf("unexpected identity for %s / %s: %v", tc.claims, tc.exported, err)
		}
	}
}
