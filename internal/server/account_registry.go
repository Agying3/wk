package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/provider"
	rc "workbuddy2api/internal/providers/raccoon"
)

type accountReference struct {
	Provider  string `json:"provider"`
	AccountID string `json:"account_id"`
}

// The old /status and uid routes keep their WorkBuddy-only semantics.
// The existing batch registration dispatches composite references itself.
func (h *Handler) registerAccountRegistry(mux *http.ServeMux) {
	mux.HandleFunc("POST /admin/providers/workbuddy/accounts/reauthorize/preview", h.withFrontend(h.workBuddyReauthorize))
	mux.HandleFunc("POST /admin/providers/workbuddy/accounts/reauthorize", h.withFrontend(h.workBuddyReauthorize))
	mux.HandleFunc("PUT /admin/providers/workbuddy/accounts/{id}/scheduling", h.withFrontend(h.workBuddyScheduling))
	mux.HandleFunc("GET /admin/accounts", h.withFrontend(h.accountRegistryList))
	mux.HandleFunc("GET /admin/accounts/{provider}/{account_id}", h.withFrontend(h.accountRegistryDetail))
	mux.HandleFunc("PATCH /admin/accounts/{provider}/{account_id}", h.withFrontend(h.accountRegistryPatch))
	mux.HandleFunc("DELETE /admin/accounts/{provider}/{account_id}", h.withFrontend(h.accountRegistryDelete))
	mux.HandleFunc("POST /admin/accounts/export/v2", h.withFrontend(h.accountMetadataExport))
	mux.HandleFunc("POST /admin/accounts/import/preview/v2", h.withFrontend(h.accountMetadataPreview))
	mux.HandleFunc("POST /admin/accounts/import/v2", h.withFrontend(h.accountMetadataImport))
}

func validAccountReference(ref accountReference) bool {
	return (ref.Provider == provider.WorkBuddy || ref.Provider == provider.CodeArts || ref.Provider == provider.Raccoon) && validTransferUID(ref.AccountID)
}

func accountReferenceFromRequest(r *http.Request) accountReference {
	return accountReference{Provider: r.PathValue("provider"), AccountID: r.PathValue("account_id")}
}

func registryProviderState(available, configured bool, code string) map[string]any {
	out := map[string]any{"available": available, "configured": configured}
	if code != "" {
		out["error"] = map[string]any{"code": code, "retryable": configured}
	}
	return out
}

