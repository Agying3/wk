package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

const maxAccountBatch = 100

type accountBatchRequest struct {
	UIDs     []string            `json:"uids"`
	Accounts *[]accountReference `json:"accounts"`
	Action   string              `json:"action"`
	Groups   []string            `json:"groups"`
	Mode     string              `json:"mode"`
}

type accountBatchRow struct {
	UID       string `json:"uid"`
	Provider  string `json:"provider,omitempty"`
	AccountID string `json:"account_id,omitempty"`
	Status    string `json:"status"`
	Detail    string `json:"detail"`
	Code      string `json:"code,omitempty"`
	Retryable bool   `json:"retryable,omitempty"`
}

// Local mutations only. The legacy uid branch preserves its one-write
// persistence behavior; composite references use per-account receipts.
func (h *Handler) accountBatch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var req accountBatchRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	if err := decoder.Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "请求格式不正确"})
		return
	}
	if decoder.Decode(new(any)) != io.EOF {
		writeJSON(w, 400, map[string]string{"error": "请求格式不正确"})
		return
	}
	if req.Accounts != nil {
		if len(req.UIDs) != 0 {
			writeJSON(w, 400, map[string]string{"error": "accounts 与 uids 不能同时指定"})
			return
		}
		h.accountReferenceBatch(w, r, req)
		return
	}
	if len(req.UIDs) == 0 || len(req.UIDs) > maxAccountBatch {
		writeJSON(w, 400, map[string]string{"error": "每批须选择 1–100 个账号"})
		return
	}
	switch req.Action {
	case "enable", "disable", "clear-cooldown", "clear-local", "groups":
	default:
		writeJSON(w, 400, map[string]string{"error": "不支持的批量操作"})
		return
	}
	uids := make([]string, 0, len(req.UIDs))
	seen := map[string]bool{}
	for _, uid := range req.UIDs {
		if strings.TrimSpace(uid) == "" || len(uid) > 200 {
			writeJSON(w, 400, map[string]string{"error": "账号 UID 无效"})
			return
		}
		if !seen[uid] {
			uids = append(uids, uid)
			seen[uid] = true
		}
	}
	if h.cfg.Pool == nil || (req.Action == "groups" && h.cfg.Groups == nil) {
		writeJSON(w, 503, map[string]string{"error": "账号或分组存储未启用"})
		return
	}
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	if r.Context().Err() != nil {
		return
	}
	rows := make([]accountBatchRow, 0, len(uids))
	regions := make(map[string]string, len(uids))
	for _, uid := range uids {
		row := accountBatchRow{UID: uid, Status: "success", Detail: "操作成功"}
		account := h.cfg.Pool.AuthByUID(uid)
		if account == nil {
			row.Status, row.Detail = "failed", "账号不存在"
			row.Code = "account_not_found"
		} else if st, ok := h.cfg.Pool.Status(uid); !ok {
			row.Status, row.Detail, row.Code = "failed", "账号不存在", "account_not_found"
		} else if st.Deleting {
			row.Status, row.Detail = "failed", "账号状态变化或正在删除"
			row.Code = "deletion_pending"
		} else if req.Action == "groups" {
			if err := h.ensureUnambiguousAccountID(r.Context(), uid); err != nil {
				row.Status = "failed"
				if errors.Is(err, errAmbiguousAccountID) {
					row.Detail = "ambiguous_account_id"
					row.Code = "ambiguous_account_id"
				} else {
					row.Detail = "账号状态暂不可用"
					row.Code = "account_state_unavailable"
				}
			} else {
				regions[uid] = account.Region()
			}
		} else {
			regions[uid] = account.Region()
		}
		rows = append(rows, row)
	}
	stop := false
	if req.Action == "groups" {
		issues, err := h.cfg.Groups.ChangeAccounts(regions, req.Groups, req.Mode)
		for i := range rows {
			if rows[i].Status == "failed" {
				continue
			}
			if issue := issues[rows[i].UID]; issue != nil {
				rows[i].Status, rows[i].Detail = "failed", issue.Error()
			} else if err != nil {
				rows[i].Status, rows[i].Detail = "failed", err.Error()
			} else {
				if h.finishManualGroups(rows[i].UID) != nil {
					rows[i].Status, rows[i].Detail = "failed", "分组保存待核对"
					stop = true
				} else {
					rows[i].Detail = "分组已保存"
				}
			}
		}
		stop = stop || err != nil
	} else {
		changed := false
		for i := range rows {
			if rows[i].Status == "failed" {
				continue
			}
			uid := rows[i].UID
			ok := true
			switch req.Action {
			case "enable":
				if err := h.workBuddyEnableIssue(uid); err != nil {
					e := registryError(err)
					rows[i].Status, rows[i].Detail, rows[i].Code = "failed", e.code, e.code
					continue
				}
				ok = h.cfg.Pool.Enable(uid)
			case "disable":
				h.cfg.Pool.Disable(uid, "manual disabled")
			case "clear-local":
				ok = h.cfg.Pool.ClearLocal(uid)
			case "clear-cooldown":
				ok = h.cfg.Pool.ClearCooldown(uid)
			}
			if !ok {
				rows[i].Status, rows[i].Detail = "failed", "账号已不存在，请刷新核对"
			} else {
				changed = true
			}
		}
		if changed {
			if err := h.cfg.Pool.FlushWithError(); err != nil {
				stop = true
				for i := range rows {
					if rows[i].Status == "success" {
						rows[i].Status, rows[i].Detail = "failed", "内存状态已变更，但持久化失败，请刷新核对后再操作"
					}
				}
			}
		}
	}
	writeJSON(w, 200, map[string]any{"results": rows, "stop": stop})
}

