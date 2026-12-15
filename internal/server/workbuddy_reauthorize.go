package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/provider"
)

type workBuddyReplacement struct {
	account          *auth.Auth
	before, supplied auth.Credentials
	issue            string
}

// Keep replacement separate from enrollment. A client talking to an older
// server must never silently fall back to creating new accounts.
func (h *Handler) workBuddyReauthorize(w http.ResponseWriter, r *http.Request) {
	if !h.validAPIKey(r) && !h.playgroundSameOrigin(r) {
		transferError(w, 403, "origin_rejected")
		return
	}
	var req accountImportRequest
	if !decodeTransfer(w, r, &req) {
		return
	}
	if h.cfg.Upstream == nil || h.cfg.Pool == nil || h.cfg.AuthDir == "" {
		transferError(w, 503, "授权服务不可用")
		return
	}
	if req.RunGrowthTasks || req.Nickname != "" || len(req.Groups) != 0 || req.GroupMode != "" && req.GroupMode != "source" {
		transferError(w, 400, "更新授权不能同时修改分组、昵称或执行任务")
		return
	}
	if !h.beginAccountTransfer(w) {
		return
	}
	defer h.accountTransferMu.Unlock()
	doc, err := openAccountImport(req)
	if err != nil {
		transferError(w, 400, err.Error())
		return
	}
	rows := make([]accountImportRow, 0, len(doc.Accounts))
	items := make(map[string]workBuddyReplacement, len(doc.Accounts))
	var revisions []string
	for _, entry := range doc.Accounts {
		next, _ := auth.Parse(entry.Credential)
		id := next.UID
		row := accountImportRow{UID: id, Region: next.Region(), DeviceAction: "reauthorize"}
		a := h.cfg.Pool.AuthByUID(id)
		st, found := h.cfg.Pool.Status(id)
		item := workBuddyReplacement{account: a, supplied: next.Snapshot()}
		if a != nil {
			item.before = a.Snapshot()
		}
		switch {
		case !found || a == nil || item.before.FilePath == "":
			row.Issue = "未找到可更新的本地账号"
		case h.ensureUnambiguousAccountID(r.Context(), id) != nil:
			row.Issue = "账号归属不明确"
		case st.Deleting || len(st.PendingGroups) > 0 || st.InFlight != 0:
			row.Issue = "账号繁忙或有未完成的管理操作"
		case next.Region() != a.Region() || next.EnterpriseID != item.before.EnterpriseID:
			row.Issue = "账号区域或企业不匹配"
		case next.RefreshToken == "" || next.ExpiresAt <= time.Now().Unix():
			row.Issue = "需要未过期且含刷新令牌的完整授权"
		default:
			row.Nickname = st.Nickname
			row.DevicePlatform = item.before.DeviceProfile.Platform
			row.Groups = h.managedAccountGroups(id, provider.WorkBuddy)
		}
		item.issue = row.Issue
		// Only the final confirmation digest leaves the handler.
		version, _ := json.Marshal([]any{item.before.UID, item.before.EnterpriseID, item.before.Domain, item.before.AccessToken, item.before.RefreshToken, item.before.ExpiresAt, item.before.Authority, st.PolicyRevision, st.Disabled})
		revisions = append(revisions, importDigest(version, id))
		rows = append(rows, row)
		items[id] = item
	}
	if h.cfg.Pool.SharedError() != nil || h.cfg.Groups != nil && h.cfg.Groups.CheckShared() != nil {
		transferError(w, 503, "账号存储不可用")
		return
	}
	raw, _ := json.Marshal(doc.Accounts)
	digest := importDigest(raw, rows, revisions...)
	if strings.HasSuffix(r.URL.Path, "/preview") {
		writeJSON(w, 200, map[string]any{"accounts": rows, "count": len(rows), "preview_id": digest})
		return
	}
	if req.PreviewID != digest {
		transferError(w, 409, "授权或账号状态已变化，请重新预览")
		return
	}
	ids, err := transferUIDs(req.UIDs)
	if err != nil {
		transferError(w, 400, err.Error())
		return
	}
	for _, id := range ids {
		if _, ok := items[id]; !ok {
			transferError(w, 400, "所选账号不在文件中")
			return
		}
	}
	var results []map[string]any
	success, stop := 0, false
	for _, id := range ids {
		item := items[id]
		response := map[string]any{"uid": id, "ok": false}
		switch {
		case stop || r.Context().Err() != nil:
			response["cancelled"] = true
			response["detail"] = "尚未提交，请重新预览"
		case item.issue != "":
			response["detail"] = item.issue
		default:
			detail, pending, ok := h.replaceWorkBuddyCredential(r.Context(), item)
			response["ok"], response["pending"], response["detail"] = ok, pending, detail
			if ok {
				success++
			} else {
				stop = true
			}
		}
		results = append(results, response)
	}
	writeJSON(w, 200, map[string]any{"results": results, "success": success, "stop": stop})
}

func (h *Handler) replaceWorkBuddyCredential(ctx context.Context, item workBuddyReplacement) (string, bool, bool) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// The request uses the existing device and region. Never hold an admin,
	// credential or pool lock across the remote identity request.
	next, err := h.cfg.Upstream.VerifyReplacement(ctx, item.before, item.supplied)
	if err != nil {
		return "身份核验或续期未通过，本地未更新，请核对原授权是否已轮换", false, false
	}
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	if ctx.Err() != nil || h.ensureUnambiguousAccountID(ctx, item.before.UID) != nil {
		return "账号状态已变化，未提交。上游可能已轮换，请核对授权", false, false
	}
	written := false
	err = auth.WithCredentialWrite(ctx, item.before.FilePath, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := h.cfg.Pool.ReplaceVerified(item.account, item.before, next); err != nil {
			return err
		}
		written = true
		return h.cfg.Pool.SharedError()
	})
	if err != nil {
		if written {
			return "凭据已写入，存储提交未确认，请核对后再操作", true, false
		}
		if errors.Is(err, auth.ErrStaleCredentials) {
			return "凭据已变化或账号繁忙，未提交。上游可能已轮换，请先核对授权", false, false
		}
		return "凭据写入失败，上游可能已轮换，请核对账号和授权文件", false, false
	}
	if h.cfg.Collection != nil {
		h.cfg.Collection.Forget(item.before.UID)
	}
	return "授权已更新，保留原启停、分组、设备和调度设置", false, true
}