func (h *Handler) registrySnapshot(ctx context.Context) ([]map[string]any, map[string]any, bool) {
	rows := []map[string]any{}
	providers := map[string]any{}
	failed := false
	if h.cfg.Pool == nil {
		providers[provider.WorkBuddy] = registryProviderState(false, false, "not_configured")
	} else {
		statuses := h.cfg.Pool.List()
		if h.cfg.Pool.SharedError() != nil {
			failed = true
			providers[provider.WorkBuddy] = registryProviderState(false, true, "account_store_unavailable")
		} else {
			providers[provider.WorkBuddy] = registryProviderState(true, true, "")
			snapshots := h.workBuddyModelSnapshots(statuses, nil, true)
			for _, status := range statuses {
				rows = append(rows, h.workBuddyRegistryRow(status, snapshots[status.UID]))
			}
		}
	}
	if h.cfg.CodeArts == nil {
		providers[provider.CodeArts] = registryProviderState(false, false, "not_configured")
	} else {
		accounts, err := h.cfg.CodeArts.StateView(ctx)
		if err != nil {
			failed = true
			providers[provider.CodeArts] = registryProviderState(false, true, "account_store_unavailable")
		} else {
			providers[provider.CodeArts] = registryProviderState(true, true, "")
			for _, account := range accounts {
				rows = append(rows, h.codeArtsRegistryRow(account))
			}
		}
	}
	if h.cfg.Raccoon != nil {
		all, e := h.cfg.Raccoon.List(ctx)
		if e != nil {
			providers[provider.Raccoon] = registryProviderState(false, true, "account_store_unavailable")
			failed = true
		} else {
			providers[provider.Raccoon] = registryProviderState(true, true, "")
			for _, a := range all {
				rows = append(rows, raccoonRow(a))
			}
		}
	} else if h.cfg.RaccoonEnabled {
		providers[provider.Raccoon] = registryProviderState(false, true, "account_store_unavailable")
		failed = true
	}
	// Membership is a separate authority. Do not turn its failure into an
	// invented default-group assignment in a management projection.
	memberships := map[string][]string{}
	if h.cfg.Groups != nil {
		memberships = h.cfg.Groups.SnapshotAccountGroups()
	}
	if h.cfg.Groups != nil && h.cfg.Groups.CheckShared() != nil {
		failed = true
		for _, row := range rows {
			row["groups"] = nil
			row["groups_error"] = "group_store_unavailable"
		}
	} else {
		byID := map[string]int{}
		for _, row := range rows {
			byID[provider.GroupKey(row["provider"].(string), row["account_id"].(string))]++
		}
		for _, row := range rows {
			id, source := row["account_id"].(string), row["provider"].(string)
			id = provider.GroupKey(source, id)
			if byID[id] > 1 {
				row["groups"] = nil
				row["groups_error"] = "ambiguous_account_id"
				failed = true
				continue
			}
			if gs, ok := memberships[id]; ok {
				row["groups"] = append([]string{}, gs...)
			} else if source == provider.WorkBuddy {
				row["groups"] = []string{groups.DefaultGroup}
			} else {
				row["groups"] = []string{}
			}
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a["provider"] != b["provider"] {
			return a["provider"].(string) < b["provider"].(string)
		}
		return a["account_id"].(string) < b["account_id"].(string)
	})
	return rows, providers, failed
}

func (h *Handler) workBuddyRegistryRow(s pool.Status, data json.RawMessage) map[string]any {
	state, reason := "available", ""
	switch {
	case s.Disabled:
		state, reason = "disabled", workBuddyDisabledReason(s)
	case !s.AuthUntil.IsZero() && time.Now().Before(s.AuthUntil):
		state, reason = "unavailable", "authentication_isolated"
	case time.Now().Before(s.BreakerUntil):
		state, reason = "cooldown", "circuit_breaker"
	case s.Cooling:
		state, reason = "cooldown", s.CoolKind
	case s.Scheduling.Block("", s.EffectiveCredits, s.CreditUpdatedAt > 0 && s.UnknownCharges == 0, false) != "":
		state, reason = "unavailable", "reserve_credits"
	}
	name := s.Label
	if name == "" {
		name = s.Nickname
	}
	modelCooldowns := map[string]any{}
	for model, cooldown := range s.ModelCooldowns {
		modelCooldowns[model] = map[string]any{"until": cooldown.Until, "remaining_sec": cooldown.RemainingSec}
	}
	models, catalog := workBuddyCatalog(s, reason, data)
	return map[string]any{
		"provider": provider.WorkBuddy, "account_id": s.UID, "uid": s.UID,
		"name": name, "label": s.Label, "nickname": s.Nickname,
		"disabled_reason": workBuddyDisabledReason(s), "pending_groups": s.PendingGroups,
		"weight": s.Scheduling.WeightFactor(), "policy_revision": s.PolicyRevision, "disabled_models": s.Scheduling.DisabledModels, "reserve_credits": s.Scheduling.ReserveCredits,
		"unknown_charges": s.UnknownCharges, "balance_known": s.CreditUpdatedAt > 0 && s.UnknownCharges == 0,
		"renewable": s.HasRefresh, "available": state == "available",
		"region": s.Region, "enabled": !s.Disabled, "state": state,
		"availability": state, "availability_reason": reason,
		"groups": []string{}, "models": models, "catalog": catalog,
		"in_flight": s.InFlight, "cooldown_until": s.Until, "model_cooldowns": modelCooldowns,
		"expires_at":       s.TokenExpiresAt,
		"token_expires_at": s.TokenExpiresAt, "until": s.Until, "reason": reason,
		"credits": s.Credits, "estimated_spent": s.EstimatedSpent, "effective_credits": s.EffectiveCredits,
		"capacity_size": s.CapacitySize, "capacity_remain": s.CapacityRemain, "capacity_used": s.CapacityUsed,
		"cycle_capacity_size": s.CycleCapacitySize, "cycle_capacity_remain": s.CycleCapacityRemain, "cycle_capacity_used": s.CycleCapacityUsed,
		"credit_updated_at": s.CreditUpdatedAt, "cooling": s.Cooling, "cool_kind": s.CoolKind, "cool_remaining_sec": s.CoolRemaining,
		"auth_until": s.AuthUntil, "disabled": s.Disabled, "success_count": s.SuccessCount, "err_total": s.ErrTotal,
		"risk_strikes": s.RiskStrikes, "last_success": s.LastSuccessTime, "last_err": s.LastErrTime, "last_error_at": s.LastErrTime,
		"breaker_fails": s.BreakerFails, "breaker_until": s.BreakerUntil,
		"capabilities": map[string]any{"actions": workBuddyActions(s), "label": !s.Deleting, "manual_models": false, "scheduling": !s.Deleting, "online_actions": true},
	}
}

