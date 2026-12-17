package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
)

func (h *Handler) enableAccount(w http.ResponseWriter, r *http.Request) {
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	uid := strings.TrimSpace(r.PathValue("uid"))
	if uid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "账号 UID 不能为空"})
		return
	}
	if err := h.applyWorkBuddyActionLocked(r.Context(), uid, "enable"); err != nil {
		writeRegistryActionError(w, err)
		return
	}
	h.cfg.Pool.Flush()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "message": "账号已启用"})
}

func (h *Handler) disableAccount(w http.ResponseWriter, r *http.Request) {
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	uid := strings.TrimSpace(r.PathValue("uid"))
	if uid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "账号 UID 不能为空"})
		return
	}
	if err := h.applyWorkBuddyActionLocked(r.Context(), uid, "disable"); err != nil {
		if registryError(err).status == 404 {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		} else {
			writeRegistryActionError(w, err)
		}
		return
	}
	h.cfg.Pool.Flush()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "message": "账号已禁用"})
}

func (h *Handler) deleteAccount(w http.ResponseWriter, r *http.Request) {
	uid := strings.TrimSpace(r.PathValue("uid"))
	if uid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "账号 UID 不能为空"})
		return
	}
	if err := h.deleteWorkBuddyAccount(r.Context(), uid); err != nil {
		e := registryError(err)
		if e.code == "collection_cleanup_pending" || e.code == "proxy_cleanup_pending" {
			writeRegistryActionError(w, err)
			return
		}
		writeJSON(w, e.status, map[string]string{"error": e.code})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "message": "账号已删除"})
}

// The tombstone and cleanup order belong to the service, not either route.
func (h *Handler) deleteWorkBuddyAccount(ctx context.Context, uid string) error {
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := h.ensureUnambiguousAccountID(ctx, uid); err != nil {
		if errors.Is(err, errAmbiguousAccountID) {
			return &registryActionError{409, "ambiguous_account_id", false}
		}
		return &registryActionError{503, "account_state_unavailable", true}
	}
	if h.cfg.Pool == nil {
		return &registryActionError{404, "账号不存在", false}
	}
	account, busy, err := h.cfg.Pool.BeginDelete(uid)
	if err != nil {
		return &registryActionError{503, "account_delete_pending", true}
	}
	if busy {
		return &registryActionError{409, "account_busy", true}
	}
	if account == nil {
		return &registryActionError{404, "account_not_found", false}
	}
	if err = h.cleanupMembership(uid); err != nil {
		var pending *registryActionError
		if errors.As(err, &pending) {
			return pending
		}
		return &registryActionError{503, "membership_cleanup_pending", true}
	}
	if err = h.removeAccountFile(uid, account); err != nil {
		return &registryActionError{500, "credential_cleanup_pending", true}
	}
	if removed, _ := h.cfg.Pool.Remove(uid); !removed || h.cfg.Pool.SharedError() != nil || h.cfg.Pool.FlushWithError() != nil {
		return &registryActionError{503, "account_delete_pending", true}
	}
	return nil
}

func (h *Handler) clearCooldownAccount(w http.ResponseWriter, r *http.Request) {
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	uid := strings.TrimSpace(r.PathValue("uid"))
	if uid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "账号 UID 不能为空"})
		return
	}
	if err := h.applyWorkBuddyActionLocked(r.Context(), uid, "clear-cooldown"); err != nil {
		if registryError(err).status == 404 {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "账号不存在"})
		} else {
			writeRegistryActionError(w, err)
		}
		return
	}
	h.cfg.Pool.Flush()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "message": "冷却与熔断已清除"})
}
