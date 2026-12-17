package server

import (
	"encoding/json"
	"io"
	"net/http"
	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/provider"
)

// This explicit action reads the vendor's model directories. Ordinary status
// and /v1/models requests only read the persisted catalog.
func (h *Handler) codeArtsRefreshModels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.validAPIKey(r) && !h.playgroundSameOrigin(r) {
		writeJSON(w, 403, map[string]string{"error": "origin_rejected"})
		return
	}
	if h.cfg.CodeArts == nil {
		codeArtsAdminError(w, codeartsruntime.ErrUnavailable)
		return
	}
	// Accept an empty body or an empty JSON object, without silently accepting
	// credentials, model overrides or a second JSON document.
	if r.Body != nil {
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		var body map[string]json.RawMessage
		if err := decoder.Decode(&body); err != io.EOF {
			if err != nil || body == nil || len(body) != 0 {
				writeJSON(w, 400, map[string]string{"error": "invalid_model_refresh_request"})
				return
			}
			var trailing any
			if decoder.Decode(&trailing) != io.EOF {
				writeJSON(w, 400, map[string]string{"error": "invalid_model_refresh_request"})
				return
			}
		}
	}
	id := r.PathValue("id")
	if _, err := h.cfg.CodeArts.Get(r.Context(), id); err != nil {
		codeArtsAdminError(w, err)
		return
	}
	account, err := h.cfg.CodeArts.RefreshModels(r.Context(), id)
	if err != nil {
		codeArtsAdminError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "provider": provider.CodeArts, "account_id": id, "account": account})
}
