package server

import (
	"context"
	"slices"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/provider"
)

// A plan is input only. Building one performs no reads or mutations. Execution
// revalidates live state under each provider's existing management lock.
type accountActionPlan struct {
	reference accountReference
	action    string
	groups    []string
	mode      string
}

func planAccountAction(ref accountReference, action string, names []string, mode string) (accountActionPlan, error) {
	if !validAccountReference(ref) {
		return accountActionPlan{}, codeartsruntime.ErrNotFound
	}
	switch action {
	case "enable", "disable", "delete", "clear-cooldown", "clear-local", "groups":
	default:
		return accountActionPlan{}, &registryActionError{400, "unsupported_account_action", false}
	}
	mode = registryGroupMode(mode)
	if action == "groups" && mode != "replace" && mode != "add" && mode != "remove" {
		return accountActionPlan{}, &registryActionError{400, "invalid_group_mode", false}
	}
	return accountActionPlan{reference: ref, action: action, groups: slices.Clone(names), mode: mode}, nil
}

func (h *Handler) executeAccountAction(ctx context.Context, plan accountActionPlan) error {
	return h.executeAccountActionWithAdmission(ctx, plan, nil)
}

// admission is a caller policy, not HTTP authentication inside the service.
// It runs after identity checks, at the legacy provider mutation boundary.
func (h *Handler) executeAccountActionWithAdmission(ctx context.Context, plan accountActionPlan, admission func(accountActionPlan) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ref, action := plan.reference, plan.action
	if ref.Provider == provider.Raccoon {
		if action == "clear-local" {
			action = "clear-cooldown"
		}
		return h.raccoonActionContext(ctx, ref.AccountID, action, plan.groups, plan.mode)
	}
	if action == "groups" || action == "delete" {
		if err := h.ensureUnambiguousAccountID(ctx, ref.AccountID); err != nil {
			return err
		}
	}
	// CodeArts tombstones must reach Delete for idempotent secret cleanup.
	if action != "delete" || ref.Provider != provider.CodeArts {
		if _, err := h.registryAccount(ctx, ref); err != nil {
			return err
		}
	}
	if action == "groups" {
		return h.changeRegistryGroups(ctx, ref, plan.groups, plan.mode)
	}
	if ref.Provider == provider.CodeArts {
		if h.cfg.CodeArts == nil {
			return codeartsruntime.ErrUnavailable
		}
		if action == "clear-cooldown" {
			return h.cfg.CodeArts.ClearCooldown(ctx, ref.AccountID)
		}
		if action != "enable" && action != "disable" && action != "delete" {
			return &registryActionError{400, "unsupported_account_action", false}
		}
		if admission != nil {
			if err := admission(plan); err != nil {
				return err
			}
		}
		var err error
		switch action {
		case "delete":
			err = h.deleteCodeArtsAccount(ctx, ref.AccountID)
		case "enable", "disable":
			enabled := action == "enable"
			_, err = h.updateCodeArtsAccount(ctx, ref.AccountID, registryPatch{Enabled: &enabled})
		default:
			return &registryActionError{400, "unsupported_account_action", false}
		}
		if err != nil {
			// Retain the composite action API's existing status/error contract,
			// while the patch API exposes provider-specific typed errors.
			if err == errAmbiguousAccountID {
				return err
			}
			status, _, _ := codeArtsFailure(err)
			if actionError, ok := err.(*registryActionError); ok {
				status = actionError.status
			}
			if status == 409 || status == 429 {
				return codeartsruntime.ErrBusy
			}
			return &registryActionError{status, "account_action_failed", status >= 500}
		}
		return nil
	}
	if action == "delete" {
		return h.deleteWorkBuddyAccount(ctx, ref.AccountID)
	}
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	if err := h.applyWorkBuddyActionLocked(ctx, ref.AccountID, action); err != nil {
		return err
	}
	if h.cfg.Pool.FlushWithError() != nil {
		return &registryActionError{503, "account_persistence_failed", true}
	}
	return nil
}

// No persistence here: legacy UID batches explicitly flush exactly once after
// applying their valid items. Composite actions explicitly flush per item.
func (h *Handler) applyWorkBuddyActionLocked(ctx context.Context, id, action string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := h.workBuddyActionIssue(id, action); err != nil {
		return err
	}
	ok := true
	switch action {
	case "enable":
		ok = h.cfg.Pool.Enable(id)
	case "disable":
		h.cfg.Pool.Disable(id, "manual disabled")
	case "clear-cooldown":
		ok = h.cfg.Pool.ClearCooldown(id)
	case "clear-local":
		ok = h.cfg.Pool.ClearLocal(id)
	default:
		return &registryActionError{400, "unsupported_account_action", false}
	}
	if !ok {
		return codeartsruntime.ErrNotFound
	}
	return nil
}

func (h *Handler) workBuddyActionIssue(id, action string) error {
	if h.cfg.Pool == nil {
		return codeartsruntime.ErrNotFound
	}
	status, ok := h.cfg.Pool.Status(id)
	if h.cfg.Pool.SharedError() != nil {
		return codeartsruntime.ErrAuthority
	}
	if !ok {
		return codeartsruntime.ErrNotFound
	}
	if status.Deleting {
		return &registryActionError{409, "deletion_pending", false}
	}
	if action == "enable" && len(status.PendingGroups) > 0 {
		return &registryActionError{409, "group_required", false}
	}
	return nil
}