// Composite references are intentionally separate from the compatibility
// branch above: a mixed batch has per-provider transactions and receipts.
func (h *Handler) accountReferenceBatch(w http.ResponseWriter, r *http.Request, req accountBatchRequest) {
	refs, err := normalizedRegistryRefs(*req.Accounts, maxAccountBatch)
	if err != nil {
		writeRegistryActionError(w, err)
		return
	}
	switch req.Action {
	case "enable", "disable", "clear-cooldown", "clear-local", "groups", "delete":
	default:
		writeJSON(w, 400, map[string]string{"error": "unsupported_account_action"})
		return
	}
	mode := registryGroupMode(req.Mode)
	if req.Action == "groups" && mode != "replace" && mode != "add" && mode != "remove" {
		writeJSON(w, 400, map[string]string{"error": "invalid_group_mode"})
		return
	}
	rows := make([]accountBatchRow, 0, len(refs))
	stop := false
	for _, ref := range refs {
		if r.Context().Err() != nil {
			stop = true
			break
		}
		row := accountBatchRow{Provider: ref.Provider, AccountID: ref.AccountID, Status: "success", Detail: "操作成功"}
		if req.Action == "clear-local" {
			row.Detail = "已清本地冷却与熔断，保留认证、余额及上游限制"
		}
		if req.Action == "clear-cooldown" {
			if ref.Provider == "workbuddy" {
				row.Detail = "冷却与熔断已清除"
			} else if ref.Provider == "raccoon" {
				row.Detail = "已清除本地冷却和熔断，保留授权、余额及上游账号和模型限制"
			} else {
				row.Detail = "已清临时冷却；认证、余额、显式配额窗口及熔断状态保留"
			}
		}
		if ref.Provider == "workbuddy" {
			row.UID = ref.AccountID
		}
		if err := h.registryLocalAction(r, ref, req.Action, req.Groups, mode); err != nil {
			e := registryError(err)
			row.Status = "failed"
			row.Detail = e.code
			row.Code = e.code
			row.Retryable = e.retryable
			if e.status >= 500 {
				stop = true
			}
		}
		rows = append(rows, row)
		if stop {
			break
		}
	}
	// Every selected item has an identity-bearing receipt, including work not
	// attempted after cancellation or a storage failure.
	for _, ref := range refs[len(rows):] {
		row := accountBatchRow{Provider: ref.Provider, AccountID: ref.AccountID, Status: "skipped", Detail: "batch_stopped", Code: "batch_stopped", Retryable: true}
		if ref.Provider == "workbuddy" {
			row.UID = ref.AccountID
		}
		rows = append(rows, row)
	}
	writeJSON(w, 200, map[string]any{"results": rows, "stop": stop})
}
