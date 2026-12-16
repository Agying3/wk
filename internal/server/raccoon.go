package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"sort"
	"strings"
	"time"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

func (h *Handler) registerRaccoon() {
	for _, action := range []string{"export", "preview", "import"} {
		h.mux.HandleFunc("POST /admin/providers/raccoon/accounts/transfer/"+action, h.withFrontend(h.raccoonTransfer))
	}
	for _, path := range []string{"import/preview", "import", "{id}/reauthorize"} {
		h.mux.HandleFunc("POST /admin/providers/raccoon/accounts/"+path, h.withFrontend(h.raccoonImport))
	}
	h.mux.HandleFunc("PUT /admin/providers/raccoon/accounts/{id}/scheduling", h.withFrontend(h.raccoonScheduling))
	h.mux.HandleFunc("POST /admin/providers/raccoon/accounts/{id}/refresh", h.withFrontend(h.raccoonRefresh))
}
func (h *Handler) raccoonAvailability(ctx context.Context) map[string]any {
	out := map[string]any{"enabled": h.cfg.RaccoonEnabled, "available": false, "servable": false}
	if h.cfg.Raccoon != nil {
		if all, err := h.cfg.Raccoon.List(ctx); err == nil {
			out["available"] = true
			counts := map[string]int{"total": len(all), "ready": 0, "busy": 0, "exhausted": 0, "expired": 0, "cooldown": 0, "disabled": 0, "in_flight": 0}
			for _, a := range all {
				counts["in_flight"] += a.InFlight()

				if a.Exhausted || a.Balance != nil && a.Spent >= *a.Balance {
					counts["exhausted"]++
				}
				if a.Version != 0 && a.Expires <= time.Now().Unix() {
					counts["expired"]++
				}
				switch reason := a.Reason(""); reason {
				case "":
					if max := h.cfg.Raccoon.MaxInFlight; max > 0 && a.InFlight() >= max {
						counts["busy"]++
					} else {
						counts["ready"]++
					}
				case "disabled":
					counts["disabled"]++
				case "account_restricted", "cooldown", "model_rate_limited":
					counts["cooldown"]++
				default:
					counts[reason+"_count"]++
				}
			}
			out["accounts"] = counts
			out["servable"] = counts["ready"] > 0
		}
	}
	return out
}
func raccoonRow(a *rr.Account) map[string]any {
	renewBefore := a.RenewalWindow()
	reason := a.Reason("")
	state := "available"
	if reason != "" {
		state = "unavailable"
	}
	if !a.Enabled {
		state = "disabled"
	} else if reason == "cooldown" || reason == "account_restricted" {
		state = "cooldown"
	}
	models := []string{}
	for _, m := range a.Models {
		models = append(models, "raccoon/"+m.Name)
	}
	status := "unverified"
	if a.AuthFailed || a.Expires <= time.Now().Unix() {
		status = "reauthorize_required"
	} else if a.ModelsAt > 0 {
		status = "ready"
	}
	actions := []string{"disable", "groups", "clear-cooldown", "clear-local", "delete", "label"}
	if a.Version > 0 && len(a.PendingGroups) == 0 {
		actions = append(actions, "enable")
	}
	if now := time.Now().Unix(); a.CanRenew() && a.RenewNotBefore(true) <= now && a.LimitUntil <= now && len(a.Leases) == 0 {
		actions = append(actions, "keepalive")
	}
	if a.Deleted {
		actions = []string{"delete"}
	}
	return map[string]any{
		"provider":             "raccoon",
		"account_id":           a.ID,
		"region":               "cn",
		"name":                 a.Label,
		"label":                a.Label,
		"label_revision":       a.LabelRevision(),
		"enabled":              a.Enabled,
		"disabled":             !a.Enabled,
		"disabled_reason":      a.DisabledReason,
		"disabled_at":          a.DisabledAt,
		"restriction_code":     a.RestrictionCode,
		"recovery_checked_at":  a.RecoveryCheckedAt,
		"recovery_error":       a.RecoveryError,
		"recovery_model":       a.RecoveryModel,
		"recovery_status":      a.RecoveryStatus,
		"next_recovery_at":     a.NextRecoveryAt,
		"availability":         state,
		"availability_reason":  reason,
		"available":            reason == "",
		"credential_status":    status,
		"renewable":            a.Renewable,
		"auto_renew_enabled":   renewBefore > 0,
		"renew_before_seconds": max(0, int64(renewBefore/time.Second)),
		"exhausted":            a.Exhausted,
		"renew_blocked":        a.AuthFailed && !a.RenewRequested,
		"renew_after":          a.RenewNotBefore(false),
		"balance_unconfirmed":  a.BalanceUnconfirmed(),
		"renewing":             a.RenewAttempt != "",
		"renew_error":          a.RenewError,
		"last_renew_at":        a.LastRenewAt,
		"renew_pending":        a.RenewRequested,
		"expires_at":           a.Expires,
		"models":               models,
		"catalog":              a.Models,
		"models_at":            a.ModelsAt,
		"balance":              a.Balance,
		"daily_claim":          a.Claim, "claim_at": a.ClaimAt, "bills_at": a.BillsAt, "bill_count": len(a.Bills),
		"trusted_device": a.Trusted, "session_at": a.SessionAt,
		"reauthorize_soon":           a.Version > 0 && a.Expires > time.Now().Unix() && a.Expires <= time.Now().Add(24*time.Hour).Unix(),
		"export_uid":                 a.ExportUID,
		"effective_credits":          a.EffectiveBalance(),
		"estimated_spent":            a.Spent,
		"unknown_charges":            a.UnknownCharges,
		"last_success_at":            a.LastSuccess,
		"last_failure_at":            a.LastFailure,
		"consecutive_failures":       a.Consecutive,
		"backoff_count":              a.Backoff,
		"err_total":                  a.Failures,
		"pending_groups":             a.PendingGroups,
		"balance_at":                 a.BalanceAt,
		"in_flight":                  a.InFlight(),
		"blocked_models":             a.Blocked,
		"disabled_models":            a.Scheduling.DisabledModels,
		"weight":                     a.Scheduling.WeightFactor(),
		"policy_revision":            a.PolicyRevision(),
		"reserve_credits":            a.Scheduling.ReserveCredits,
		"cooldown_until":             max(a.Cooling, a.LimitUntil),
		"last_error":                 a.LastError,
		"credential_cleanup_pending": len(a.PendingCleanup) > 0,
		"refresh_error":              a.RefreshError,
		"refresh_errors":             a.RefreshErrors,
		"success_count":              a.Success,
		"failure_count":              a.Failures,
		"capabilities": map[string]any{
			"actions": actions,
			"balance": true,
			"chat":    true,
			"label":   !a.Deleted, "scheduling": !a.Deleted, "online_actions": true,
		},
	}
}
func raccoonError(w http.ResponseWriter, err error) {
	f := rr.Failure(err)
	writeJSON(w, f.Status, map[string]any{"error": f.Code, "retryable": f.Status >= 500})
}

