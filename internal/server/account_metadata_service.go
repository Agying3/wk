package server

import (
	"context"
	"errors"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
)

// There is no durable CodeArts group-import intent. Once the staged account
// exists, an absent or different membership cannot be distinguished from an
// administrator edit, even when the original import was interrupted.
func (h *Handler) codeArtsMetadataGroups(ctx context.Context, account codeartsruntime.Account, targets []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := h.ensureUnambiguousAccountID(ctx, account.ID); err != nil {
		return err
	}
	if h.cfg.Groups == nil {
		return codeartsruntime.ErrAuthority
	}
	current, registered, err := h.cfg.Groups.RegisteredMembership(account.ID)
	if err != nil {
		return codeartsruntime.ErrAuthority
	}
	if !registered || !groups.EqualMemberships(current, targets) {
		return &registryActionError{409, "metadata_groups_conflict", false}
	}
	return nil
}

func (h *Handler) importCodeArtsMetadata(ctx context.Context, entry accountMetadataEntry) (codeartsruntime.Account, error) {
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	if err := ctx.Err(); err != nil {
		return codeartsruntime.Account{}, err
	}
	if h.cfg.CodeArts == nil {
		return codeartsruntime.Account{}, codeartsruntime.ErrUnavailable
	}
	if err := h.validateCodeArtsGroups(entry.Groups); err != nil {
		return codeartsruntime.Account{}, err
	}
	// Repeat preview under the management lock. The request's preview may be
	// stale after a manual regroup, deletion, authorization, or another import.
	existing, err := h.cfg.CodeArts.PreviewMetadata(ctx, entry.Label, entry.ManualModels, entry.SourceAccountID)
	if err != nil {
		return codeartsruntime.Account{}, err
	}
	if existing.ID != "" {
		return existing, h.codeArtsMetadataGroups(ctx, existing, entry.Groups)
	}
	account, created, err := h.cfg.CodeArts.StageMetadataWithReceipt(ctx, entry.Label, entry.ManualModels, entry.SourceAccountID)
	if err != nil {
		return codeartsruntime.Account{}, err
	}
	if !created {
		return account, h.codeArtsMetadataGroups(ctx, account, entry.Groups)
	}
	if err := h.ensureUnambiguousAccountID(ctx, account.ID); err != nil {
		return account, err
	}
	if err := ctx.Err(); err != nil {
		return account, err
	}
	// Resume is a conditional membership write and cannot replace a group
	// assignment installed between account staging and this transaction.
	if err := h.cfg.Groups.ResumeAccountGroups(account.ID, provider.CodeArts, groups.RegionCN, entry.Groups); err != nil {
		if errors.Is(err, groups.ErrMembershipChanged) {
			return account, &registryActionError{409, "metadata_groups_conflict", false}
		}
		return account, &registryActionError{503, "group_update_failed", true}
	}
	return account, nil
}
