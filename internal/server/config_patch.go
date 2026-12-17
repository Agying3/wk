package server

import (
	"regexp"
	"workbuddy2api/internal/haozhuma"
)

func (p adminConfigPatch) hasSchedule() bool {
	return p.CheckinHours != nil || p.KeepaliveHours != nil || p.TravelHours != nil || p.ActivityHours != nil || p.BlackcatHours != nil ||
		p.CheckinEnabled != nil || p.TravelEnabled != nil || p.ActivityEnabled != nil || p.KeepaliveEnabled != nil || p.BlackcatEnabled != nil || p.AutoenrollGrowthTasks != nil
}

// featuresPatch / billingPatch 是 POST /admin/config 的可选字段组。
// 指针类型区分"未提供"与"显式 false/0"：老前端只发 schedule 时两者为 nil，
// 落盘与运行时都不碰 features/billing。
type featuresPatch struct {
	SanitizeBlacklistFingerprints *bool `json:"sanitize_blacklist_fingerprints"`
	Passthrough                   *bool `json:"passthrough"`
	CodexCompat                   *bool `json:"codex_compat"`
	DSHCompat                     *bool `json:"dsh_compat"`
	ResponsesAPI                  *bool `json:"responses_api"`
	AnthropicAPI                  *bool `json:"anthropic_api"`
	AnthropicStrictDowngrade      *bool `json:"anthropic_strict_downgrade"`
}

type billingPatch struct {
	InputCreditsPer1KTokens       *float64 `json:"input_credits_per_1k_tokens"`
	OutputCreditsPer1KTokens      *float64 `json:"output_credits_per_1k_tokens"`
	CachedInputCreditsPer1KTokens *float64 `json:"cached_input_credits_per_1k_tokens"`
}

// upstreamPatch 上游超时的可选字段组（WebUI「上游超时」卡片）。
// 三个值都是秒；语义与 config.json 的 upstream 节一致：
//   - timeout_seconds：非流式请求整请求上限（含控制面），默认 120；
//   - stream_timeout_seconds：流式总时长上限，0 = 不限（默认）；
//   - stream_idle_seconds：流式空闲上限，默认 120；-1 = 关闭检查。
type upstreamPatch struct {
	TimeoutSeconds       *int `json:"timeout_seconds"`
	StreamTimeoutSeconds *int `json:"stream_timeout_seconds"`
	StreamIdleSeconds    *int `json:"stream_idle_seconds"`
}

// smsPatch 豪猪接码设置的可选字段组（WebUI「自动加号」页）。凭据字段
// （user/pass/token）走"验证通过才落盘 + ReplaceClient"链路（见
// saveAdminConfig 内的处理），取号字段（sid/author/uid/uids/isp）直接热改。
type smsPatch struct {
	Haozhuma struct {
		Sid    *string   `json:"sid"`
		Author *string   `json:"author"`
		UID    *string   `json:"uid"`
		UIDs   *[]string `json:"uids"`
		// Optional optimistic precondition. Empty array compares with an empty
		// pool; omitted/null retains the legacy unconditional PATCH contract.
		ExpectedUIDs *[]string `json:"expected_uids"`
		ISP          *string   `json:"isp"`
		User         *string   `json:"user"`
		Pass         *string   `json:"pass"`
		Token        *string   `json:"token"`
		// provider=ecode 系（E码云/D1）取号参数。nil = 不改。
		Provider      *string `json:"provider"`
		Profile       *string `json:"profile"`
		EcodeBase     *string `json:"ecode_base"`
		EcodeKeyword  *string `json:"ecode_keyword"`
		EcodeCardType *string `json:"ecode_card_type"`
		EcodeProvince *string `json:"ecode_province"`
		// Mode 双平台选择模式（前端热切换）：auto/haozhuma/ecode/both。
		// 独立于 provider——provider 定主客户端构建形态，mode 定运行时
		// 取号路由。nil = 不改。
		Mode *string `json:"mode"`
		// Fallback 兜底平台（E码云系）API token。nil = 不改；""= 清空
		//（摘掉兜底）。非空时验证通过才落盘（与主凭据同链路）。
		Fallback         *string `json:"fallback"`
		FallbackBase     *string `json:"fallback_base"`
		FallbackCardType *string `json:"fallback_card_type"`
		FallbackProvince *string `json:"fallback_province"`
		FallbackEnabled  *bool   `json:"fallback_enabled"`
	} `json:"haozhuma"`
}

