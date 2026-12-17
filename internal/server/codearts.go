package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"
	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/provider"
	"workbuddy2api/internal/providers/codearts"
)

// Check CodeArts content before the legacy Responses converter can omit a
// malformed or unsupported part. WorkBuddy retains its existing conversion.
// Tool arguments and textual tool outputs are never interpreted as media.
func validateCodeArtsResponseInput(input any) error {
	invalid := func() error {
		return &codearts.Error{Kind: codearts.KindInvalidRequest, Code: "codearts_unsupported_content", Scope: codearts.ScopeRequest, Action: codearts.ActionFixRequest}
	}
	content := func(value any) error {
		if parts, ok := value.([]any); ok {
			copied := make([]any, len(parts))
			for i, raw := range parts {
				part, ok := raw.(map[string]any)
				if ok && part["type"] == "output_text" {
					clone := make(map[string]any, len(part))
					for key, value := range part {
						clone[key] = value
					}
					clone["type"] = "text"
					raw = clone
				}
				copied[i] = raw
			}
			value = copied
		}
		raw, err := json.Marshal([]any{map[string]any{"role": "user", "content": value}})
		if err != nil {
			return invalid()
		}
		_, err = codearts.NormalizeMessages(raw)
		return err
	}
	switch value := input.(type) {
	case nil, string:
		return nil
	case map[string]any:
		return validateCodeArtsResponseInput([]any{value})
	case []any:
		for _, raw := range value {
			if _, ok := raw.(string); ok {
				continue
			}
			item, ok := raw.(map[string]any)
			if !ok {
				return invalid()
			}
			switch item["type"] {
			case "reasoning", "function_call":
				continue
			case "function_call_output":
				if output, ok := item["output"].([]any); ok {
					if err := content(output); err != nil {
						return err
					}
				}
			case nil, "", "message":
				if value, exists := item["content"]; exists {
					if err := content(value); err != nil {
						return err
					}
				}
			default:
				return invalid()
			}
		}
		return nil
	default:
		return invalid()
	}
}

// currentProviderScope refreshes a key's grant and group without changing the
// request's authenticated identity or widening a playground selection snapshot.
func (h *Handler) currentProviderScope(r *http.Request) (requestScope, error) {
	initial := scopeFromRequest(r)
	if h.cfg.Groups != nil && h.cfg.Groups.CheckShared() != nil {
		return requestScope{}, codeartsruntime.ErrAuthority
	}
	if initial.kind == "playground" {
		if initial.adminKey && h.validAPIKey(r) || !initial.adminKey && h.frontendSession(r) {
			return initial, nil
		}
	} else if initial.adminKey {
		if h.validAPIKey(r) {
			return initial, nil
		}
	} else if initial.keyID != "" {
		if current, ok := h.resolveScope(r); ok && current.keyID == initial.keyID {
			return current, nil
		}
	} else if initial.kind == "admin" && h.frontendSession(r) {
		return initial, nil
	}
	return requestScope{}, codeartsruntime.ErrUnavailable
}

func (h *Handler) codeArtsCurrentAllow(r *http.Request) (map[string]bool, error) {
	allow, err := h.providerCurrentAllow(r, provider.CodeArts)
	if err != nil && err != codeartsruntime.ErrAuthority {
		return nil, codeartsruntime.ErrUnavailable
	}
	return allow, err
}

func (h *Handler) registerCodeArts() {
	h.mux.HandleFunc("GET /admin/providers/codearts", h.withFrontend(h.codeArtsStatus))
	h.mux.HandleFunc("POST /admin/providers/codearts/accounts/import/preview", h.withFrontend(func(w http.ResponseWriter, r *http.Request) { h.codeArtsAccountImport(w, r, false) }))
	h.mux.HandleFunc("POST /admin/providers/codearts/accounts/import", h.withFrontend(func(w http.ResponseWriter, r *http.Request) { h.codeArtsAccountImport(w, r, true) }))
	h.mux.HandleFunc("PUT /admin/providers/codearts/accounts/{id}", h.withFrontend(h.codeArtsAccount))
	h.mux.HandleFunc("DELETE /admin/providers/codearts/accounts/{id}", h.withFrontend(h.codeArtsAccount))
	h.mux.HandleFunc("POST /admin/providers/codearts/accounts/{id}/models/refresh", h.withFrontend(h.codeArtsRefreshModels))
}