func (h *Handler) codeArtsRegistryRow(a codeartsruntime.Account) map[string]any {
	return map[string]any{
		"provider": provider.CodeArts, "account_id": a.ID, "name": a.Label, "label": a.Label,
		"source_ref": a.SourceRef,
		"region":     a.Region, "enabled": a.Enabled, "state": a.State,
		"availability": a.Availability, "availability_reason": a.AvailabilityReason,
		"groups": []string{}, "models": a.Models,
		"manual_models": a.ManualModels, "discovered_models": a.DiscoveredModels, "model_discovery": a.ModelDiscovery,
		"credential_status": a.CredentialStatus, "expires_at": a.ExpiresAt,
		"in_flight": a.InFlight, "cooldown_until": a.CooldownUntil, "blocked_models": a.BlockedModels,
		"refresh_status": a.RefreshStatus, "refresh_error": a.RefreshError, "last_error": a.LastError,
		"capabilities": map[string]any{"actions": []string{"enable", "disable", "groups", "delete", "clear-cooldown"}, "label": true, "manual_models": true, "chat": a.Capabilities.Chat, "tools": a.Capabilities.Tools, "images": a.Capabilities.Images, "sign_in": a.Capabilities.SignIn, "balance": a.Capabilities.Balance},
	}
}

func (h *Handler) accountRegistryList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	rows, sources, partial := h.registrySnapshot(ctx)
	status := http.StatusOK
	if partial && len(rows) == 0 {
		anyAvailable := false
		for _, raw := range sources {
			if raw.(map[string]any)["available"] == true {
				anyAvailable = true
			}
		}
		if !anyAvailable {
			status = http.StatusServiceUnavailable
		}
	}
	writeJSON(w, status, map[string]any{"accounts": rows, "providers": sources, "partial": partial})
}

