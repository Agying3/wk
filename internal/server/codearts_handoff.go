package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"workbuddy2api/internal/codeartsruntime"
)

// Admin operations use the ordinary management-plane credential. Peer RPCs
// deliberately bypass that middleware and accept only a scoped receiver token.
func (h *Handler) registerCodeArtsHandoffs() {
	base := "/admin/providers/codearts/handoffs"
	h.mux.HandleFunc("POST "+base+"/receive-tickets", h.withFrontend(h.codeArtsReceiveTicket))
	h.mux.HandleFunc("GET "+base+"/{id}", h.withFrontend(h.codeArtsHandoffStatus))
	h.mux.HandleFunc("POST "+base+"/{id}/rotate-ticket", h.withFrontend(h.codeArtsReceiveTicket))
	h.mux.HandleFunc("POST "+base+"/{id}/abort", h.withFrontend(h.codeArtsHandoffAbort))
	h.mux.HandleFunc("POST "+base+"/{id}/reclaim", h.withFrontend(h.codeArtsHandoffReclaim))
	h.mux.HandleFunc("POST /admin/providers/codearts/accounts/{id}/handoffs", h.withFrontend(h.codeArtsHandoffTransfer))
	h.mux.HandleFunc("GET "+base+"/{id}/peer-status", h.codeArtsHandoffPeer)
	h.mux.HandleFunc("POST "+base+"/{id}/receive", h.codeArtsHandoffPeer)
	h.mux.HandleFunc("POST "+base+"/{id}/resume", h.codeArtsHandoffPeer)
	h.mux.HandleFunc("POST "+base+"/{id}/finalize", h.codeArtsHandoffPeer)
	h.mux.HandleFunc("POST "+base+"/{id}/revoke", h.codeArtsHandoffPeer)
}

func codeArtsHandoffBody(w http.ResponseWriter, r *http.Request, target any, limit int64) bool {
	if r.Body == nil {
		codeArtsHandoffError(w, codeartsruntime.ErrHandoffTicket)
		return false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	d.DisallowUnknownFields()
	if d.Decode(target) != nil || d.Decode(new(any)) != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_handoff_request"})
		return false
	}
	return true
}

func codeArtsHandoffError(w http.ResponseWriter, err error) {
	status, code := http.StatusServiceUnavailable, "codearts_handoff_unavailable"
	switch {
	case errors.Is(err, errAmbiguousAccountID):
		status, code = http.StatusConflict, "ambiguous_account_id"
	case errors.Is(err, codeartsruntime.ErrHandoffTicket):
		status, code = http.StatusUnauthorized, "codearts_handoff_ticket_invalid"
	case errors.Is(err, codeartsruntime.ErrNotFound):
		status, code = http.StatusNotFound, "codearts_handoff_not_found"
	case errors.Is(err, codeartsruntime.ErrBusy):
		status, code = http.StatusTooManyRequests, "codearts_handoff_busy"
	case errors.Is(err, codeartsruntime.ErrModels):
		status, code = http.StatusBadRequest, "codearts_handoff_groups_invalid"
	case errors.Is(err, codeartsruntime.ErrDuplicate):
		status, code = http.StatusConflict, "codearts_handoff_duplicate_subject"
	case errors.Is(err, codeartsruntime.ErrHandoffCleanup):
		status, code = http.StatusConflict, "codearts_handoff_cleanup_pending"
	case errors.Is(err, codeartsruntime.ErrHandoff), errors.Is(err, codeartsruntime.ErrHandoffUnknown):
		status, code = http.StatusConflict, "codearts_handoff_recovery_required"
	}
	writeJSON(w, status, map[string]any{"ok": false, "error": map[string]string{"code": code, "message": "CodeArts handoff could not complete; inspect its persisted status before recovery"}})
}

func (h *Handler) codeArtsHandoffAdminAllowed(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	// Ticket issuance/rotation responses and source POST bodies contain a
	// capability. Apply the same TLS-or-actual-loopback boundary as peer RPCs;
	// forwarded headers never assert that the transport is protected.
	if !handoffPeerTransportProtected(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "handoff_protected_transport_required"})
		return false
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "handoff_query_forbidden"})
		return false
	}
	if h.cfg.CodeArts == nil {
		codeArtsHandoffError(w, codeartsruntime.ErrUnavailable)
		return false
	}
	if r.Method != http.MethodGet && !h.validAPIKey(r) && !h.playgroundSameOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "origin_rejected"})
		return false
	}
	return true
}

