package codearts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type ErrorKind string
type ErrorAction string
type ErrorScope string

const (
	KindInvalidRequest     ErrorKind = "invalid_request"
	KindOAuthSession       ErrorKind = "oauth_session_invalid"
	KindIdentityUnverified ErrorKind = "identity_unverified"
	KindTransport          ErrorKind = "transport"
	KindProtocol           ErrorKind = "protocol"
	KindTimeout            ErrorKind = "preflight_timeout"
	KindCanceled           ErrorKind = "canceled"
	KindAuthExpired        ErrorKind = "auth_expired"
	KindReauthenticate     ErrorKind = "reauthenticate"
	KindDPoPBinding        ErrorKind = "dpop_binding"
	KindSignature          ErrorKind = "signature"
	KindQueue              ErrorKind = "queue"
	KindRateLimit          ErrorKind = "rate_limit"
	KindModelPermission    ErrorKind = "model_permission"
	KindDailyQuota         ErrorKind = "daily_quota"
	KindFunds              ErrorKind = "insufficient_funds"
	KindForbidden          ErrorKind = "forbidden"
	KindUpstream           ErrorKind = "upstream"

	ActionNone           ErrorAction = "none"
	ActionRefresh        ErrorAction = "refresh"
	ActionReauthenticate ErrorAction = "reauthenticate"
	ActionWait           ErrorAction = "wait"
	ActionFixRequest     ErrorAction = "fix_request"
	ActionRecoverBinding ErrorAction = "recover_binding"
	ActionUnknown        ErrorAction = "unknown_result"

	ScopeRequest      ErrorScope = "request"
	ScopeAccount      ErrorScope = "account"
	ScopeAccountModel ErrorScope = "account_model"
)

// Error contains only approved diagnostic fields, never a URL, upstream body,
// arbitrary upstream message, transport error, refresh token, or DPoP material.
// UnknownResult means a rotating-token caller must recover, never blindly replay.
type Error struct {
	Kind          ErrorKind
	HTTPStatus    int
	Code          string
	Action        ErrorAction
	Scope         ErrorScope
	UnknownResult bool
}

func (e *Error) Error() string {
	return fmt.Sprintf("codearts: %s (http=%d code=%s)", e.Kind, e.HTTPStatus, e.Code)
}

type ErrorClass struct {
	Kind          ErrorKind
	HTTPStatus    int
	Code          string
	Action        ErrorAction
	Scope         ErrorScope
	UnknownResult bool
}

func Classify(err error) ErrorClass {
	if err == nil {
		return ErrorClass{Action: ActionNone, Scope: ScopeRequest}
	}
	var failure *Error
	if errors.As(err, &failure) {
		return ErrorClass{failure.Kind, failure.HTTPStatus, failure.Code, failure.Action, failure.Scope, failure.UnknownResult}
	}
	if errors.Is(err, context.Canceled) {
		return ErrorClass{Kind: KindCanceled, Action: ActionNone, Scope: ScopeRequest}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrorClass{Kind: KindTimeout, Action: ActionWait, Scope: ScopeRequest}
	}
	return ErrorClass{Kind: KindUpstream, Action: ActionNone, Scope: ScopeRequest}
}

// ParseStreamError classifies one SSE data payload (without the "data:" prefix)
// at any point in a stream. Adapters must replace late upstream error frames
// with these safe fields, terminate output, and never replay after visible data.
// Ordinary completion payloads and [DONE] return nil.
func ParseStreamError(raw []byte) error {
	if failure := responseError(200, raw); failure != nil {
		return failure
	}
	return nil
}

func localError(kind ErrorKind) *Error {
	action := ActionNone
	scope := ScopeRequest
	if kind == KindInvalidRequest {
		action = ActionFixRequest
	}
	if kind == KindAuthExpired {
		action = ActionRefresh
		scope = ScopeAccount
	}
	if kind == KindReauthenticate {
		action = ActionReauthenticate
		scope = ScopeAccount
	}
	if kind == KindDPoPBinding {
		action = ActionRecoverBinding
		scope = ScopeAccount
	}
	return &Error{Kind: kind, Action: action, Scope: scope}
}

