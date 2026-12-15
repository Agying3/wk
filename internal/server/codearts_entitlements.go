package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/provider"
)

func (h *Handler) registerCodeArtsEntitlements() {
	base := "/admin/providers/codearts/accounts/{id}"
	h.mux.HandleFunc("GET "+base+"/entitlements", h.withFrontend(h.codeArtsEntitlements))
	h.mux.HandleFunc("POST "+base+"/entitlements/refresh", h.withFrontend(h.codeArtsEntitlements))
	h.mux.HandleFunc("PUT "+base+"/entitlements/settings", h.withFrontend(h.codeArtsEntitlements))
	h.mux.HandleFunc("POST "+base+"/activities/{campaign}/claim", h.withFrontend(h.codeArtsReward))
	h.mux.HandleFunc("POST "+base+"/activities/{campaign}/confirm", h.withFrontend(h.codeArtsReward))
	h.mux.HandleFunc("POST "+base+"/benefit/claim", h.withFrontend(h.codeArtsReward))
}
func codeArtsAdminBody(w http.ResponseWriter, r *http.Request, target any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(target) != nil || decoder.Decode(new(any)) != io.EOF {
		writeJSON(w, 400, map[string]string{"error": "invalid_codearts_operation"})
		return false
	}
	return true
}
func (h *Handler) codeArtsOperationAllowed(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if h.cfg.CodeArts == nil {
		codeArtsAdminError(w, codeartsruntime.ErrUnavailable)
		return false
	}
	if r.Method != "GET" && !h.validAPIKey(r) && !h.playgroundSameOrigin(r) {
		writeJSON(w, 403, map[string]string{"error": "origin_rejected"})
		return false
	}
	return true
}
func (h *Handler) codeArtsEntitlements(w http.ResponseWriter, r *http.Request) {
	if !h.codeArtsOperationAllowed(w, r) {
		return
	}
	id := r.PathValue("id")
	if r.Method == "PUT" {
		var settings codeartsruntime.EntitlementSettings
		if !codeArtsAdminBody(w, r, &settings) {
			return
		}
		if err := h.cfg.CodeArts.ConfigureEntitlements(r.Context(), id, settings); err != nil {
			codeArtsAdminError(w, err)
			return
		}
	}
	var state codeartsruntime.EntitlementState
	var err error
	if r.Method == "POST" {
		var empty struct{}
		if !codeArtsAdminBody(w, r, &empty) {
			return
		}
		state, err = h.cfg.CodeArts.RefreshEntitlements(r.Context(), id)
	} else {
		state, err = h.cfg.CodeArts.Entitlements(r.Context(), id)
	}
	if err != nil && state.Status == "" {
		codeArtsAdminError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": err == nil, "provider": provider.CodeArts, "account_id": id, "entitlements": state})
}
func (h *Handler) codeArtsReward(w http.ResponseWriter, r *http.Request) {
	if !h.codeArtsOperationAllowed(w, r) {
		return
	}
	var empty struct{}
	if !codeArtsAdminBody(w, r, &empty) {
		return
	}
	kind := "benefit"
	campaign := int64(0)
	if raw := r.PathValue("campaign"); raw != "" {
		var err error
		campaign, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || campaign <= 0 {
			writeJSON(w, 400, map[string]string{"error": "invalid_campaign"})
			return
		}
		kind = "claim"
		if len(r.URL.Path) >= 7 && r.URL.Path[len(r.URL.Path)-7:] == "confirm" {
			kind = "confirm"
		}
	}
	task, err := h.cfg.CodeArts.RunReward(r.Context(), r.PathValue("id"), kind, campaign)
	if err != nil && task.AttemptID == "" {
		codeArtsAdminError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": err == nil, "provider": provider.CodeArts, "account_id": r.PathValue("id"), "task": task})
}