func (h *Handler) codeArtsReceiveTicket(w http.ResponseWriter, r *http.Request) {
	if !h.codeArtsHandoffAdminAllowed(w, r) {
		return
	}
	var request struct {
		Groups           []string `json:"groups,omitempty"`
		ExpiresInSeconds int      `json:"expires_in_seconds"`
	}
	if !codeArtsHandoffBody(w, r, &request, 8192) {
		return
	}
	if request.ExpiresInSeconds != 0 && (request.ExpiresInSeconds < 60 || request.ExpiresInSeconds > 3600) {
		writeJSON(w, 400, map[string]string{"error": "invalid_handoff_expiry"})
		return
	}
	var ticket codeartsruntime.ReceiveTicket
	var err error
	if id := r.PathValue("id"); id != "" {
		if len(request.Groups) != 0 {
			writeJSON(w, 400, map[string]string{"error": "handoff_groups_immutable"})
			return
		}
		ticket, err = h.cfg.CodeArts.RotateReceiveTicket(r.Context(), id, time.Duration(request.ExpiresInSeconds)*time.Second)
	} else {
		if len(request.Groups) == 0 {
			codeArtsHandoffError(w, codeartsruntime.ErrModels)
			return
		}
		if err = h.validateCodeArtsGroups(request.Groups); err != nil {
			codeArtsHandoffError(w, err)
			return
		}
		ticket, err = h.cfg.CodeArts.CreateReceiveTicket(r.Context(), request.Groups, time.Duration(request.ExpiresInSeconds)*time.Second)
	}
	if err != nil {
		codeArtsHandoffError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ticket)
}