func (h *Handler) registryAccount(ctx context.Context, ref accountReference) (map[string]any, error) {
	if !validAccountReference(ref) {
		return nil, codeartsruntime.ErrNotFound
	}
	if ref.Provider == provider.Raccoon {
		if h.cfg.Raccoon == nil {
			return nil, codeartsruntime.ErrUnavailable
		}
		a, err := h.cfg.Raccoon.Get(ctx, ref.AccountID)
		if err != nil {
			return nil, err
		}
		row := raccoonRow(a)
		row["bills"] = a.Bills
		row["groups"] = []string{}
		if h.cfg.Groups != nil {
			row["groups"] = append([]string{}, h.cfg.Groups.RegisteredGroups(provider.GroupKey(ref.Provider, ref.AccountID))...)
		}
		return row, nil
	}
	if ref.Provider == provider.WorkBuddy {
		if h.cfg.Pool == nil {
			return nil, codeartsruntime.ErrUnavailable
		}
		s, ok := h.cfg.Pool.Status(ref.AccountID)
		if h.cfg.Pool.SharedError() != nil {
			return nil, codeartsruntime.ErrAuthority
		}
		if !ok {
			return nil, codeartsruntime.ErrNotFound
		}
		snapshots := h.workBuddyModelSnapshots([]pool.Status{s}, nil, true)
		row := h.workBuddyRegistryRow(s, snapshots[s.UID])
		if err := h.registryRowGroups(ctx, ref, row); err != nil {
			return nil, err
		}
		return row, nil
	}
	if h.cfg.CodeArts == nil {
		return nil, codeartsruntime.ErrUnavailable
	}
	as, err := h.cfg.CodeArts.StateView(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range as {
		if a.ID == ref.AccountID {
			row := h.codeArtsRegistryRow(a)
			if err := h.registryRowGroups(ctx, ref, row); err != nil {
				return nil, err
			}
			return row, nil
		}
	}
	return nil, codeartsruntime.ErrNotFound
}

func (h *Handler) registryRowGroups(ctx context.Context, ref accountReference, row map[string]any) error {
	if err := h.ensureUnambiguousAccountID(ctx, ref.AccountID); err != nil {
		if errors.Is(err, errAmbiguousAccountID) {
			row["groups"] = nil
			row["groups_error"] = "ambiguous_account_id"
			return nil
		}
		return err
	}
	row["groups"] = h.managedAccountGroups(ref.AccountID, ref.Provider)
	return nil
}

func (h *Handler) accountRegistryDetail(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ref := accountReferenceFromRequest(r)
	row, err := h.registryAccount(r.Context(), ref)
	if err != nil {
		codeArtsAdminError(w, err)
		return
	}
	if h.cfg.Groups != nil && h.cfg.Groups.CheckShared() != nil {
		codeArtsAdminError(w, codeartsruntime.ErrAuthority)
		return
	}
	if ref.Provider == provider.WorkBuddy {
		details, err := h.workBuddyAccountDetails(r.Context(), ref.AccountID)
		if err != nil {
			e := registryError(err)
			writeJSON(w, e.status, map[string]string{"error": e.code})
			return
		}
		if row["groups_error"] == "ambiguous_account_id" {
			details["groups"] = nil
			details["groups_error"] = "ambiguous_account_id"
		}
		writeJSON(w, 200, map[string]any{"account": row, "details": details})
		return
	}
	if ref.Provider == provider.Raccoon {
		writeJSON(w, 200, map[string]any{"account": row, "details": row})
		return
	}
	a, err := h.cfg.CodeArts.Get(r.Context(), ref.AccountID)
	if err != nil {
		codeArtsAdminError(w, err)
		return
	}
	details := make(map[string]any, len(row)+1)
	for k, v := range row {
		details[k] = v
	}
	details["credential_ref"] = a.CredentialRef
	writeJSON(w, 200, map[string]any{"account": row, "details": details})
}

type registryPatch struct {
	Enabled        *bool     `json:"enabled"`
	PolicyRevision string    `json:"policy_revision,omitempty"`
	LabelRevision  string    `json:"label_revision,omitempty"`
	Label          *string   `json:"label"`
	Models         *[]string `json:"models"`
	Groups         *[]string `json:"groups"`
}

func decodeRegistryPatch(w http.ResponseWriter, r *http.Request) (registryPatch, bool) {
	var p registryPatch
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	d.DisallowUnknownFields()
	if d.Decode(&p) != nil || d.Decode(new(any)) != io.EOF {
		writeJSON(w, 400, map[string]string{"error": "invalid_account_patch"})
		return p, false
	}
	if p.Groups != nil && p.Enabled != nil && *p.Enabled {
		writeJSON(w, 400, map[string]string{"error": "enable_in_separate_request"})
		return p, false
	}
	return p, true
}

func (h *Handler) accountRegistryPatch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ref := accountReferenceFromRequest(r)
	if !validAccountReference(ref) {
		codeArtsAdminError(w, codeartsruntime.ErrNotFound)
		return
	}
	p, ok := decodeRegistryPatch(w, r)
	if !ok {
		return
	}
	completed := []string{}
	if ref.Provider != provider.WorkBuddy && p.PolicyRevision != "" {
		writeJSON(w, 400, map[string]string{"error": "invalid_account_patch"})
		return
	}
	if ref.Provider != provider.Raccoon && p.LabelRevision != "" {
		writeJSON(w, 400, map[string]string{"error": "invalid_account_patch"})
		return
	}
	if ref.Provider == provider.Raccoon {
		h.accountAdminMu.Lock()
		defer h.accountAdminMu.Unlock()
		var failed string
		var err error
		completed, failed, err = h.patchRaccoonAccountLocked(r.Context(), ref.AccountID, p)
		if err != nil {
			if failed == "" {
				raccoonError(w, err)
			} else {
				raccoonPatchError(w, err, completed, failed)
			}
			return
		}
	} else if ref.Provider == provider.CodeArts {
		if codeartsruntime.ValidatePatch(codeartsruntime.Patch{Enabled: p.Enabled, Label: p.Label, Models: p.Models}) != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_account_patch"})
			return
		}
		if !h.validAPIKey(r) && !h.playgroundSameOrigin(r) {
			writeJSON(w, 403, map[string]string{"error": "origin_rejected"})
			return
		}
		if _, err := h.updateCodeArtsAccount(r.Context(), ref.AccountID, p); err != nil {
			writeCodeArtsMutationError(w, err)
			return
		}
	} else {
		if p.Label != nil && len(*p.Label) <= 200 && p.PolicyRevision != "" && p.Models == nil && p.Groups == nil && p.Enabled == nil {
			label := strings.TrimSpace(*p.Label)
			h.saveWorkBuddyPolicy(w, ref.AccountID, p.PolicyRevision, nil, &label)
			return
		}
		if p.Label != nil || p.Models != nil || p.PolicyRevision != "" {
			writeJSON(w, 400, map[string]string{"error": "unsupported_account_patch", "detail": "请单独提交备注和当前版本，模型请在调度设置中修改"})
			return
		}
		if _, err := h.registryAccount(r.Context(), ref); err != nil {
			codeArtsAdminError(w, err)
			return
		}
		if p.Groups != nil {
			if err := h.validateRegistryGroupsContext(r.Context(), ref, *p.Groups); err != nil {
				writeJSON(w, 400, map[string]string{"error": "invalid_account_groups"})
				return
			}
		}
		if p.Enabled != nil && !*p.Enabled {
			if err := h.registryLocalAction(r, ref, "disable", nil, ""); err != nil {
				writeRegistryActionError(w, err)
				return
			}
		}
		if p.Groups != nil {
			if err := h.registrySetGroups(r, ref, *p.Groups); err != nil {
				writeJSON(w, 503, map[string]string{"error": "group_update_failed"})
				return
			}
		}
		if p.Enabled != nil && *p.Enabled {
			if err := h.registryLocalAction(r, ref, "enable", nil, ""); err != nil {
				writeRegistryActionError(w, err)
				return
			}
		}
	}
	row, err := h.registryAccount(r.Context(), ref)
	if err != nil {
		if ref.Provider == provider.Raccoon {
			raccoonPatchError(w, err, completed, "readback")
			return
		}
		codeArtsAdminError(w, err)
		return
	}
	response := map[string]any{"ok": true, "provider": ref.Provider, "account_id": ref.AccountID, "account": row}
	if ref.Provider == provider.Raccoon {
		response["completed_actions"] = completed
	}
	writeJSON(w, 200, response)
}

