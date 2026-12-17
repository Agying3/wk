package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"strings"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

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
	return h.raccoonActionContext(r.Context(), id, action, names, mode)
}

func (h *Handler) raccoonActionContext(ctx context.Context, id, action string, names []string, mode string) error {
	rt := h.cfg.Raccoon
	if rt == nil {
		return rc.Fail(503, "raccoon_unavailable")
	}
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	return h.raccoonActionContextLocked(ctx, id, action, names, mode)
}

// Caller holds accountAdminMu across compound management updates.
func (h *Handler) raccoonActionLocked(r *http.Request, id, action string, names []string, mode string) error {
	return h.raccoonActionContextLocked(r.Context(), id, action, names, mode)
}

func (h *Handler) raccoonActionContextLocked(ctx context.Context, id, action string, names []string, mode string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rt := h.cfg.Raccoon
	if rt == nil {
		return rc.Fail(503, "raccoon_unavailable")
	}
	if action != "delete" {
		a, err := rt.Get(ctx, id)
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
		return rt.Delete(ctx, id, func() error { return h.cleanupMembership(key) })
	case "groups":
		a, err := rt.Get(ctx, id)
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
			return rt.Control(ctx, id, "groups-assigned", "")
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
	return rt.Control(ctx, id, action, mode)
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