// classifyResponse inspects messages only locally for known categories. It
// deliberately does not retain or expose those messages in Error.
func classifyResponse(status int, code, message string) *Error {
	lower := strings.ToLower(code + " " + message)
	e := &Error{Kind: KindUpstream, HTTPStatus: status, Code: safeCode(code), Action: ActionNone, Scope: ScopeRequest}
	switch {
	case strings.Contains(lower, "invaliddpopheader"), strings.Contains(lower, "invalid_dpop_proof"),
		strings.Contains(lower, "invalid_client"), strings.Contains(lower, "invalid client id"):
		e.Kind, e.Action, e.Scope = KindDPoPBinding, ActionRecoverBinding, ScopeAccount
	case strings.Contains(lower, "expiredrefreshtoken"), strings.Contains(lower, "refresh token has been used"),
		strings.Contains(lower, "has been used"), strings.Contains(lower, "invalid_grant"):
		e.Kind, e.Action, e.Scope = KindReauthenticate, ActionReauthenticate, ScopeAccount
	case strings.Contains(lower, "signaturedoesnotmatch"), strings.Contains(lower, "signature mismatch"),
		strings.Contains(lower, "invalidsignature"), strings.Contains(lower, "content-sha256"), strings.Contains(lower, "body hash"):
		e.Kind, e.Action = KindSignature, ActionFixRequest
	case code == "TM.000010051" || strings.EqualFold(code, "InferHub.002002009") ||
		strings.Contains(lower, "model is not registered") || strings.Contains(lower, "benefit not found"):
		e.Kind, e.Scope = KindModelPermission, ScopeAccountModel
	case code == "TM.00001041" || strings.Contains(lower, "queue full") || strings.Contains(lower, "concurrent limit"):
		e.Kind, e.Action, e.Scope = KindQueue, ActionWait, ScopeAccount
	case strings.Contains(lower, "daily quota") || strings.Contains(lower, "daily limit"):
		e.Kind, e.Action, e.Scope = KindDailyQuota, ActionWait, ScopeAccount
	case strings.Contains(lower, "insufficient") && (strings.Contains(lower, "balance") || strings.Contains(lower, "fund")):
		e.Kind, e.Scope = KindFunds, ScopeAccount
	case strings.EqualFold(code, "InferHub.001001020") || strings.HasPrefix(strings.ToLower(code), "inferhub.001001020.") || strings.Contains(lower, "request model is not multimodal"):
		e.Kind, e.Action, e.Code = KindInvalidRequest, ActionFixRequest, "codearts_model_not_multimodal"
	case strings.EqualFold(code, "InferHub.001001046") || strings.HasPrefix(strings.ToLower(code), "inferhub.001001046.") || strings.Contains(lower, "multimodal content incorrect"):
		e.Kind, e.Action, e.Code = KindInvalidRequest, ActionFixRequest, "codearts_invalid_image"
	case strings.EqualFold(code, "InferHub.001001005") || strings.Contains(lower, "request param is invalid"):
		e.Kind, e.Action = KindInvalidRequest, ActionFixRequest
	// An HTTP 401 can originate from a gateway or WAF. Only an explicit token
	// expiry allows callers to consume a rotating refresh token.
	case strings.Contains(lower, "token expired") || strings.Contains(lower, "expiredtoken"):
		e.Kind, e.Action, e.Scope = KindAuthExpired, ActionRefresh, ScopeAccount
	case status == 429 || strings.Contains(lower, "tpm limit"):
		e.Kind, e.Action, e.Scope = KindRateLimit, ActionWait, ScopeAccount
	case status == 403:
		e.Kind, e.Scope = KindForbidden, ScopeAccount
	}
	return e
}

// Only recognized code grammars and fixed OAuth names are safe to expose. A
// hostile error_code cannot turn an Error string into a secret exfiltration.
func safeCode(code string) string {
	switch code {
	case "invalid_grant", "invalid_client", "invalid_request", "InvalidDPoPHeader", "ExpiredRefreshToken", "SignatureDoesNotMatch":
		return code
	}
	parts := strings.Split(code, ".")
	if len(parts) != 2 || (parts[0] != "TM" && parts[0] != "APIG" && !strings.EqualFold(parts[0], "InferHub")) || len(parts[1]) < 3 || len(parts[1]) > 16 {
		return ""
	}
	for _, r := range parts[1] {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return code
}

func jsonText(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case json.Number:
		return string(v)
	}
	return ""
}

// responseError handles both HTTP rejections and HTTP-200 business/SSE errors.
// Ordinary completion chunks containing choices are not errors.
func responseError(status int, body []byte) *Error {
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	var obj map[string]any
	if decoder.Decode(&obj) != nil {
		if status < 200 || status >= 300 {
			return classifyResponse(status, "", "")
		}
		return nil
	}
	code := jsonText(obj["error_code"])
	message := jsonText(obj["error_msg"])
	hasError := (code != "" && code != "0" && code != "200" && code != "success") || message != ""
	if nested, ok := obj["error"].(map[string]any); ok {
		hasError = true
		if code == "" {
			code = jsonText(nested["code"])
		}
		if message == "" {
			message = jsonText(nested["message"])
		}
	} else if text := jsonText(obj["error"]); text != "" {
		hasError = true
		if code == "" {
			code = text
		}
	}
	if code == "" {
		code = jsonText(obj["code"])
	}
	if message == "" {
		message = jsonText(obj["message"])
	}
	if message == "" {
		message = jsonText(obj["msg"])
	}
	if code != "" && code != "0" && code != "200" && code != "success" {
		hasError = true
	}
	if hasError || status < 200 || status >= 300 {
		return classifyResponse(status, code, message)
	}
	return nil
}
