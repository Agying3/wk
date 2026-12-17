package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"workbuddy2api/internal/haozhuma"
	"workbuddy2api/internal/settings/bodylimit"
)

type configSnapshot struct {
	Schedule struct {
		CheckinHours   []int `json:"checkin_hours"`
		KeepaliveHours []int `json:"keepalive_hours"`
		TravelHours    []int `json:"travel_hours"`
		ActivityHours  []int `json:"activity_hours"`
		BlackcatHours  []int `json:"blackcat_hours"`
		// *Enabled 开关：老配置未写 = 启用，前端表单需要 true 初值。
		CheckinEnabled        *bool `json:"checkin_enabled"`
		TravelEnabled         *bool `json:"travel_enabled"`
		ActivityEnabled       *bool `json:"activity_enabled"`
		KeepaliveEnabled      *bool `json:"keepalive_enabled"`
		BlackcatEnabled       *bool `json:"blackcat_enabled"`
		AutoenrollGrowthTasks bool  `json:"autoenroll_growth_tasks"`
	} `json:"schedule"`
	Region string `json:"region"`
	// Features/Billing 是 WebUI 可改的运行时开关与费率（第一批：
	// 布尔开关和估算系数，读时生效）。凭据/路径/存储类配置仍只能改文件。
	// responses_api 默认开：老配置文件里没有该字段时 unmarshal 得到
	// 零值 false，必须在解码前预置 true。
	Features struct {
		SanitizeBlacklistFingerprints bool `json:"sanitize_blacklist_fingerprints"`
		Passthrough                   bool `json:"passthrough"`
		CodexCompat                   bool `json:"codex_compat"`
		DSHCompat                     bool `json:"dsh_compat"`
		ResponsesAPI                  bool `json:"responses_api"`
		AnthropicAPI                  bool `json:"anthropic_api"`
		AnthropicStrictDowngrade      bool `json:"anthropic_strict_downgrade"`
	} `json:"features"`
	Billing struct {
		InputCreditsPer1KTokens       float64 `json:"input_credits_per_1k_tokens"`
		OutputCreditsPer1KTokens      float64 `json:"output_credits_per_1k_tokens"`
		CachedInputCreditsPer1KTokens float64 `json:"cached_input_credits_per_1k_tokens"`
	} `json:"billing"`
	// Upstream 超时（WebUI 可改；秒）。老配置没有该节时显示默认值。
	Upstream struct {
		TimeoutSeconds       int `json:"timeout_seconds"`
		StreamTimeoutSeconds int `json:"stream_timeout_seconds"`
		StreamIdleSeconds    int `json:"stream_idle_seconds"`
	} `json:"upstream"`
	// SMS 豪猪接码配置（WebUI「自动加号」页）。sid/author/uid/isp 是
	// 明文回显（非凭据）；user/token 做脱敏、pass/token 只回"有没有"。
	SMS struct {
		Haozhuma haozhuma.Settings `json:"haozhuma"`
	} `json:"sms"`
	// AutoEnroll 任务控制参数（WebUI「高级设置」）。老配置没有该节时
	// 用当前 AutoEnroller 实例的生效值兜底回显（它包含环境变量/默认值）。
	AutoEnroll struct {
		MinBalance       *float64 `json:"min_balance"`
		ConsecutiveFails *int     `json:"consecutive_fails"`
		RetryDelaySecs   *int     `json:"retry_delay_seconds"`
	} `json:"autoenroll"`
	// 请求日志保留策略（WebUI 可改，运行时生效）。config.json 里是
	// 平级的 request_log_retention_days / _rows；对前端组装成嵌套
	// request_log_retention 对象（与 POST 补丁形状一致）。
	RetentionDays int `json:"request_log_retention_days"`
	RetentionRows int `json:"request_log_retention_rows"`
	// MaxRequestBodyMB 请求体大小上限（MB，WebUI 可改，运行时生效）。
	// config.json 里是平级的 max_request_body_mb；0 = 默认 8。
	MaxRequestBodyMB int `json:"max_request_body_mb"`
}
type adminConfigView struct {
	LegacyPromptCompatMigrated bool   `json:"legacy_prompt_compat_migrated"`
	Schedule                   any    `json:"schedule"`
	Region                     any    `json:"region"`
	Features                   any    `json:"features"`
	Billing                    any    `json:"billing"`
	Upstream                   any    `json:"upstream"`
	SMS                        any    `json:"sms"`
	AutoEnroll                 any    `json:"autoenroll"`
	Retention                  any    `json:"request_log_retention"`
	ResponseHistory            any    `json:"response_history"`
	ResponseHistoryStorage     string `json:"response_history_storage"`
	// MaxRequestBodyMB 对前端组装成嵌套对象（与 POST 补丁形状一致）。
	MaxRequestBody    any                            `json:"max_request_body"`
	GrowthConcurrency int                            `json:"growth_concurrency"`
	Saved             map[string]any                 `json:"saved"`
	Effective         map[string]any                 `json:"effective"`
	Metadata          map[string]configFieldMetadata `json:"metadata"`
	Persistence       map[string]any                 `json:"persistence"`
}