func (h *Handler) accountRegistryDelete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ref := accountReferenceFromRequest(r)
	if !validAccountReference(ref) {
		codeArtsAdminError(w, codeartsruntime.ErrNotFound)
		return
	}
	if err := h.registryLocalAction(r, ref, "delete", nil, ""); err != nil {
		writeRegistryActionError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "provider": ref.Provider, "account_id": ref.AccountID})
}

type registryActionError struct {
	status    int
	code      string
	retryable bool
}

func (e *registryActionError) Error() string { return e.code }
func registryError(err error) *registryActionError {
	var f *rc.Failure
	if errors.As(err, &f) {
		return &registryActionError{f.Status, f.Code, f.Status >= 500}
	}
	var action *registryActionError
	if errors.As(err, &action) {
		return action
	}
	switch {
	case errors.Is(err, codeartsruntime.ErrNotFound):
		return &registryActionError{404, "account_not_found", false}
	case errors.Is(err, codeartsruntime.ErrBusy):
		return &registryActionError{409, "account_busy", true}
	case errors.Is(err, codeartsruntime.ErrModels):
		return &registryActionError{400, "invalid_account_patch", false}
	case errors.Is(err, codeartsruntime.ErrCredential):
		return &registryActionError{409, "credential_unavailable", false}
	case errors.Is(err, codeartsruntime.ErrDuplicate):
		return &registryActionError{409, "metadata_source_conflict", false}
	case errors.Is(err, errAmbiguousAccountID):
		return &registryActionError{409, "ambiguous_account_id", false}
	default:
		return &registryActionError{503, "account_store_unavailable", true}
	}
}
func writeRegistryActionError(w http.ResponseWriter, err error) {
	if errors.Is(err, errAmbiguousAccountID) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "ambiguous_account_id", "retryable": false})
		return
	}
	e := registryError(err)
	writeJSON(w, e.status, map[string]any{"error": e.code, "retryable": e.retryable})
}

