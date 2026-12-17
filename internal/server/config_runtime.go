package server

import (
	"sort"
	"time"
)

// applyRuntimeUpstreamTimeouts 把超时变更推到 upstream Client。
// 三个值只有请求里显式给出的才动；未给的保持 Client 当前值。
// Client 侧 SetStreamPolicy/HTTP.Timeout 自带并发安全（或经锁），
// 已在途请求不受影响——它们的看门狗建立时已取好策略副本。
func (h *Handler) applyRuntimeUpstreamTimeouts(p *upstreamPatch, updated map[string]any) {
	if p == nil {
		return
	}
	if h.cfg.SetUpstreamTimeouts == nil || h.cfg.Upstream == nil {
		return
	}
	// 读取 Client 当前值做基准：未显式给出的字段沿用现状而不是重置默认。
	cur := h.cfg.Upstream.RequestPolicy(true)     // 流式策略
	curReq := h.cfg.Upstream.RequestPolicy(false) // 非流式 = HTTP.Timeout
	total := int(cur.Total / time.Second)
	idle := int(cur.Idle / time.Second)
	reqSecs := int(curReq.Total / time.Second)
	if p.TimeoutSeconds != nil {
		reqSecs = *p.TimeoutSeconds
		updated["timeout_seconds"] = reqSecs
	}
	if p.StreamTimeoutSeconds != nil {
		total = *p.StreamTimeoutSeconds
		updated["stream_timeout_seconds"] = total
	}
	if p.StreamIdleSeconds != nil {
		idle = *p.StreamIdleSeconds
		updated["stream_idle_seconds"] = idle
	}
	h.cfg.SetUpstreamTimeouts(reqSecs, total, idle)
}

// applyRuntimeFeatures 把 WebUI 保存的特性开关/费率推到运行时状态：
// handler 本地副本（passthrough/responsesOff/creditPolicy）+ upstream Client
// （脱敏、Codex/DSH 改写）。返回实际生效的值供前端回显确认。
func (h *Handler) applyRuntimeFeatures(features *featuresPatch, billing *billingPatch) map[string]any {
	h.featuresMu.Lock()
	defer h.featuresMu.Unlock()
	updated := map[string]any{}
	if features != nil {
		if features.Passthrough != nil {
			h.passthrough = *features.Passthrough
			updated["passthrough"] = *features.Passthrough
		}
		if features.ResponsesAPI != nil {
			h.responsesOff = !*features.ResponsesAPI
			updated["responses_api"] = *features.ResponsesAPI
		}
		if features.AnthropicAPI != nil {
			h.anthropicAPI = *features.AnthropicAPI
			updated["anthropic_api"] = *features.AnthropicAPI
		}
		if features.AnthropicStrictDowngrade != nil {
			h.anthropicStrictDowngrade = *features.AnthropicStrictDowngrade
			updated["anthropic_strict_downgrade"] = *features.AnthropicStrictDowngrade
		}
		if features.SanitizeBlacklistFingerprints != nil {
			if h.sanitizeHooks.setSanitize != nil {
				h.sanitizeHooks.setSanitize(*features.SanitizeBlacklistFingerprints)
			} else {
				updated["sanitize_blacklist_fingerprints_restart_required"] = true
			}
			updated["sanitize_blacklist_fingerprints"] = *features.SanitizeBlacklistFingerprints
		}
		if features.CodexCompat != nil {
			if h.sanitizeHooks.setCodex != nil {
				h.sanitizeHooks.setCodex(*features.CodexCompat)
			} else {
				updated["codex_compat_restart_required"] = true
			}
			updated["codex_compat"] = *features.CodexCompat
		}
		if features.DSHCompat != nil {
			if h.sanitizeHooks.setDSH != nil {
				h.sanitizeHooks.setDSH(*features.DSHCompat)
			} else {
				updated["dsh_compat_restart_required"] = true
			}
			updated["dsh_compat"] = *features.DSHCompat
		}
		if h.cfg.PromptGuard != nil && (features.DSHCompat != nil || features.CodexCompat != nil || features.SanitizeBlacklistFingerprints != nil) {
			h.cfg.PromptGuard.Invalidate()
		}
	}
	if billing != nil {
		if billing.InputCreditsPer1KTokens != nil {
			h.creditPolicy.InputPer1K = *billing.InputCreditsPer1KTokens
			updated["input_credits_per_1k_tokens"] = *billing.InputCreditsPer1KTokens
		}
		if billing.OutputCreditsPer1KTokens != nil {
			h.creditPolicy.OutputPer1K = *billing.OutputCreditsPer1KTokens
			updated["output_credits_per_1k_tokens"] = *billing.OutputCreditsPer1KTokens
		}
		if billing.CachedInputCreditsPer1KTokens != nil {
			h.creditPolicy.CachedInputPer1K = *billing.CachedInputCreditsPer1KTokens
			updated["cached_input_credits_per_1k_tokens"] = *billing.CachedInputCreditsPer1KTokens
		}
	}
	return updated
}

func normalizeScheduleHours(hours []int) ([]int, bool) {
	if len(hours) == 0 {
		return nil, false
	}
	seen := make(map[int]struct{}, len(hours))
	out := make([]int, 0, len(hours))
	for _, hour := range hours {
		if hour < 0 || hour > 23 {
			return nil, false
		}
		if _, exists := seen[hour]; exists {
			continue
		}
		seen[hour] = struct{}{}
		out = append(out, hour)
	}
	sort.Ints(out)
	return out, true
}