func (h *Handler) adminConfig(w http.ResponseWriter, r *http.Request) {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	if h.cfg.ConfigPath == "" {
		writeJSON(w, 200, map[string]any{"legacy_prompt_compat_migrated": h.legacyPromptMigrated()})
		return
	}
	raw, doc, err := h.readConfigDocumentLocked()
	if err != nil {
		writeConfigPersistenceError(w, err)
		return
	}
	// Reads filter queued UID removals too, even while owner reservation has
	// temporarily prevented persistence. Never present them as reusable UIDs.
	raw, err = doc.Bytes()
	if err != nil {
		writeConfigPersistenceError(w, err)
		return
	}
	var c configSnapshot
	c.Features.ResponsesAPI = true
	c.Upstream.TimeoutSeconds = 120
	c.Upstream.StreamIdleSeconds = 120
	// schedule 新时点/开关的回显默认：老配置未写时给前端默认值（与 Default() 一致）。
	if len(c.Schedule.TravelHours) == 0 {
		c.Schedule.TravelHours = []int{9, 21}
	}
	if len(c.Schedule.ActivityHours) == 0 {
		c.Schedule.ActivityHours = []int{10}
	}
	if len(c.Schedule.BlackcatHours) == 0 {
		c.Schedule.BlackcatHours = []int{23}
	}
	if c.Schedule.CheckinEnabled == nil {
		on := true
		c.Schedule.CheckinEnabled = &on
	}
	if c.Schedule.TravelEnabled == nil {
		on := true
		c.Schedule.TravelEnabled = &on
	}
	if c.Schedule.ActivityEnabled == nil {
		on := true
		c.Schedule.ActivityEnabled = &on
	}
	if c.Schedule.KeepaliveEnabled == nil {
		on := true
		c.Schedule.KeepaliveEnabled = &on
	}
	if c.Schedule.BlackcatEnabled == nil {
		on := true
		c.Schedule.BlackcatEnabled = &on
	}
	if json.Unmarshal(raw, &c) != nil {
		writeJSON(w, 500, map[string]string{"error": "invalid config"})
		return
	}
	c.SMS.Haozhuma = c.SMS.Haozhuma.Normalized()
	// 老配置里 stream_idle_seconds 用 -1 表示关闭：统一成 0（=关闭）给前端，
	// 避免输入框里出现负数。落盘时再翻译回 -1。
	if c.Upstream.StreamIdleSeconds < 0 {
		c.Upstream.StreamIdleSeconds = 0
	}
	// 保留策略：老配置（两个键都不存在）显示旧默认 1 万条，让前端表单
	// 有明确的初始值；双零（显式配了 0/0）同样按兜底语义回显默认值。
	if c.RetentionDays == 0 && c.RetentionRows == 0 {
		c.RetentionRows = 10000
	}
	saved := h.savedConfigViewLocked(c, doc)
	// 回显运行时的实际限制，包含环境变量、旧配置键与热更新结果。
	c.MaxRequestBodyMB = h.currentMaxRequestBody() / bodylimit.BytesPerMB
	h.featuresMu.RLock()
	c.Features.AnthropicAPI = h.anthropicAPI
	c.Features.AnthropicStrictDowngrade = h.anthropicStrictDowngrade
	h.featuresMu.RUnlock()
	if h.legacyPromptMigrated() {
		c.Features.CodexCompat = false
		c.Features.DSHCompat = false
	}
	persistenceState := "confirmed"
	if h.configDrainedUIDs.len() > 0 {
		persistenceState = "pending"
	}
	resp := adminConfigView{
		Saved:                      saved,
		Effective:                  h.effectiveConfigViewLocked(),
		Metadata:                   configMetadata(),
		Persistence:                map[string]any{"state": persistenceState, "pending_uid_removals": h.configDrainedUIDs.len()},
		GrowthConcurrency:          h.cfg.GrowthBudget.Current(),
		LegacyPromptCompatMigrated: h.legacyPromptMigrated(),
		Schedule:                   c.Schedule,
		Region:                     c.Region,
		Features:                   c.Features,
		Billing:                    c.Billing,
		Upstream:                   c.Upstream,
		SMS: map[string]any{
			"haozhuma": map[string]any{
				"sid":    c.SMS.Haozhuma.Sid,
				"author": c.SMS.Haozhuma.Author,
				"uid":    c.SMS.Haozhuma.UID,
				"uids":   c.SMS.Haozhuma.UIDs,
				"isp":    c.SMS.Haozhuma.ISP,
				// 双平台共存：模式/主 provider 明文；兜底挂载状态优先取
				// 运行时（FallbackModeEcho），配置文件值兜底。
				"mode":                 c.SMS.Haozhuma.Mode,
				"provider":             c.SMS.Haozhuma.Provider,
				"configured_platforms": map[string]bool{"haozhuma": platformReady(c.SMS.Haozhuma, "haozhuma"), "ecode": platformReady(c.SMS.Haozhuma, "ecode")},
				"platform_auth":        map[string]any{"haozhuma": map[string]any{"mode": haozhumaAuthMode(c.SMS.Haozhuma.Credentials.Haozhuma.User, c.SMS.Haozhuma.Credentials.Haozhuma.Token), "user": maskCredential(c.SMS.Haozhuma.Credentials.Haozhuma.User), "has_pass": c.SMS.Haozhuma.Credentials.Haozhuma.Pass != "", "has_token": c.SMS.Haozhuma.Credentials.Haozhuma.Token != ""}},
				"saved_platforms": map[string]bool{
					"haozhuma": c.SMS.Haozhuma.Credentials.Haozhuma.Token != "" || c.SMS.Haozhuma.Credentials.Haozhuma.User != "",
					"ecode":    c.SMS.Haozhuma.Credentials.Ecode.Token != "",
				},
				"ecode_keyword":      c.SMS.Haozhuma.EcodeKeyword,
				"ecode_base":         c.SMS.Haozhuma.EcodeBase,
				"ecode_card_type":    c.SMS.Haozhuma.EcodeCardType,
				"ecode_province":     c.SMS.Haozhuma.EcodeProvince,
				"fallback_base":      c.SMS.Haozhuma.FallbackBase,
				"fallback_card_type": c.SMS.Haozhuma.FallbackCardType,
				"fallback_province":  c.SMS.Haozhuma.FallbackProvince,
				"fallback_mounted": func() bool {
					if h.cfg.FallbackModeEcho != nil {
						return h.cfg.FallbackModeEcho()
					}
					return c.SMS.Haozhuma.Provider != "ecode" && c.SMS.Haozhuma.Fallback != ""
				}(),
				// 凭据脱敏：user 前后各 2 位（不足 5 位全 *）；pass/token
				// 只回"有没有"，值本体绝不出接口。
				"auth": map[string]any{
					"mode": func() string {
						if c.SMS.Haozhuma.Provider == "ecode" {
							return "token"
						}
						return haozhumaAuthMode(c.SMS.Haozhuma.User, c.SMS.Haozhuma.Token)
					}(),
					"user":      maskCredential(c.SMS.Haozhuma.User),
					"has_pass":  c.SMS.Haozhuma.Pass != "",
					"has_token": c.SMS.Haozhuma.Token != "",
				},
				// H5 会话（P1 增强）：同样只回"有没有/是否失效"，值本体
				// （PHPSESSID）绝不出接口。来源优先级：运行时 client 状态
				// （含 last_seen/失效判定）> 配置文件（未启动 client 时
				// 只知道配没配）。
				"h5": h.h5SessionEcho(c.SMS.Haozhuma.H5Session),
			},
		},
		AutoEnroll:             h.autoenrollEcho(c.AutoEnroll),
		Retention:              map[string]int{"days": c.RetentionDays, "rows": c.RetentionRows},
		ResponseHistory:        h.currentResponseHistoryPolicy(),
		ResponseHistoryStorage: h.responseHistoryStorage(),
		MaxRequestBody: map[string]int{
			"mb":         c.MaxRequestBodyMB,
			"min_mb":     bodylimit.MinMB,
			"max_mb":     bodylimit.MaxMB,
			"default_mb": bodylimit.DefaultMB,
		},
	}
	writeJSON(w, 200, resp)
}