// autoEnrollPatch 自动加号任务控制参数（WebUI「高级设置」）。
type autoEnrollPatch struct {
	MinBalance       *float64 `json:"min_balance"`
	ConsecutiveFails *int     `json:"consecutive_fails"`
	RetryDelaySecs   *int     `json:"retry_delay_seconds"`
}

// haozhumaUIDPattern 对接码格式：项目数字 ID - 字母数字（豪猪后台实测，
// 如 52283-WW9L2J4WOL）。
var haozhumaUIDPattern = regexp.MustCompile(`^[0-9]+-[A-Za-z0-9]+$`)

// validISPList 校验豪猪官方现行运营商值，空串表示不限。
func validISPList(s string) bool {
	_, err := haozhuma.NormalizeISP(s)
	return err == nil
}

// haozhumaAuthPatchPresent 请求是否带了鉴权字段（user/pass/token 任一）。
// 鉴权字段走独立的"验证→构建→替换"链路，与取号字段分开处理。
func (h *Handler) haozhumaAuthPatchPresent(p *smsPatch) bool {
	return p != nil && (p.Haozhuma.User != nil || p.Haozhuma.Pass != nil || p.Haozhuma.Token != nil)
}

// retentionPatch 请求日志保留策略（WebUI「日志保留」卡片）。
// 指针区分"未提供"与"显式 0"：days=0 或 rows=0 表示对应条件不限。
type retentionPatch struct {
	Days *int `json:"days"`
	Rows *int `json:"rows"`
}

// maxRequestBodyPatch 请求体大小上限（WebUI「请求体大小限制」卡片）。
// mb 单位是 MB；nil = 未提供（保留 config.json 现值）。指针类型与
// retentionPatch 同理，区分"未提供"与"显式 0"（0 非法，校验里拒绝）。
type maxRequestBodyPatch struct {
	MB        *int `json:"mb"`
	LegacyMiB *int `json:"mib"`
}

type adminConfigPatch struct {
	// CheckinHours / KeepaliveHours 历史上必填（整体替换）。2026-10 起改
	// 指针语义：nil = 未提供（保留 config.json 现值）——否则任何局部
	// PATCH（如 sms.haozhuma.mode 热切换）都会被小时校验 400 挡掉。
	// 老前端带这两字段时行为不变（仍整体替换）。
	CheckinHours   *[]int `json:"checkin_hours"`
	KeepaliveHours *[]int `json:"keepalive_hours"`
	// Schedule 完整排程补丁（五类任务时点 + 开关）。指针语义：nil = 未提供
	// （保留 config.json 现值），给出数组 = 整体替换该时点集。
	TravelHours           *[]int                `json:"travel_hours"`
	ActivityHours         *[]int                `json:"activity_hours"`
	BlackcatHours         *[]int                `json:"blackcat_hours"`
	CheckinEnabled        *bool                 `json:"checkin_enabled"`
	TravelEnabled         *bool                 `json:"travel_enabled"`
	ActivityEnabled       *bool                 `json:"activity_enabled"`
	KeepaliveEnabled      *bool                 `json:"keepalive_enabled"`
	BlackcatEnabled       *bool                 `json:"blackcat_enabled"`
	AutoenrollGrowthTasks *bool                 `json:"autoenroll_growth_tasks"`
	Features              *featuresPatch        `json:"features"`
	Billing               *billingPatch         `json:"billing"`
	Upstream              *upstreamPatch        `json:"upstream"`
	SMS                   *smsPatch             `json:"sms"`
	AutoEnrollCfg         *autoEnrollPatch      `json:"autoenroll"`
	Retention             *retentionPatch       `json:"request_log_retention"`
	ResponseHistory       *responseHistoryPatch `json:"response_history"`
	MaxRequestBody        *maxRequestBodyPatch  `json:"max_request_body"`
	GrowthConcurrency     *int                  `json:"growth_concurrency"`
}