func (h *Handler) validateRegistryGroupsContext(ctx context.Context, ref accountReference, names []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := h.ensureUnambiguousAccountID(ctx, ref.AccountID); err != nil {
		return err
	}
	if h.cfg.Groups == nil || h.cfg.Groups.CheckShared() != nil {
		return codeartsruntime.ErrAuthority
	}
	if ref.Provider == provider.CodeArts {
		return h.validateCodeArtsGroups(names)
	}
	if h.cfg.Pool == nil {
		return codeartsruntime.ErrUnavailable
	}
	a := h.cfg.Pool.AuthByUID(ref.AccountID)
	if a == nil {
		return codeartsruntime.ErrNotFound
	}
	known := map[string]string{}
	for _, g := range h.cfg.Groups.ListDetailed() {
		known[g.Name] = g.Region
	}
	for _, name := range names {
		region, ok := known[name]
		if !ok || !groups.RegionCompatible(region, a.Region()) {
			return codeartsruntime.ErrModels
		}
	}
	return nil
}

func (h *Handler) registryLocalAction(r *http.Request, ref accountReference, action string, names []string, mode string) error {
	plan, err := planAccountAction(ref, action, names, mode)
	if err != nil {
		return err
	}
	return h.executeAccountActionWithAdmission(r.Context(), plan, h.registryRequestAdmission(r))
}

// Keep provider HTTP policy at the adapter boundary after removing recorder
// calls. Group and cooldown actions did not enter the legacy account handler.
func (h *Handler) registryRequestAdmission(r *http.Request) func(accountActionPlan) error {
	allowed := h.validAPIKey(r) || h.playgroundSameOrigin(r)
	return func(plan accountActionPlan) error {
		if plan.reference.Provider == provider.CodeArts && !allowed {
			return &registryActionError{403, "account_action_failed", false}
		}
		return nil
	}
}

func (h *Handler) workBuddyEnableIssue(id string) error {
	return h.workBuddyActionIssue(id, "enable")
}

