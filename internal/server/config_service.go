package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"workbuddy2api/internal/haozhuma"
	"workbuddy2api/internal/settings"
	"workbuddy2api/internal/settings/bodylimit"
)

func (h *Handler) saveAdminConfig(w http.ResponseWriter, r *http.Request) {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	if err := h.configMu.PersistenceError(); err != nil {
		writeConfigPersistenceError(w, err)
		return
	}
	var req adminConfigPatch
	if json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&req) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return
	}
	raw, doc, err := h.readConfigDocumentLocked()
	if err != nil {
		writeConfigPersistenceError(w, err)
		return
	}
	if !smsUIDPreconditionMatches(req.SMS, doc) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "对接码池已更新，请刷新后再保存", "code": "sms_uids_conflict"})
		return
	}
	validated, validationErr := h.validateAdminConfigPatch(req)
	if validationErr != nil {
		var issue *configPatchError
		if errors.As(validationErr, &issue) {
			writeJSON(w, issue.status, issue.body)
		} else {
			writeJSON(w, 400, map[string]string{"error": validationErr.Error()})
		}
		return
	}
	bodyMB, historyPolicy := validated.bodyMB, validated.historyPolicy
	checkinHours, keepaliveHours := validated.checkinHours, validated.keepaliveHours
	// schedule 增量合并：只覆盖请求里显式给出的子字段，其余保留 config.json
	// 现值（老版前端只发 checkin/keepalive 两项时，travel_hours 等不被抹掉）。
	schedule, _ := doc["schedule"].(map[string]any)
	if schedule == nil {
		schedule = map[string]any{}
	}
	// 老字段：checkin/keepalive。历史语义是必填整体替换；PATCH 放宽后
	// nil = 未提供 → 保留 config.json 现值（不再清空）。
	if checkinHours != nil {
		schedule["checkin_hours"] = checkinHours
	}
	if keepaliveHours != nil {
		schedule["keepalive_hours"] = keepaliveHours
	}
	// 新字段：显式给出的才写；bool 开关同样指针判空。
	if req.TravelHours != nil {
		schedule["travel_hours"] = *req.TravelHours
	}
	if req.ActivityHours != nil {
		schedule["activity_hours"] = *req.ActivityHours
	}
	if req.BlackcatHours != nil {
		schedule["blackcat_hours"] = *req.BlackcatHours
	}
	if req.CheckinEnabled != nil {
		schedule["checkin_enabled"] = *req.CheckinEnabled
	}
	if req.TravelEnabled != nil {
		schedule["travel_enabled"] = *req.TravelEnabled
	}
	if req.ActivityEnabled != nil {
		schedule["activity_enabled"] = *req.ActivityEnabled
	}
	if req.KeepaliveEnabled != nil {
		schedule["keepalive_enabled"] = *req.KeepaliveEnabled
	}
	if req.BlackcatEnabled != nil {
		schedule["blackcat_enabled"] = *req.BlackcatEnabled
	}
	if req.AutoenrollGrowthTasks != nil {
		schedule["autoenroll_growth_tasks"] = *req.AutoenrollGrowthTasks
	}
	doc["schedule"] = schedule
	mergedSchedule := settings.DefaultSchedule()
	scheduleRaw, err := json.Marshal(schedule)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	if err := json.Unmarshal(scheduleRaw, &mergedSchedule); err != nil {
		writeJSON(w, 500, map[string]string{"error": "invalid schedule"})
		return
	}
	if req.hasSchedule() {
		if err := mergedSchedule.Validate(); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
	}
	mergedSchedule = mergedSchedule.ResolvedHours()

	// —— 落盘：只覆盖请求里显式给出的子字段，其余保留原值 ——
	if req.Features != nil {
		features, _ := doc["features"].(map[string]any)
		if features == nil {
			features = map[string]any{}
		}
		if req.Features.SanitizeBlacklistFingerprints != nil {
			features["sanitize_blacklist_fingerprints"] = *req.Features.SanitizeBlacklistFingerprints
		}
		if req.Features.Passthrough != nil {
			features["passthrough"] = *req.Features.Passthrough
		}
		if req.Features.CodexCompat != nil {
			features["codex_compat"] = *req.Features.CodexCompat
		}
		if req.Features.DSHCompat != nil {
			features["dsh_compat"] = *req.Features.DSHCompat
		}
		if req.Features.ResponsesAPI != nil {
			features["responses_api"] = *req.Features.ResponsesAPI
		}
		if req.Features.AnthropicAPI != nil {
			features["anthropic_api"] = *req.Features.AnthropicAPI
		}
		if req.Features.AnthropicStrictDowngrade != nil {
			features["anthropic_strict_downgrade"] = *req.Features.AnthropicStrictDowngrade
		}
		doc["features"] = features
	}
	if req.Billing != nil {
		billing, _ := doc["billing"].(map[string]any)
		if billing == nil {
			billing = map[string]any{}
		}
		if req.Billing.InputCreditsPer1KTokens != nil {
			billing["input_credits_per_1k_tokens"] = *req.Billing.InputCreditsPer1KTokens
		}
		if req.Billing.OutputCreditsPer1KTokens != nil {
			billing["output_credits_per_1k_tokens"] = *req.Billing.OutputCreditsPer1KTokens
		}
		if req.Billing.CachedInputCreditsPer1KTokens != nil {
			billing["cached_input_credits_per_1k_tokens"] = *req.Billing.CachedInputCreditsPer1KTokens
		}
		doc["billing"] = billing
	}
	if req.Upstream != nil {
		ups, _ := doc["upstream"].(map[string]any)
		if ups == nil {
			ups = map[string]any{}
		}
		if req.Upstream.TimeoutSeconds != nil {
			ups["timeout_seconds"] = *req.Upstream.TimeoutSeconds
		}
		if req.Upstream.StreamTimeoutSeconds != nil {
			ups["stream_timeout_seconds"] = *req.Upstream.StreamTimeoutSeconds
		}
		if req.Upstream.StreamIdleSeconds != nil {
			// WebUI 用 0 表示"关闭检查"；config 语义是 -1。翻译落盘，
			// GET 时再翻译回来（前端永远只见 0）。
			idle := *req.Upstream.StreamIdleSeconds
			if idle == 0 {
				idle = -1
			}
			ups["stream_idle_seconds"] = idle
		}
		doc["upstream"] = ups
	}
	haozhumaNewClient, smsErr := h.prepareSMSPatch(r.Context(), doc, req.SMS)
	if smsErr != nil {
		var issue *configPatchError
		if errors.As(smsErr, &issue) {
			writeJSON(w, issue.status, issue.body)
		} else {
			writeJSON(w, 400, map[string]string{"error": smsErr.Error()})
		}
		return
	}
	// 任务控制参数（autoenroll 节）：增量合并，只写显式提供的字段。
	if req.AutoEnrollCfg != nil {
		ae, _ := doc["autoenroll"].(map[string]any)
		if ae == nil {
			ae = map[string]any{}
		}
		if req.AutoEnrollCfg.MinBalance != nil {
			ae["min_balance"] = *req.AutoEnrollCfg.MinBalance
		}
		if req.AutoEnrollCfg.ConsecutiveFails != nil {
			ae["consecutive_fails"] = *req.AutoEnrollCfg.ConsecutiveFails
		}
		if req.AutoEnrollCfg.RetryDelaySecs != nil {
			ae["retry_delay_seconds"] = *req.AutoEnrollCfg.RetryDelaySecs
		}
		if len(ae) > 0 {
			doc["autoenroll"] = ae
		}
	}
	if req.Retention != nil && (req.Retention.Days != nil || req.Retention.Rows != nil) {
		// 未显式给出的字段沿用文件当前值（增量补丁语义，与 features 一致）。
		cur := struct {
			Days int `json:"request_log_retention_days"`
			Rows int `json:"request_log_retention_rows"`
		}{}
		_ = json.Unmarshal(raw, &cur)
		days, rows := cur.Days, cur.Rows
		if req.Retention.Days != nil {
			days = *req.Retention.Days
		}
		if req.Retention.Rows != nil {
			rows = *req.Retention.Rows
		}
		doc["request_log_retention_days"] = days
		doc["request_log_retention_rows"] = rows
	}
	// 请求体大小上限：config.json 里是平级的 max_request_body_mb。
	if bodyMB != nil {
		bodylimit.Set(doc, *bodyMB)
	}

	if req.ResponseHistory != nil {
		doc["response_history"] = historyPolicy
	}
	if req.GrowthConcurrency != nil {
		doc["growth_concurrency"] = *req.GrowthConcurrency
	}
	h.filterDrainedUIDsLocked(doc)
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	persistAttempted := false
	persistSMS := func() error {
		persistAttempted = true
		return h.commitConfigDocumentLocked(doc)
	}
	var saveErr error
	fetchApplied := false
	if h.cfg.AutoEnroll != nil && req.SMS != nil && (haozhumaNewClient != nil || req.SMS.Haozhuma.Mode != nil || fetchPatchPresent(req.SMS)) {
		var fetch *haozhuma.Settings
		if fetchPatchPresent(req.SMS) {
			value := smsSettingsFromDoc(doc)
			fetch = &value
		}
		saveErr = h.cfg.AutoEnroll.applySMSSettings(haozhumaNewClient, req.SMS.Haozhuma.Mode, fetch, persistSMS)
		fetchApplied = saveErr == nil && fetch != nil
	} else {
		if req.SMS != nil && req.SMS.Haozhuma.Mode != nil {
			settings := smsSettingsFromDoc(doc)
			if err := settings.Validate(); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
			mode := *req.SMS.Haozhuma.Mode
			if mode == "ecode" && settings.Provider != "ecode" && settings.Fallback == "" ||
				mode == "both" && (settings.Provider == "ecode" || settings.Fallback == "") ||
				mode == "haozhuma" && settings.Provider == "ecode" {
				writeJSON(w, 400, map[string]string{"error": "所选模式的接码平台尚未配置"})
				return
			}
		}
		saveErr = persistSMS()
	}
	if saveErr != nil {
		status := http.StatusBadRequest
		if persistAttempted {
			status = http.StatusInternalServerError
		}
		if errors.Is(saveErr, ErrBusyAuth) {
			status = http.StatusConflict
		}
		if settings.IsUncertain(saveErr) {
			writeConfigPersistenceError(w, saveErr)
		} else {
			writeJSON(w, status, map[string]string{"error": saveErr.Error()})
		}
		return
	}
	var uidSyncErrors []string
	if req.SMS != nil && req.SMS.Haozhuma.UIDs != nil && h.H5Client() != nil {
		var oldDoc map[string]any
		_ = json.Unmarshal(raw, &oldDoc)
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		uidSyncErrors = h.syncUIDSelection(ctx, smsSettingsFromDoc(oldDoc).UIDs, smsSettingsFromDoc(doc).UIDs)
		cancel()
	}
	restartRequired := false
	if req.hasSchedule() {
		if h.cfg.ReconfigureSchedule != nil {
			h.cfg.ReconfigureSchedule(mergedSchedule.CheckinHours, mergedSchedule.TravelHours, mergedSchedule.ActivityHours,
				mergedSchedule.KeepaliveHours, mergedSchedule.BlackcatHours,
				!mergedSchedule.CheckinEnabled, !mergedSchedule.TravelEnabled, !mergedSchedule.ActivityEnabled,
				!mergedSchedule.KeepaliveEnabled, !mergedSchedule.BlackcatEnabled)
		} else if h.cfg.UpdateSchedule != nil {
			h.cfg.UpdateSchedule(checkinHours, keepaliveHours)
			// Legacy callback cannot apply the other schedules or their switches.
			restartRequired = req.TravelHours != nil || req.ActivityHours != nil || req.BlackcatHours != nil ||
				req.CheckinEnabled != nil || req.TravelEnabled != nil || req.ActivityEnabled != nil || req.KeepaliveEnabled != nil || req.BlackcatEnabled != nil
		} else {
			restartRequired = true
		}
		if req.AutoenrollGrowthTasks != nil {
			restartRequired = true
		}
	}
	// —— 运行时生效：开关与费率即时更新，不需要重启 ——
	updated := h.applyRuntimeFeatures(req.Features, req.Billing)
	if len(uidSyncErrors) > 0 {
		updated["uid_sync_errors"] = uidSyncErrors
	}
	if req.hasSchedule() && h.cfg.ReconfigureSchedule != nil {
		updated["schedule"] = schedule
	}
	h.applyRuntimeUpstreamTimeouts(req.Upstream, updated)
	if req.Upstream != nil && (h.cfg.SetUpstreamTimeouts == nil || h.cfg.Upstream == nil) {
		updated["upstream_restart_required"] = true
	}
	if req.SMS != nil && req.SMS.Haozhuma.Sid != nil {
		sid := strings.TrimSpace(*req.SMS.Haozhuma.Sid)
		if fetchApplied || haozhumaNewClient != nil {
			updated["haozhuma_sid"] = sid
		} else if h.cfg.SetHaozhumaSid != nil {
			h.cfg.SetHaozhumaSid(sid)
			updated["haozhuma_sid"] = sid
		} else {
			// 已落盘但没注入回调（老部署/测试）：重启后生效，如实告知。
			updated["haozhuma_sid"] = sid
			updated["haozhuma_sid_restart_required"] = true
		}
	}
	// 取号策略热改：author/uid/uids/isp。任一显式提供就整体推一次
	//（UpdateFetchOptions 是幂等赋值，未变的字段推现值无害）。
	if req.SMS != nil && (req.SMS.Haozhuma.Author != nil || req.SMS.Haozhuma.UID != nil ||
		req.SMS.Haozhuma.UIDs != nil || req.SMS.Haozhuma.ISP != nil) {
		if fetchApplied || haozhumaNewClient != nil {
			updated["haozhuma_fetch"] = true
		} else if h.cfg.SetHaozhumaFetch != nil {
			// 基准 = 落盘后的合并值（out），未显式提供的字段自动带现值。
			var merged struct {
				SMS struct {
					Haozhuma struct {
						Author string   `json:"author"`
						UID    string   `json:"uid"`
						UIDs   []string `json:"uids"`
						ISP    string   `json:"isp"`
					} `json:"haozhuma"`
				} `json:"sms"`
			}
			_ = json.Unmarshal(out, &merged)
			// uids 只在本次（或落盘文件）显式提供时下发 nil-语义区分：
			// merged 拿不到"是否提供"——用 req 是否提供判定，未提供推 nil
			// 保持池现值。
			var uids []string
			if req.SMS.Haozhuma.UIDs != nil || len(merged.SMS.Haozhuma.UIDs) > 0 {
				uids = merged.SMS.Haozhuma.UIDs
			}
			if req.SMS.Haozhuma.UIDs != nil {
				uids = merged.SMS.Haozhuma.UIDs
			}
			h.cfg.SetHaozhumaFetch(merged.SMS.Haozhuma.Author, merged.SMS.Haozhuma.UID, uids, merged.SMS.Haozhuma.ISP)
			updated["haozhuma_fetch"] = true
		} else {
			updated["haozhuma_fetch_restart_required"] = true
		}
	}
	// 鉴权热替换：验证通过的客户端直接换上。AutoEnroll 未组装（启动时
	// 没配豪猪）时只落盘，重启后生效。
	if haozhumaNewClient != nil {
		if h.cfg.AutoEnroll != nil {
			updated["haozhuma_auth"] = "reconnected"
		} else {
			updated["haozhuma_auth"] = "saved"
			updated["haozhuma_auth_restart_required"] = true
		}
	}
	if req.SMS != nil && req.SMS.Haozhuma.Mode != nil {
		updated["provider_mode"] = *req.SMS.Haozhuma.Mode
	}
	if req.SMS != nil && req.SMS.Haozhuma.Fallback != nil {
		if *req.SMS.Haozhuma.Fallback == "" {
			updated["fallback"] = "cleared"
		} else {
			updated["fallback"] = "mounted"
		}
	}
	// 任务控制参数热改：autoenroll 节显式提供的字段即时生效。
	if req.AutoEnrollCfg != nil {
		if h.cfg.SetAutoEnrollLimits != nil {
			// 基准 = 落盘后的合并值，保持"未提供的字段维持现值"。
			var merged struct {
				AutoEnroll struct {
					MinBalance       *float64 `json:"min_balance"`
					ConsecutiveFails *int     `json:"consecutive_fails"`
					RetryDelaySecs   *int     `json:"retry_delay_seconds"`
				} `json:"autoenroll"`
			}
			_ = json.Unmarshal(out, &merged)
			mb, cf := defaultMinBalance, defaultConsecutiveFails
			if h.cfg.AutoEnroll != nil {
				mb, cf = h.cfg.AutoEnroll.Limits()
			}
			if merged.AutoEnroll.MinBalance != nil {
				mb = *merged.AutoEnroll.MinBalance
			}
			if merged.AutoEnroll.ConsecutiveFails != nil {
				cf = *merged.AutoEnroll.ConsecutiveFails
			}
			h.cfg.SetAutoEnrollLimits(mb, cf)
			updated["autoenroll_limits"] = map[string]any{"min_balance": mb, "consecutive_fails": cf}
			if merged.AutoEnroll.RetryDelaySecs != nil {
				if h.cfg.SetAutoEnrollRetry != nil {
					h.cfg.SetAutoEnrollRetry(*merged.AutoEnroll.RetryDelaySecs)
				} else {
					updated["autoenroll_retry_restart_required"] = true
				}
				updated["autoenroll_retry_seconds"] = *merged.AutoEnroll.RetryDelaySecs
			}
		} else {
			updated["autoenroll_restart_required"] = true
		}
	}
	if req.Retention != nil && (req.Retention.Days != nil || req.Retention.Rows != nil) {
		cur := struct {
			Days int `json:"request_log_retention_days"`
			Rows int `json:"request_log_retention_rows"`
		}{}
		_ = json.Unmarshal(raw, &cur)
		days, rows := cur.Days, cur.Rows
		if req.Retention.Days != nil {
			days = *req.Retention.Days
		}
		if req.Retention.Rows != nil {
			rows = *req.Retention.Rows
		}
		if h.cfg.SetRequestLogRetention != nil {
			h.cfg.SetRequestLogRetention(days, rows)
			updated["request_log_retention"] = map[string]int{"days": days, "rows": rows}
		} else {
			updated["request_log_retention"] = map[string]int{"days": days, "rows": rows}
			updated["request_log_retention_restart_required"] = true
		}
	}
	if req.ResponseHistory != nil {
		remoteApplied := h.setResponseHistoryPolicy(historyPolicy)
		updated["response_history"] = historyPolicy
		if !remoteApplied {
			updated["response_history_remote_pending"] = true
		}
	}
	// 请求体上限即时生效：改的是 handler 自己的运行时副本（featuresMu 保护），
	// 下一条 chat/responses 请求即按新上限判定；已在途请求不受影响。
	// 与 features/billing/retention 不同，这里不需要外部回调——执行点
	// （readRequestBody）就在本 handler 内。
	if bodyMB != nil {
		h.featuresMu.Lock()
		h.maxRequestBody = bodylimit.Bytes(*bodyMB)
		h.featuresMu.Unlock()
		updated["max_request_body_mb"] = *bodyMB
	}
	if req.GrowthConcurrency != nil {
		h.setGrowthConcurrency(*req.GrowthConcurrency)
		updated["growth_concurrency"] = *req.GrowthConcurrency
	}
	for key, value := range updated {
		if strings.HasSuffix(key, "_restart_required") && value == true {
			restartRequired = true
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "restart_required": restartRequired, "schedule": schedule, "updated": updated, "effective": h.effectiveConfigViewLocked(), "persistence_state": "confirmed", "startup_environment_can_override": true})
}