func (h *Handler) codeArtsHandoffStatus(w http.ResponseWriter, r *http.Request) {
	if !h.codeArtsHandoffAdminAllowed(w, r) {
		return
	}
	status, err := h.cfg.CodeArts.GetHandoff(r.Context(), r.PathValue("id"))
	if err != nil {
		codeArtsHandoffError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (h *Handler) codeArtsHandoffAbort(w http.ResponseWriter, r *http.Request) {
	if !h.codeArtsHandoffAdminAllowed(w, r) {
		return
	}
	var empty struct{}
	if !codeArtsHandoffBody(w, r, &empty, 1024) {
		return
	}
	status, err := h.cfg.CodeArts.AbortHandoff(r.Context(), r.PathValue("id"))
	if err != nil {
		codeArtsHandoffError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (h *Handler) codeArtsHandoffTransfer(w http.ResponseWriter, r *http.Request) {
	if !h.codeArtsHandoffAdminAllowed(w, r) {
		return
	}
	var destination codeartsruntime.HandoffDestination
	if !codeArtsHandoffBody(w, r, &destination, 8192) {
		return
	}
	peer, err := codeartsruntime.NewHTTPHandoffPeer(destination.URL, nil)
	if err != nil {
		codeArtsHandoffError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Minute)
	defer cancel()
	status, err := h.cfg.CodeArts.TransferAccount(ctx, r.PathValue("id"), destination, peer)
	if err != nil && status.HandoffID == "" {
		codeArtsHandoffError(w, err)
		return
	}
	// A persisted unknown result is a recoverable state, not a failed-new
	// transaction. Returning it lets the UI retain the same handoff identity.
	writeJSON(w, http.StatusOK, status)
}

func (h *Handler) codeArtsHandoffReclaim(w http.ResponseWriter, r *http.Request) {
	if !h.codeArtsHandoffAdminAllowed(w, r) {
		return
	}
	var destination codeartsruntime.HandoffDestination
	if !codeArtsHandoffBody(w, r, &destination, 8192) {
		return
	}
	if destination.HandoffID != r.PathValue("id") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "handoff_identity_mismatch"})
		return
	}
	peer, err := codeartsruntime.NewHTTPHandoffPeer(destination.URL, nil)
	if err != nil {
		codeArtsHandoffError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Minute)
	defer cancel()
	status, err := h.cfg.CodeArts.ReclaimHandoff(ctx, r.PathValue("id"), destination, peer)
	if err != nil && status.HandoffID == "" {
		codeArtsHandoffError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func handoffPeerTransportProtected(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (h *Handler) bindCodeArtsHandoffGroups(ctx context.Context, id string, names []string) error {
	if err := h.ensureUnambiguousAccountID(ctx, id); err != nil {
		return err
	}
	account, err := h.cfg.CodeArts.Get(ctx, id)
	if err != nil {
		return err
	}
	if account.Enabled || account.State != "handoff_pending" {
		return codeartsruntime.ErrHandoffUnknown
	}
	if err := h.validateCodeArtsGroups(names); err != nil {
		return err
	}
	if len(names) == 0 {
		return codeartsruntime.ErrModels
	}
	if err := h.cfg.Groups.SetAccountGroups(id, names); err != nil {
		return codeartsruntime.ErrAuthority
	}
	return nil
}

func (h *Handler) codeArtsHandoffPeer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.cfg.CodeArts == nil {
		codeArtsHandoffError(w, codeartsruntime.ErrUnavailable)
		return
	}
	if !handoffPeerTransportProtected(r) || r.URL.RawQuery != "" || r.URL.ForceQuery {
		codeArtsHandoffError(w, codeartsruntime.ErrHandoffTicket)
		return
	}
	// Only the short-lived capability is accepted. Neither the admin key nor
	// an admin session cookie substitutes for ticket authentication.
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") || len(r.Header.Values("Authorization")) != 1 {
		codeArtsHandoffError(w, codeartsruntime.ErrHandoffTicket)
		return
	}
	token := strings.TrimPrefix(auth, "Bearer ")
	id := r.PathValue("id")
	if !handoffWireToken(id, "cah_") || !handoffWireToken(token, "ht_") {
		codeArtsHandoffError(w, codeartsruntime.ErrHandoffTicket)
		return
	}
	if !h.allowCodeArtsHandoffPeer(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		h.accountAdminMu.Lock()
		defer h.accountAdminMu.Unlock()
	}
	if _, err := h.cfg.CodeArts.PeerHandoffStatus(r.Context(), id, token); err != nil {
		codeArtsHandoffError(w, err)
		return
	}
	var status codeartsruntime.HandoffStatus
	var err error
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/peer-status"):
		status, err = h.cfg.CodeArts.PeerHandoffStatus(r.Context(), id, token)
	case strings.HasSuffix(r.URL.Path, "/receive"):
		var bundle codeartsruntime.HandoffBundle
		if !codeArtsHandoffBody(w, r, &bundle, codeartsruntime.MaxHandoffReceiveBytes) {
			return
		}
		status, err = h.cfg.CodeArts.ReceiveHandoff(r.Context(), id, token, bundle, h.bindCodeArtsHandoffGroups)
	case strings.HasSuffix(r.URL.Path, "/resume"):
		var empty struct{}
		if !codeArtsHandoffBody(w, r, &empty, 1024) {
			return
		}
		status, err = h.cfg.CodeArts.ResumeReceiveHandoff(r.Context(), id, token, h.bindCodeArtsHandoffGroups)
	case strings.HasSuffix(r.URL.Path, "/finalize"):
		var commit codeartsruntime.HandoffCommit
		if !codeArtsHandoffBody(w, r, &commit, 8192) {
			return
		}
		status, err = h.cfg.CodeArts.FinalizeReceiveHandoff(r.Context(), id, token, commit, h.bindCodeArtsHandoffGroups)
	case strings.HasSuffix(r.URL.Path, "/revoke"):
		var revocation codeartsruntime.HandoffRevocation
		if !codeArtsHandoffBody(w, r, &revocation, 8192) {
			return
		}
		status, err = h.cfg.CodeArts.RevokeReceiveHandoff(r.Context(), id, token, revocation)
	default:
		codeArtsHandoffError(w, codeartsruntime.ErrHandoffTicket)
		return
	}
	if err != nil {
		codeArtsHandoffError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func handoffWireToken(value, prefix string) bool {
	if len(value) != len(prefix)+40 || !strings.HasPrefix(value, prefix) {
		return false
	}
	for _, ch := range value[len(prefix):] {
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}
