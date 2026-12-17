package server

import (
	"encoding/json"
	"os"
	"time"
	"workbuddy2api/internal/settings"
	"workbuddy2api/internal/settings/bodylimit"
)

// These DTOs contain only public configuration fields. They never embed the
// persisted Document, SMS Settings, credentials, paths or the startup Config.
type configFieldMetadata struct {
	Apply                      string   `json:"apply"`
	SavedSource                string   `json:"saved_source"`
	EffectiveSource            string   `json:"effective_source"`
	StartupEnvironment         []string `json:"startup_environment,omitempty"`
	EnvironmentOverridePresent bool     `json:"environment_override_present"`
}

func configMetadata() map[string]configFieldMetadata {
	fields := map[string]configFieldMetadata{
		"max_request_body":        {Apply: "next_request", StartupEnvironment: []string{"WB2A_MAX_REQUEST_BODY_MB", "WB2A_MAX_REQUEST_BODY_MIB"}},
		"upstream":                {Apply: "callback_or_restart", StartupEnvironment: []string{"WB2A_TIMEOUT_SECONDS", "WB2A_STREAM_TIMEOUT_SECONDS", "WB2A_STREAM_IDLE_SECONDS"}},
		"features":                {Apply: "next_request_or_callback", StartupEnvironment: []string{"WB2A_SANITIZE_FINGERPRINTS", "WB2A_PASSTHROUGH", "WB2A_RESPONSES_API", "WB2A_ANTHROPIC_API", "WB2A_ANTHROPIC_STRICT_DOWNGRADE"}},
		"billing":                 {Apply: "next_request", StartupEnvironment: []string{"WB2A_INPUT_CREDITS_PER_1K", "WB2A_OUTPUT_CREDITS_PER_1K", "WB2A_CACHED_INPUT_CREDITS_PER_1K"}},
		"schedule":                {Apply: "callback_or_restart"},
		"autoenroll_growth_tasks": {Apply: "restart"},
		"sms":                     {Apply: "validated_callback_or_restart"},
		"autoenroll":              {Apply: "callback_or_restart"},
		"request_log_retention":   {Apply: "callback_or_restart"},
		"response_history":        {Apply: "next_request_remote_may_be_pending"},
		"growth_concurrency":      {Apply: "next_admission"},
	}
	for key, field := range fields {
		field.SavedSource = "file_or_default"
		field.EffectiveSource = "observed_runtime_when_available"
		for _, env := range field.StartupEnvironment {
			if os.Getenv(env) != "" {
				field.EnvironmentOverridePresent = true
			}
		}
		fields[key] = field
	}
	return fields
}

func (h *Handler) savedConfigViewLocked(c configSnapshot, doc settings.Document) map[string]any {
	var body struct {
		MB     *int `json:"max_request_body_mb"`
		Legacy *int `json:"max_request_body_mib"`
	}
	raw, _ := json.Marshal(doc)
	_ = json.Unmarshal(raw, &body)
	mb := bodylimit.DefaultMB
	if value := bodylimit.Select(body.MB, body.Legacy); value != nil {
		if normalized, err := bodylimit.ConfigMB(*value); err == nil {
			mb = normalized
		}
	}
	return map[string]any{
		"max_request_body": map[string]int{"mb": mb}, "schedule": c.Schedule,
		"features": c.Features, "billing": c.Billing, "upstream": c.Upstream,
		"request_log_retention": map[string]int{"days": c.RetentionDays, "rows": c.RetentionRows},
	}
}

// Only include values that can actually be observed in this process. A missing
// callback must not make a saved value appear successfully hot-applied.
func (h *Handler) effectiveConfigViewLocked() map[string]any {
	h.featuresMu.RLock()
	features := map[string]bool{"passthrough": h.passthrough, "responses_api": !h.responsesOff,
		"anthropic_api": h.anthropicAPI, "anthropic_strict_downgrade": h.anthropicStrictDowngrade}
	billing := map[string]float64{"input_credits_per_1k_tokens": h.creditPolicy.InputPer1K,
		"output_credits_per_1k_tokens": h.creditPolicy.OutputPer1K, "cached_input_credits_per_1k_tokens": h.creditPolicy.CachedInputPer1K}
	bodyMB := h.maxRequestBody / bodylimit.BytesPerMB
	h.featuresMu.RUnlock()
	out := map[string]any{"features": features, "billing": billing, "max_request_body": map[string]int{"mb": bodyMB},
		"response_history": h.currentResponseHistoryPolicy(), "growth_concurrency": h.cfg.GrowthBudget.Current()}
	if h.cfg.Upstream != nil {
		stream, request := h.cfg.Upstream.RequestPolicy(true), h.cfg.Upstream.RequestPolicy(false)
		out["upstream"] = map[string]int{"timeout_seconds": int(request.Total / time.Second),
			"stream_timeout_seconds": int(stream.Total / time.Second), "stream_idle_seconds": int(stream.Idle / time.Second)}
	}
	if h.cfg.AutoEnroll != nil {
		mb, fails := h.cfg.AutoEnroll.Limits()
		out["autoenroll"] = map[string]any{"min_balance": mb, "consecutive_fails": fails, "retry_delay_seconds": int(h.cfg.AutoEnroll.RetryDelay() / time.Second)}
	}
	return out
}
