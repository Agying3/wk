package server

import (
	"context"

	"workbuddy2api/internal/provider"
	rc "workbuddy2api/internal/providers/raccoon"
)

// failed is empty for preflight errors. Otherwise completed is the durable
// prefix and must be returned even if a later action fails.
func (h *Handler) patchRaccoonAccount(ctx context.Context, id string, patch registryPatch) (completed []string, failed string, err error) {
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	return h.patchRaccoonAccountLocked(ctx, id, patch)
}

// The registry adapter retains the same lock through its final read projection.
func (h *Handler) patchRaccoonAccountLocked(ctx context.Context, id string, patch registryPatch) (completed []string, failed string, err error) {
	completed = []string{}
	if patch.Models != nil || patch.Label != nil && len(*patch.Label) > 200 || patch.Label == nil && patch.LabelRevision != "" || patch.PolicyRevision != "" {
		return completed, "", rc.Fail(400, "invalid_account_patch")
	}
	if patch.Groups != nil && patch.Enabled != nil && *patch.Enabled {
		return completed, "", rc.Fail(400, "enable_in_separate_request")
	}
	if err := ctx.Err(); err != nil {
		return completed, "", err
	}
	if h.cfg.Raccoon == nil {
		return completed, "", rc.Fail(503, "raccoon_unavailable")
	}
	account, err := h.cfg.Raccoon.Get(ctx, id)
	if err != nil {
		return completed, "", err
	}
	if account.Deleted {
		return completed, "", rc.Fail(409, "deletion_pending")
	}
	if patch.LabelRevision != "" && patch.LabelRevision != account.LabelRevision() {
		return completed, "", rc.Fail(409, "raccoon_label_changed")
	}
	if patch.Groups != nil {
		if h.cfg.Groups == nil || h.cfg.Groups.CheckShared() != nil {
			return completed, "", rc.Fail(503, "group_store_unavailable")
		}
		if err := h.raccoonGroups(*patch.Groups); err != nil {
			return completed, "", err
		}
	}
	if patch.Enabled != nil && *patch.Enabled {
		if len(account.PendingGroups) > 0 {
			return completed, "", rc.Fail(409, "group_required")
		}
		if account.Version == 0 {
			return completed, "", rc.Fail(409, "authorization_required")
		}
		if h.cfg.Groups == nil || h.cfg.Groups.CheckShared() != nil {
			return completed, "", rc.Fail(503, "group_store_unavailable")
		}
		registered := h.cfg.Groups.RegisteredGroups(provider.GroupKey(provider.Raccoon, id))
		if len(registered) == 0 {
			return completed, "", rc.Fail(409, "group_required")
		}
		if err := h.raccoonGroups(registered); err != nil {
			return completed, "", err
		}
	}
	if patch.Enabled != nil && !*patch.Enabled {
		if err := h.raccoonActionContextLocked(ctx, id, "disable", nil, ""); err != nil {
			return completed, "disable", err
		}
		completed = append(completed, "disable")
	}
	if patch.Groups != nil {
		if err := h.raccoonActionContextLocked(ctx, id, "groups", *patch.Groups, "replace"); err != nil {
			return completed, "groups", err
		}
		completed = append(completed, "groups")
	}
	if patch.Label != nil {
		if err := h.cfg.Raccoon.SetLabel(ctx, id, *patch.Label, patch.LabelRevision); err != nil {
			return completed, "label", err
		}
		completed = append(completed, "label")
	}
	if patch.Enabled != nil && *patch.Enabled {
		if err := h.raccoonActionContextLocked(ctx, id, "enable", nil, ""); err != nil {
			return completed, "enable", err
		}
		completed = append(completed, "enable")
	}
	return completed, "", nil
}
