package server

import (
	"context"
	"errors"

	"workbuddy2api/internal/codeartsruntime"
)

// updateCodeArtsAccount owns the complete disable-first transition. Both the
// old provider endpoint and registry patches call it without constructing HTTP.
func (h *Handler) updateCodeArtsAccount(ctx context.Context, id string, patch registryPatch) (codeartsruntime.Account, error) {
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	if err := ctx.Err(); err != nil {
		return codeartsruntime.Account{}, err
	}
	if h.cfg.CodeArts == nil {
		return codeartsruntime.Account{}, codeartsruntime.ErrUnavailable
	}
	if _, err := h.cfg.CodeArts.Get(ctx, id); err != nil {
		return codeartsruntime.Account{}, err
	}
	if patch.Groups != nil && patch.Enabled != nil && *patch.Enabled {
		return codeartsruntime.Account{}, &registryActionError{400, "enable_in_separate_request", false}
	}
	change := codeartsruntime.Patch{Enabled: patch.Enabled, Label: patch.Label, Models: patch.Models}
	if err := codeartsruntime.ValidatePatch(change); err != nil {
		return codeartsruntime.Account{}, err
	}
	if patch.Groups != nil {
		if err := h.ensureUnambiguousAccountID(ctx, id); err != nil {
			return codeartsruntime.Account{}, err
		}
		if h.cfg.Groups == nil {
			return codeartsruntime.Account{}, codeartsruntime.ErrAuthority
		}
		if err := h.validateCodeArtsGroups(*patch.Groups); err != nil {
			if errors.Is(err, codeartsruntime.ErrAuthority) {
				return codeartsruntime.Account{}, err
			}
			return codeartsruntime.Account{}, &registryActionError{400, "invalid_codearts_groups", false}
		}
		if err := h.cfg.CodeArts.SetEnabled(ctx, id, false); err != nil {
			return codeartsruntime.Account{}, err
		}
		if err := h.cfg.Groups.SetAccountGroups(id, *patch.Groups); err != nil {
			return codeartsruntime.Account{}, codeartsruntime.ErrAuthority
		}
	}
	if patch.Enabled != nil && *patch.Enabled {
		if err := h.ensureUnambiguousAccountID(ctx, id); err != nil {
			return codeartsruntime.Account{}, err
		}
		if h.cfg.Groups == nil || h.cfg.Groups.CheckShared() != nil {
			return codeartsruntime.Account{}, codeartsruntime.ErrAuthority
		}
		memberships := h.cfg.Groups.SnapshotAccountGroups()[id]
		if h.cfg.Groups.CheckShared() != nil {
			return codeartsruntime.Account{}, codeartsruntime.ErrAuthority
		}
		if len(memberships) == 0 || h.validateCodeArtsGroups(memberships) != nil {
			return codeartsruntime.Account{}, &registryActionError{400, "codearts_group_required", false}
		}
	}
	if err := h.cfg.CodeArts.Update(ctx, id, change); err != nil {
		return codeartsruntime.Account{}, err
	}
	return h.cfg.CodeArts.Get(ctx, id)
}

func (h *Handler) deleteCodeArtsAccount(ctx context.Context, id string) error {
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if h.cfg.CodeArts == nil {
		return codeartsruntime.ErrUnavailable
	}
	// Do not require Get: Delete also completes a previous tombstone's secret
	// cleanup. A WorkBuddy account with this bare group key blocks cleanup.
	if h.cfg.Pool != nil {
		account := h.cfg.Pool.AuthByUID(id)
		if h.cfg.Pool.SharedError() != nil {
			return codeartsruntime.ErrAuthority
		}
		if account != nil {
			return errAmbiguousAccountID
		}
	}
	if err := h.cfg.CodeArts.Delete(ctx, id); err != nil {
		return err
	}
	if h.cfg.Groups != nil {
		if err := h.cfg.Groups.SetAccountGroups(id, []string{}); err != nil {
			return codeartsruntime.ErrAuthority
		}
	}
	return nil
}