// Availability is metadata-only. It never loads secrets, refreshes tokens or
// probes either upstream; WorkBuddy health keeps its existing admission rule.
func (h *Handler) codeArtsAvailability(ctx context.Context) map[string]any {
	out := map[string]any{"enabled": h.cfg.CodeArtsEnabled, "runtime_available": h.cfg.CodeArts != nil, "registry_available": false, "optional_tasks_enabled": false}
	if h.cfg.CodeArts == nil {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	accounts, err := h.cfg.CodeArts.List(ctx)
	if err != nil {
		return out
	}
	active := 0
	for _, a := range accounts {
		if a.Enabled {
			active++
		}
	}
	out["registry_available"], out["accounts"], out["enabled_accounts"] = true, len(accounts), active
	return out
}

func (h *Handler) codeArtsStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	out := map[string]any{"provider": provider.CodeArts, "enabled": h.cfg.CodeArtsEnabled, "available": h.cfg.CodeArts != nil, "accounts": []any{}, "optional_tasks_enabled": false}
	out["parameter_compatibility"] = codearts.ChatParameterCompatibility()
	out["scheduling"] = map[string]any{"bounded_queue": true, "affinity": true, "soft_reservation": true, "cache_hit_evidence": "unknown", "temporary_borrowing": "unavailable", "borrowing_reason": "upstream_private_context_not_verified"}
	if h.cfg.CodeArts != nil {
		accounts, err := h.cfg.CodeArts.List(r.Context())
		if err != nil {
			codeArtsAdminError(w, err)
			return
		}
		items := []map[string]any{}
		memberships := map[string][]string{}
		if h.cfg.Groups != nil {
			memberships = h.cfg.Groups.SnapshotAccountGroups()
		}
		for _, account := range accounts {
			raw, _ := json.Marshal(account)
			item := map[string]any{}
			_ = json.Unmarshal(raw, &item)
			item["in_flight"] = account.InFlight
			item["availability"] = account.Availability
			item["availability_reason"] = account.AvailabilityReason
			item["groups"] = []string{}
			if h.cfg.Groups != nil {
				// Snapshot distinguishes an explicit/absent CodeArts membership
				// from WorkBuddy's historical default-group compatibility rule.
				if names := memberships[account.ID]; names != nil {
					item["groups"] = names
				}
			}
			items = append(items, item)
		}
		if h.cfg.Groups != nil && h.cfg.Groups.CheckShared() != nil {
			codeArtsAdminError(w, codeartsruntime.ErrAuthority)
			return
		}
		out["accounts"] = items
	}
	writeJSON(w, http.StatusOK, out)
}

// Existing WorkBuddy login requests have historically carried an empty body.
// Restore it unchanged after checking the new explicit provider discriminator.
func (h *Handler) dispatchCodeArtsLogin(w http.ResponseWriter, r *http.Request, complete bool) bool {
	w.Header().Set("Cache-Control", "no-store")
	var body []byte
	var err error
	if r.Body != nil {
		body, err = io.ReadAll(io.LimitReader(r.Body, (32<<10)+1))
		_ = r.Body.Close()
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil || len(body) > 32<<10 {
		writeJSON(w, 400, map[string]string{"error": "invalid_login_request"})
		return true
	}
	var req struct {
		Provider    string   `json:"provider"`
		RedirectURI string   `json:"redirect_uri"`
		SessionID   string   `json:"session_id"`
		CallbackURL string   `json:"callback_url"`
		Label       string   `json:"label"`
		Models      []string `json:"models"`
		MetadataID  string   `json:"metadata_id"`
	}
	if len(bytes.TrimSpace(body)) > 0 && json.Unmarshal(body, &req) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid_login_request"})
		return true
	}
	if req.Provider == "" {
		req.Provider = r.URL.Query().Get("provider")
	}
	if req.Provider == "" || req.Provider == provider.WorkBuddy {
		return false
	}
	if req.Provider != provider.CodeArts {
		writeJSON(w, 400, map[string]string{"error": "unknown_provider"})
		return true
	}
	if !h.validAPIKey(r) && !h.playgroundSameOrigin(r) {
		writeJSON(w, 403, map[string]string{"error": "origin_rejected"})
		return true
	}
	if h.cfg.CodeArts == nil {
		codeArtsAdminError(w, codeartsruntime.ErrUnavailable)
		return true
	}
	if !complete {
		var login codeartsruntime.Login
		var err error
		if req.MetadataID != "" {
			login, err = h.cfg.CodeArts.BeginMetadataLogin(r.Context(), req.MetadataID, req.RedirectURI)
		} else {
			login, err = h.cfg.CodeArts.BeginLogin(r.Context(), req.RedirectURI)
		}
		if err != nil {
			codeArtsAdminError(w, err)
			return true
		}
		writeJSON(w, 200, login)
		return true
	}
	result, err := h.cfg.CodeArts.CompleteLogin(r.Context(), req.SessionID, req.CallbackURL, req.Label, req.Models)
	if err != nil {
		codeArtsAdminError(w, err)
		return true
	}
	if result.AccountID != "" && h.cfg.Groups != nil {
		if err := h.cfg.Groups.EnsureAccountGroups(result.AccountID, []string{}); err != nil {
			codeArtsAdminError(w, codeartsruntime.ErrAuthority)
			return true
		}
	}
	writeJSON(w, 200, result)
	return true
}

func codeArtsFailure(err error) (int, string, string) {
	return classifyCodeArtsFailure(err)
}

func codeArtsAdminError(w http.ResponseWriter, err error) {
	status, code, message := codeArtsFailure(err)
	writeJSON(w, status, map[string]any{"ok": false, "error": map[string]string{"code": code, "message": message}})
}
