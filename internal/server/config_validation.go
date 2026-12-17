package server

import (
	"fmt"
	"math"
	"net/http"
	"strings"
	"workbuddy2api/internal/growthlimit"
	"workbuddy2api/internal/responsehistory"
	"workbuddy2api/internal/settings/bodylimit"
)

type configPatchError struct {
	status int
	body   map[string]string
}

func (e *configPatchError) Error() string { return e.body["error"] }

type validatedConfigPatch struct {
	historyPolicy                responsehistory.Policy
	bodyMB                       *int
	checkinHours, keepaliveHours []int
}

func (h *Handler) validateAdminConfigPatch(req adminConfigPatch) (validatedConfigPatch, error) {
	var validated validatedConfigPatch
	if req.GrowthConcurrency != nil {
		if err := growthlimit.Validate(*req.GrowthConcurrency); err != nil {
			return validated, &configPatchError{400, map[string]string{"error": err.Error()}}
		}
	}

	if h.legacyPromptMigrated() && req.Features != nil && (req.Features.CodexCompat != nil || req.Features.DSHCompat != nil) {
		return validated, &configPatchError{400, map[string]string{"error": "Codex/DSH 兼容配置已迁移，请在系统提示词规则中修改", "code": "prompt_compat_migrated"}}
	}
	if req.ResponseHistory != nil {
		validated.historyPolicy = req.ResponseHistory.apply(h.currentResponseHistoryPolicy())
		if err := validated.historyPolicy.Validate(); err != nil {
			return validated, &configPatchError{400, map[string]string{"error": err.Error()}}
		}
	}
	// 旧前端的 mib 作为键名别名保留，数值统一按 MB 解释。
	if patch := req.MaxRequestBody; patch != nil {
		validated.bodyMB = bodylimit.Select(patch.MB, patch.LegacyMiB)
	}
	// 排程时点校验（PATCH 语义）：显式提供的数组才校验/去重；未提供
	// （nil）跳过——前端热切换单一字段（如 sms.haozhuma.mode）时不会带
	// schedule 节，老逻辑 nil 会被 normalizeScheduleHours 判 false 直接
	// 400，把不相关的单字段补丁全挡掉。nil 时保持 nil（下游落盘/排程
	// 均按"未提供 = 保留现值"处理）。
	if req.CheckinHours != nil {
		var ok bool
		validated.checkinHours, ok = normalizeScheduleHours(*req.CheckinHours)
		if !ok {
			return validated, &configPatchError{400, map[string]string{"error": "checkin_hours 每项需为 0-23 的整数小时"}}
		}
	}
	if req.KeepaliveHours != nil {
		var ok bool
		validated.keepaliveHours, ok = normalizeScheduleHours(*req.KeepaliveHours)
		if !ok {
			return validated, &configPatchError{400, map[string]string{"error": "keepalive_hours 每项需为 0-23 的整数小时"}}
		}
	}
	for _, pair := range []struct {
		hours *[]int
		name  string
	}{
		{req.TravelHours, "travel_hours"},
		{req.ActivityHours, "activity_hours"},
		{req.BlackcatHours, "blackcat_hours"},
	} {
		if pair.hours == nil {
			continue
		}
		for _, h := range *pair.hours {
			if h < 0 || h > 23 {
				return validated, &configPatchError{400, map[string]string{"error": pair.name + " 的小时必须在 0-23 之间"}}
			}
		}
	}
	// 费率只接受非负有限值：负数/Inf/NaN 会污染积分估算与请求日志聚合。
	if req.Billing != nil {
		for _, v := range []*float64{req.Billing.InputCreditsPer1KTokens, req.Billing.OutputCreditsPer1KTokens, req.Billing.CachedInputCreditsPer1KTokens} {
			if v != nil && (*v < 0 || math.IsInf(*v, 0) || math.IsNaN(*v)) {
				return validated, &configPatchError{400, map[string]string{"error": "billing 费率必须是非负数值"}}
			}
		}
	}
	// 上游超时校验：三个值都是秒。
	// timeout_seconds：非流式整请求上限，必须为正（0 会让请求永远挂住）。
	// stream_timeout_seconds：流式总时长，0 = 不限（默认）。
	// stream_idle_seconds：流式空闲，0 = 关闭检查（落盘翻译回 -1）。
	if req.Upstream != nil {
		for _, pair := range []struct {
			v   *int
			ok  func(int) bool
			msg string
		}{
			{req.Upstream.TimeoutSeconds, func(v int) bool { return v >= 10 && v <= 3600 }, "timeout_seconds 需在 10-3600 秒之间"},
			{req.Upstream.StreamTimeoutSeconds, func(v int) bool { return v == 0 || (v >= 30 && v <= 86400) }, "stream_timeout_seconds 需为 0（不限）或 30-86400 秒"},
			{req.Upstream.StreamIdleSeconds, func(v int) bool { return v == 0 || (v >= 10 && v <= 3600) }, "stream_idle_seconds 需为 0（关闭）或 10-3600 秒"},
		} {
			if pair.v != nil && !pair.ok(*pair.v) {
				return validated, &configPatchError{400, map[string]string{"error": pair.msg}}
			}
		}
	}
	// 豪猪项目 ID：非空时必须是纯数字（豪猪 sid 是数字串，如 52283）。
	// 允许显式清空？不允许——清空等于关闭自动加号却让 UI 看起来还能用，
	// 那属于部署级变更，改配置文件。
	if req.SMS != nil && req.SMS.Haozhuma.Sid != nil {
		sid := strings.TrimSpace(*req.SMS.Haozhuma.Sid)
		if sid == "" {
			return validated, &configPatchError{400, map[string]string{"error": "豪猪项目 ID 不能为空（关闭自动加号请改配置文件）"}}
		}
		for _, r := range sid {
			if r < '0' || r > '9' {
				return validated, &configPatchError{400, map[string]string{"error": "豪猪项目 ID 必须是数字（如 52283）"}}
			}
		}
	}
	// 对接码：空（= 平台自动分配）或「项目ID-字母数字」格式（豪猪后台
	// 实测格式，如 52283-WW9L2J4WOL）。
	if req.SMS != nil && req.SMS.Haozhuma.UID != nil {
		uid := strings.TrimSpace(*req.SMS.Haozhuma.UID)
		if uid != "" && !haozhumaUIDPattern.MatchString(uid) {
			return validated, &configPatchError{400, map[string]string{"error": "对接码格式形如 52283-WW9L2J4WOL（留空 = 平台自动分配）"}}
		}
	}
	// 轮换池：逐项校验格式（空项静默丢弃）。
	if req.SMS != nil && req.SMS.Haozhuma.UIDs != nil {
		for _, u := range *req.SMS.Haozhuma.UIDs {
			u = strings.TrimSpace(u)
			if u != "" && !haozhumaUIDPattern.MatchString(u) {
				return validated, &configPatchError{400, map[string]string{"error": "对接码池里的 " + u + " 格式形如 52283-WW9L2J4WOL"}}
			}
		}
	}
	// 运营商优先级使用官方现行代码；旧存量值由读取路径兼容。
	if req.SMS != nil && req.SMS.Haozhuma.ISP != nil {
		isp := strings.TrimSpace(*req.SMS.Haozhuma.ISP)
		if isp != "" && !validISPList(isp) {
			return validated, &configPatchError{400, map[string]string{"error": "运营商只能是 1（移动）/5（联通）/9（电信）/14（广电）/16（虚拟运营商）的逗号组合，不可重复"}}
		}
	}
	// 任务控制参数（autoenroll 节）。
	if req.AutoEnrollCfg != nil {
		for _, pair := range []struct {
			v   any
			ok  bool
			msg string
		}{
			{req.AutoEnrollCfg.MinBalance, req.AutoEnrollCfg.MinBalance == nil ||
				(*req.AutoEnrollCfg.MinBalance >= 0 && *req.AutoEnrollCfg.MinBalance <= 1000 &&
					!math.IsInf(*req.AutoEnrollCfg.MinBalance, 0) && !math.IsNaN(*req.AutoEnrollCfg.MinBalance)),
				"余额保护阈值需在 0-1000 元之间（0 = 关闭保护）"},
			{req.AutoEnrollCfg.ConsecutiveFails, req.AutoEnrollCfg.ConsecutiveFails == nil ||
				(*req.AutoEnrollCfg.ConsecutiveFails >= 1 && *req.AutoEnrollCfg.ConsecutiveFails <= 100),
				"连续失败熔断阈值需在 1-100 之间"},
			{req.AutoEnrollCfg.RetryDelaySecs, req.AutoEnrollCfg.RetryDelaySecs == nil ||
				(*req.AutoEnrollCfg.RetryDelaySecs >= 1 && *req.AutoEnrollCfg.RetryDelaySecs <= 60),
				"尝试间隔需在 1-60 秒之间"},
		} {
			if !pair.ok {
				return validated, &configPatchError{400, map[string]string{"error": pair.msg}}
			}
		}
	}
	// 鉴权字段（user/pass/token）的运行态保护：任务运行中换客户端会让
	// 在途号码的收码/释放打到新 token 上。校验+构建新客户端在落盘段做
	//（需要读 config.json 现值），这里先挡运行态。
	if req.SMS != nil && (supplierPatchPresent(req.SMS) || fetchPatchPresent(req.SMS)) && h.cfg.AutoEnroll != nil && h.cfg.AutoEnroll.Status().Running {
		return validated, &configPatchError{http.StatusConflict, map[string]string{"error": ErrBusyAuth.Error()}}
	}
	// 请求日志保留策略：天数 1-3650（10 年封顶），条数 100-1,000,000。
	// 0 合法（= 该条件不限）；负数无意义直接拒。双零 = 回到旧默认 1 万条
	//（metricsstore.Retention 的兜底语义），不需要在这里特判。
	if req.Retention != nil {
		for _, pair := range []struct {
			v   *int
			ok  func(int) bool
			msg string
		}{
			{req.Retention.Days, func(v int) bool { return v == 0 || (v >= 1 && v <= 3650) }, "retention days 需为 0（不限）或 1-3650 天"},
			{req.Retention.Rows, func(v int) bool { return v == 0 || (v >= 100 && v <= 1000000) }, "retention rows 需为 0（不限）或 100-1000000 条"},
		} {
			if pair.v != nil && !pair.ok(*pair.v) {
				return validated, &configPatchError{400, map[string]string{"error": pair.msg}}
			}
		}
	}
	// 显式补丁必须提供有效上限，不能用零表示不限或恢复默认。
	if validated.bodyMB != nil && !bodylimit.ValidMB(*validated.bodyMB) {
		return validated, &configPatchError{400, map[string]string{"error": fmt.Sprintf("请求体大小限制需在 %d-%d MB 之间", bodylimit.MinMB, bodylimit.MaxMB)}}
	}
	return validated, nil
}