// haozhumaAuthMode 凭据形态：userpass（有账密，login 换 token，可自动重登）
// / token（只有 token）/ none（都没配）。
func haozhumaAuthMode(user, token string) string {
	if user != "" {
		return "userpass"
	}
	if token != "" {
		return "token"
	}
	return "none"
}

// maskCredential 凭据脱敏回显：不足 5 位全打码；否则前 2 后 2 中间 ***。
func maskCredential(s string) string {
	if s == "" {
		return ""
	}
	rs := []rune(s)
	if len(rs) < 5 {
		return strings.Repeat("*", len(rs))
	}
	return string(rs[:2]) + "***" + string(rs[len(rs)-2:])
}

// h5SessionEcho returns status and persistence metadata, never the credential.
func (h *Handler) h5SessionEcho(_ string) map[string]any {
	echo := map[string]any{"has": false, "configured": false, "storage": "memory", "persisted": false, "auth_mode": "web_token"}
	if c := h.H5Client(); c != nil {
		info := c.Info()
		echo["has"] = info.Has
		echo["configured"] = info.Has
		echo["expired"] = info.Expired
		echo["storage"] = info.Storage
		echo["persisted"] = info.Persisted
		if info.StorageError != "" {
			echo["storage_error"] = info.StorageError
		}
		if !info.LastSeen.IsZero() {
			echo["last_seen"] = info.LastSeen.Format(time.RFC3339)
		}
		if info.LastError != "" {
			echo["last_error"] = info.LastError
		}
	}
	return echo
}

