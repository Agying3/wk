package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/groups"
)

func (h *Handler) codeArtsAccount(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.validAPIKey(r) && !h.playgroundSameOrigin(r) {
		writeJSON(w, 403, map[string]string{"error": "origin_rejected"})
		return
	}
	if h.cfg.CodeArts == nil {
		codeArtsAdminError(w, codeartsruntime.ErrUnavailable)
		return
	}
	id := r.PathValue("id")
	if r.Method == http.MethodDelete {
		if err := h.deleteCodeArtsAccount(r.Context(), id); err != nil {
			writeCodeArtsMutationError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "account_id": id})
		return
	}
	// Preserve the old endpoint's not-found precedence over malformed bodies.
	if _, err := h.cfg.CodeArts.Get(r.Context(), id); err != nil {
		codeArtsAdminError(w, err)
		return
	}
	// Keep the legacy patch schema distinct from registry revision fields.
	var req struct {
		Enabled *bool     `json:"enabled"`
		Label   *string   `json:"label"`
		Models  *[]string `json:"models"`
		Groups  *[]string `json:"groups"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF {
		writeJSON(w, 400, map[string]string{"error": "invalid_account_patch"})
		return
	}
	account, err := h.updateCodeArtsAccount(r.Context(), id, registryPatch{Enabled: req.Enabled, Label: req.Label, Models: req.Models, Groups: req.Groups})
	if err != nil {
		writeCodeArtsMutationError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "account_id": id, "account": account})
}

func writeCodeArtsMutationError(w http.ResponseWriter, err error) {
	if errors.Is(err, errAmbiguousAccountID) {
		writeRegistryActionError(w, err)
		return
	}
	var action *registryActionError
	if errors.As(err, &action) {
		writeJSON(w, action.status, map[string]string{"error": action.code})
		return
	}
	codeArtsAdminError(w, err)
}

func (h *Handler) validateCodeArtsGroups(names []string) error {
	if h.cfg.Groups == nil || h.cfg.Groups.CheckShared() != nil {
		return codeartsruntime.ErrAuthority
	}
	existing := map[string]string{}
	for _, g := range h.cfg.Groups.ListDetailed() {
		existing[g.Name] = g.Region
	}
	for _, name := range names {
		region, ok := existing[name]
		if !ok || name == groups.DefaultGroup || !groups.RegionCompatible(region, groups.RegionCN) {
			return codeartsruntime.ErrModels
		}
	}
	return nil
}