func (h *Handler) registrySetGroups(r *http.Request, ref accountReference, targets []string) error {
	return h.registryChangeGroups(r, ref, targets, "replace")
}

func (h *Handler) registryChangeGroups(r *http.Request, ref accountReference, targets []string, mode string) error {
	return h.changeRegistryGroups(r.Context(), ref, targets, mode)
}

func (h *Handler) changeRegistryGroups(ctx context.Context, ref accountReference, targets []string, mode string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := h.ensureUnambiguousAccountID(ctx, ref.AccountID); err != nil {
		return err
	}
	// Validate new grants before the disable-first transition. Removal itself
	// grants nothing; the final merged memberships are checked by the store.
	validate := targets
	if mode == "remove" {
		validate = nil
	}
	if err := h.validateRegistryGroupsContext(ctx, ref, validate); err != nil {
		return err
	}
	region := groups.RegionCN
	if ref.Provider == provider.CodeArts {
		if h.cfg.CodeArts == nil || h.cfg.Groups == nil || h.cfg.Groups.CheckShared() != nil {
			return codeartsruntime.ErrAuthority
		}
		// This composite path must honor its explicit provider discriminator.
		// The legacy UID route remains unchanged for compatibility.
		h.accountAdminMu.Lock()
		defer h.accountAdminMu.Unlock()
		if err := h.cfg.CodeArts.SetEnabled(ctx, ref.AccountID, false); err != nil {
			return err
		}
	} else {
		account := h.cfg.Pool.AuthByUID(ref.AccountID)
		if account == nil {
			return codeartsruntime.ErrNotFound
		}
		region = account.Region()
	}
	if ref.Provider == provider.WorkBuddy {
		h.accountAdminMu.Lock()
		defer h.accountAdminMu.Unlock()
		if err := h.workBuddyActionIssue(ref.AccountID, "groups"); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := h.cfg.Groups.ChangeAccountGroups(ref.AccountID, ref.Provider, region, targets, mode); err != nil {
		if errors.Is(err, groups.ErrInvalidMembership) {
			return codeartsruntime.ErrModels
		}
		return codeartsruntime.ErrAuthority
	}
	if ref.Provider == provider.WorkBuddy {
		return h.finishManualGroups(ref.AccountID)
	}
	return nil
}

// All WorkBuddy group mutation paths hold accountAdminMu before calling this.
// A deliberate manual assignment may replace the original import targets.
func (h *Handler) finishManualGroups(uid string) error {
	st, ok := h.cfg.Pool.Status(uid)
	if !ok || h.cfg.Pool.SharedError() != nil {
		return codeartsruntime.ErrAuthority
	}
	if len(st.PendingGroups) == 0 {
		return nil
	}
	_, registered, err := h.cfg.Groups.RegisteredMembership(uid)
	if err != nil || !registered || !h.cfg.Pool.CompleteGroups(uid, st.PendingGroups) || h.cfg.Pool.SharedError() != nil || h.cfg.Pool.FlushWithError() != nil {
		return codeartsruntime.ErrAuthority
	}
	return nil
}

func normalizedRegistryRefs(refs []accountReference, limit int) ([]accountReference, error) {
	if len(refs) == 0 || len(refs) > limit {
		return nil, &registryActionError{400, "invalid_account_selection", false}
	}
	out := make([]accountReference, 0, len(refs))
	seen := map[accountReference]bool{}
	for _, ref := range refs {
		if !validAccountReference(ref) {
			return nil, &registryActionError{400, "invalid_account_reference", false}
		}
		if !seen[ref] {
			out = append(out, ref)
			seen[ref] = true
		}
	}
	return out, nil
}

func registryGroupMode(mode string) string {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		return "replace"
	}
	// The console and legacy UID batch API use append. Retain add as an
	// accepted alias for existing composite-reference clients.
	if mode == "append" {
		return "add"
	}
	return mode
}
