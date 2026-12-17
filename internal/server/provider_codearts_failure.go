package server

import (
	"context"
	"errors"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/providers/codearts"
)

// Keep the safe public error projection with the CodeArts adapter. This is also
// reused by its existing management endpoints through codeArtsFailure.
func classifyCodeArtsFailure(err error) (int, string, string) {
	switch {
	case errors.Is(err, codeartsruntime.ErrEntitlements):
		return 409, "codearts_entitlements_verification_required", "CodeArts entitlement status or operation requires explicit verification"
	case errors.Is(err, codeartsruntime.ErrNotFound):
		return 404, "codearts_account_not_found", "CodeArts account not found"
	case errors.Is(err, codeartsruntime.ErrDuplicate):
		return 409, "codearts_duplicate_account", "CodeArts account is already registered"
	case errors.Is(err, codeartsruntime.ErrBusy):
		return 429, "codearts_busy", "CodeArts account is busy; retry later"
	case errors.Is(err, codeartsruntime.ErrModels):
		return 400, "codearts_model_not_permitted", "CodeArts model or request capability is not permitted"
	case errors.Is(err, codeartsruntime.ErrModelDiscovery):
		return 502, "codearts_model_discovery_unavailable", "CodeArts model catalog could not be refreshed; previous models are retained"
	case errors.Is(err, codeartsruntime.ErrLogin):
		return 400, "codearts_login_invalid", "CodeArts authorization session or callback is invalid; start a new authorization"
	case errors.Is(err, codeartsruntime.ErrRefreshUncertain):
		return 503, "codearts_refresh_uncertain", "CodeArts refresh requires recovery or reauthorization"
	case errors.Is(err, context.Canceled):
		return 499, "request_cancelled", "request cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return 504, "codearts_timeout", "CodeArts request timed out"
	case errors.Is(err, codeartsruntime.ErrAuthority), errors.Is(err, codeartsruntime.ErrCredential), errors.Is(err, codeartsruntime.ErrUnavailable), errors.Is(err, codeartsruntime.ErrClosed):
		return 503, "codearts_unavailable", "CodeArts runtime or secure credential is unavailable"
	}
	c := codearts.Classify(err)
	switch c.Code {
	case "codearts_model_not_multimodal":
		return 400, c.Code, "The selected CodeArts model does not support image input; choose a vision-capable model"
	case "codearts_invalid_image":
		return 400, c.Code, "CodeArts images require a valid HTTP(S) URL or PNG, JPEG, GIF or WebP Base64 data URL; file_id references are not supported"
	case "codearts_unsupported_content":
		return 400, c.Code, "CodeArts supports text, image inputs and native tools; audio, video and file inputs are not supported"
	}
	status := 502
	if c.Kind == codearts.KindInvalidRequest {
		status = 400
	}
	if c.Kind == codearts.KindTimeout {
		status = 504
	}
	if c.Kind == codearts.KindQueue || c.Kind == codearts.KindRateLimit {
		status = 429
	}
	code := "codearts_" + string(c.Kind)
	if c.Code != "" {
		code = c.Code
	}
	return status, code, "CodeArts upstream rejected or could not complete the request"
}
