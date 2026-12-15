package server

import (
	"encoding/json"
	"io"
	"net/http"
	"time"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/providers/codearts"
)

// This is a separate credential-bearing protocol. Metadata v2 deliberately
// remains secret-free, and the legacy WorkBuddy import routes stay unchanged.
func decodeCodeArtsAccountImport(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	w.Header().Set("Cache-Control", "no-store")
	var request struct {
		CredentialJSON string `json:"credential_json"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2*1024*1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF || len(request.CredentialJSON) > 1024*1024 {
		writeOpenAIError(w, 400, "codearts_import_invalid", "Invalid CodeArts account file")
		return nil, false
	}
	return []byte(request.CredentialJSON), true
}

func (h *Handler) codeArtsAccountImport(w http.ResponseWriter, r *http.Request, apply bool) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.validAPIKey(r) && !h.playgroundSameOrigin(r) {
		writeJSON(w, 403, map[string]string{"error": "origin_rejected"})
		return
	}
	raw, ok := decodeCodeArtsAccountImport(w, r)
	if !ok {
		return
	}
	input, err := codearts.ParseAccountImport(raw, time.Now())
	if err != nil {
		writeOpenAIError(w, 400, "codearts_import_invalid", "Invalid, expired or incomplete CodeArts account file")
		return
	}
	if h.cfg.CodeArts == nil {
		codeArtsAdminError(w, codeartsruntime.ErrUnavailable)
		return
	}
	if !apply {
		// No provider call, credential write, identity claim or model authority.
		writeJSON(w, 200, map[string]any{"provider": "codearts", "format": "agent2api-account", "mode": "credentials", "label": input.Label,
			"expires_at": input.Credential.ExpiresAt, "enabled": false, "requires_verification": true})
		return
	}
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	if h.cfg.Groups == nil || h.cfg.Groups.CheckShared() != nil || h.cfg.Pool != nil && h.cfg.Pool.SharedError() != nil {
		codeArtsAdminError(w, codeartsruntime.ErrAuthority)
		return
	}
	account, err := h.cfg.CodeArts.ImportAccount(r.Context(), raw)
	if err != nil {
		if account.ID != "" {
			writeJSON(w, 503, map[string]any{"error": map[string]string{"code": "codearts_import_pending", "message": "Import persistence requires verification; inspect the account list before retrying"}, "account_id": account.ID})
			return
		}
		codeArtsAdminError(w, err)
		return
	}
	if err := h.ensureUnambiguousAccountID(r.Context(), account.ID); err != nil {
		writeRegistryActionError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"provider": "codearts", "mode": "credentials", "status": "success", "account_id": account.ID,
		"enabled": false, "requires_authorization": false, "model_refresh_pending": account.ModelDiscovery.LastSuccess.IsZero()})
}