func raccoonPatchError(w http.ResponseWriter, err error, completed []string, failed string) {
	f := rr.Failure(err)
	writeJSON(w, f.Status, map[string]any{"error": f.Code, "retryable": f.Status >= 500, "completed_actions": completed, "failed_action": failed, "partial": len(completed) > 0})
}

type raccoonGroupSet map[string]bool

func (h *Handler) compatibleRaccoonGroups() (raccoonGroupSet, error) {
	if h.cfg.Groups == nil || h.cfg.Groups.CheckShared() != nil {
		return nil, rc.Fail(503, "group_store_unavailable")
	}
	known := raccoonGroupSet{}
	for _, g := range h.cfg.Groups.ListDetailed() {
		known[g.Name] = groups.RegionCompatible(g.Region, groups.RegionCN)
	}
	if len(known) == 0 {
		return nil, rc.Fail(503, "group_store_unavailable")
	}
	return known, nil
}
func (h *Handler) raccoonGroups(names []string) error {
	known, err := h.compatibleRaccoonGroups()
	if err != nil {
		return err
	}
	return known.validate(names)
}
func (known raccoonGroupSet) validate(names []string) error {
	for _, g := range names {
		if !known[g] {
			return rc.Fail(400, "invalid_account_groups")
		}
	}
	return nil
}
func (h *Handler) raccoonAction(r *http.Request, id, action string, names []string, mode string) error {
	rt := h.cfg.Raccoon
	if rt == nil {
		return rc.Fail(503, "raccoon_unavailable")
	}
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	return h.raccoonActionLocked(r, id, action, names, mode)
}