// autoenrollEcho 任务控制参数回显：配置文件显式值优先；没配的字段用
// AutoEnroller 当前生效值（含环境变量/默认值）兜底，前端表单永远有初值。
func (h *Handler) autoenrollEcho(file struct {
	MinBalance       *float64 `json:"min_balance"`
	ConsecutiveFails *int     `json:"consecutive_fails"`
	RetryDelaySecs   *int     `json:"retry_delay_seconds"`
}) map[string]any {
	mb, cf := defaultMinBalance, defaultConsecutiveFails
	if h.cfg.AutoEnroll != nil {
		mb, cf = h.cfg.AutoEnroll.Limits()
	}
	rd := 5
	if h.cfg.AutoEnroll != nil {
		if d := h.cfg.AutoEnroll.RetryDelay(); d > 0 {
			rd = int(d.Seconds())
		}
	}
	out := map[string]any{"min_balance": mb, "consecutive_fails": cf, "retry_delay_seconds": rd}
	if file.MinBalance != nil {
		out["min_balance"] = *file.MinBalance
	}
	if file.ConsecutiveFails != nil {
		out["consecutive_fails"] = *file.ConsecutiveFails
	}
	if file.RetryDelaySecs != nil {
		out["retry_delay_seconds"] = *file.RetryDelaySecs
	}
	return out
}