// Caller holds accountAdminMu across compound management updates.
func (h *Handler) raccoonActionLocked(r *http.Request, id, action string, names []string, mode string) error {
	rt := h.cfg.Raccoon
	if rt == nil {
		return rc.Fail(503, "raccoon_unavailable")
	}
	if action != "delete" {
		a, err := rt.Get(r.Context(), id)
		if err != nil {
			return err
		}
		if a.Deleted {
			return rc.Fail(409, "deletion_pending")
		}
	}
	key := provider.GroupKey(provider.Raccoon, id)
	switch action {
	case "delete":
		return rt.Delete(r.Context(), id, func() error { return h.cleanupMembership(key) })
	case "groups":
		a, err := rt.Get(r.Context(), id)
		if err != nil {
			return err
		}
		if a.Deleted {
			return rc.Fail(409, "deletion_pending")
		}
		if mode != "remove" {
			if err = h.raccoonGroups(names); err != nil {
				return err
			}
		}
		if h.cfg.Groups == nil {
			return rc.Fail(503, "group_store_unavailable")
		}
		err = h.cfg.Groups.ChangeAccountGroups(key, provider.Raccoon, groups.RegionCN, names, mode)
		if errors.Is(err, groups.ErrInvalidMembership) {
			return rc.Fail(400, "invalid_account_groups")
		}
		if err == nil && len(a.PendingGroups) > 0 {
			return rt.Control(r.Context(), id, "groups-assigned", "")
		}
		return err
	case "enable":
		if h.cfg.Groups == nil || h.cfg.Groups.CheckShared() != nil {
			return rc.Fail(503, "group_store_unavailable")
		}
		registered := h.cfg.Groups.RegisteredGroups(key)
		if len(registered) == 0 {
			return rc.Fail(409, "group_required")
		}
		if err := h.raccoonGroups(registered); err != nil {
			return err
		}
	}
	return rt.Control(r.Context(), id, action, mode)
}
func (h *Handler) raccoonImport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.validAPIKey(r) && !h.playgroundSameOrigin(r) {
		raccoonError(w, rc.Fail(403, "origin_rejected"))
		return
	}
	rt := h.cfg.Raccoon
	if rt == nil {
		raccoonError(w, rc.Fail(503, "raccoon_unavailable"))
		return
	}
	raw, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<20))
	body, valid := parseRaccoonImport(raw)
	replace := r.PathValue("id")
	preview := strings.HasSuffix(r.URL.Path, "/preview")
	if readErr != nil || !valid || replace != "" && (len(body.Accounts) != 1 || body.UpdateExisting || body.AppendGroups || body.Label != "") {
		raccoonError(w, rc.Fail(400, "invalid_raccoon_import"))
		return
	}
	var known raccoonGroupSet
	if replace == "" && !body.UpdateExisting {
		var err error
		known, err = h.compatibleRaccoonGroups()
		if err == nil {
			err = known.validate(body.Groups)
		}
		if err != nil {
			raccoonError(w, err)
			return
		}
	}
	accounts, err := rt.List(r.Context())
	if err != nil {
		raccoonError(w, err)
		return
	}
	rows, ok, needsConfirmation := h.planRaccoonImport(body, known, accounts, replace != "")
	if preview {
		writeJSON(w, 200, map[string]any{"preview": true, "preview_id": raccoonPreviewID(raw, rows), "success": ok, "results": rows})
		return
	}
	if replace == "" {
		confirmation := r.Header.Get("X-Raccoon-Preview")
		if r.Header.Get("X-Raccoon-Selection") != "" {
			if !strings.HasPrefix(confirmation, "selected.") {
				raccoonError(w, rc.Fail(409, "raccoon_preview_changed"))
				return
			}
			confirmation = strings.TrimPrefix(confirmation, "selected.")
			needsConfirmation = true
		}
		if (confirmation != "" || needsConfirmation) && confirmation != raccoonPreviewID(raw, rows) {
			raccoonError(w, rc.Fail(409, "raccoon_preview_changed"))
			return
		}
	}
	if sel := r.Header.Get("X-Raccoon-Selection"); sel != "" {
		var indices []*int
		if replace != "" || json.Unmarshal([]byte(sel), &indices) != nil || len(indices) == 0 || len(indices) > ok {
			raccoonError(w, rc.Fail(400, "invalid_selection"))
			return
		}
		selected := map[int]bool{}
		for _, index := range indices {
			if index == nil {
				raccoonError(w, rc.Fail(400, "invalid_selection"))
				return
			}
			i := *index
			if i < 0 || i >= len(rows) || rows[i].Status != "new" || selected[i] {
				raccoonError(w, rc.Fail(400, "invalid_selection"))
				return
			}
			selected[i] = true
		}
		for i := range rows {
			if rows[i].Status == "new" && !selected[i] {
				rows[i].Status = "skipped"
				rows[i].Code = "not_selected"
			}
		}
		ok = len(indices)
	}
	h.applyRaccoonRows(w, r, rows, ok, replace, known)
}
func (h *Handler) applyRaccoonRows(w http.ResponseWriter, r *http.Request, rows []raccoonImportRow, ok int, replace string, known raccoonGroupSet) {
	stream := r.Header.Get("Accept") == "application/x-ndjson"
	if stream {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("X-Accel-Buffering", "no")
	}
	encoder := json.NewEncoder(w)
	total, completed, success := ok, 0, 0
	stopped := false
	for i := range rows {
		row := &rows[i]
		if row.Status != "new" {
			continue
		}
		if r.Context().Err() != nil {
			return
		}
		if stopped {
			row.Status, row.Code = "skipped", "stopped_after_failure"
			ok--
			continue
		}
		target := replace
		if row.expected != "" {
			target = row.ID
		}
		if err := h.commitSelectedRaccoonRow(r, row, target, known); err != nil {
			row.Code = rr.Failure(err).Code
			row.Status = "failed"
			stopped = r.Header.Get("X-Raccoon-Stop-On-Error") == "1"
			ok--
		} else {
			row.Status = "success"
			success++
		}
		completed++
		if stream {
			if encoder.Encode(map[string]int{"completed": completed, "total": total, "success": success}) != nil {
				return
			}
			if err := http.NewResponseController(w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
				return
			}
		}
	}
	receipt := map[string]any{"preview": false, "success": ok, "results": rows}
	if stream {
		_ = encoder.Encode(receipt)
		return
	}
	writeJSON(w, 200, receipt)
}

// Serialize one account and its memberships, never an entire file or the
// response stream. Recheck the group set used for fallback during preview.
func (h *Handler) commitSelectedRaccoonRow(r *http.Request, row *raccoonImportRow, target string, known raccoonGroupSet) error {
	if target == "" {
		h.accountAdminMu.Lock()
		defer h.accountAdminMu.Unlock()
		if r.Context().Err() != nil {
			return r.Context().Err()
		}
		current, err := h.compatibleRaccoonGroups()
		if err != nil {
			return err
		}
		if !maps.Equal(known, current) {
			return rc.Fail(409, "raccoon_preview_changed")
		}
		if err = current.validate(row.Groups); err != nil {
			return err
		}
	}
	return h.commitRaccoonRow(r, row, target)
}
func (h *Handler) raccoonRefresh(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.validAPIKey(r) && !h.playgroundSameOrigin(r) {
		raccoonError(w, rc.Fail(403, "origin_rejected"))
		return
	}
	var req struct {
		Resource        string
		IncludeDisabled bool `json:"include_disabled"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF {
		raccoonError(w, rc.Fail(400, "invalid_refresh"))
		return
	}
	if h.cfg.Raccoon == nil {
		raccoonError(w, rc.Fail(503, "raccoon_unavailable"))
		return
	}
	var e error
	if req.Resource == "keepalive" {
		e = h.cfg.Raccoon.Renew(r.Context(), r.PathValue("id"), true)
	} else {
		e = h.cfg.Raccoon.Refresh(r.Context(), r.PathValue("id"), req.Resource, req.IncludeDisabled)
	}
	if e != nil {
		raccoonError(w, e)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}
func (h *Handler) raccoonAllow(s requestScope) map[string]bool {
	if !providerAllowed(s, provider.Raccoon) {
		return map[string]bool{}
	}
	if s.kind == "admin" && s.keyID != "" && !s.adminKey {
		return map[string]bool{}
	}
	if s.kind != "group" && s.kind != "playground" {
		return nil
	}
	out := map[string]bool{}
	if s.group != "" {
		if h.cfg.Groups == nil || h.cfg.Groups.CheckShared() != nil || !groups.RegionCompatible(h.cfg.Groups.RegionOf(s.group), groups.RegionCN) {
			return out
		}
		for key := range h.cfg.Groups.AccountsInGroup(s.group) {
			if id, ok := strings.CutPrefix(key, "raccoon/"); ok && (s.kind != "playground" || s.selection[id]) {
				out[id] = true
			}
		}
	} else if s.kind == "playground" {
		for id, yes := range s.selection {
			if yes {
				out[id] = true
			}
		}
	}
	return out
}
func (h *Handler) raccoonModels(r *http.Request) []map[string]any {
	all, err := h.cfg.Raccoon.List(r.Context())
	if err != nil {
		return nil
	}
	allowed := h.raccoonAllow(scopeFromRequest(r))
	seen := map[string]bool{}
	var out []map[string]any
	for id, a := range all {
		if allowed != nil && !allowed[id] {
			continue
		}
		for _, m := range a.Models {
			if !seen[m.Name] && a.Reason(m.Name) == "" {
				seen[m.Name] = true
				out = append(out, map[string]any{"id": "raccoon/" + m.Name, "object": "model", "provider": "raccoon", "owned_by": "raccoon", "native_model": m.Name})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["id"].(string) < out[j]["id"].(string) })
	return out
}
