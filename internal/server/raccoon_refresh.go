package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"workbuddy2api/internal/collection"
	rc "workbuddy2api/internal/providers/raccoon"
)

func (h *Handler) raccoonRefresh(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	authorized := func() bool { return h.validAPIKey(r) || h.playgroundSameOrigin(r) && h.frontendSession(r) }
	if !authorized() {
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
	switch req.Resource {
	case "keepalive", "models", "balance", "credential", "tasks", "usage", "session":
	default:
		raccoonError(w, rc.Fail(400, "unsupported_resource"))
		return
	}
	id := r.PathValue("id")
	manager := h.accountJobs()
	var e error
	if manager == nil {
		if req.Resource == "keepalive" {
			e = h.cfg.Raccoon.Renew(r.Context(), id, true)
		} else {
			e = h.cfg.Raccoon.Refresh(r.Context(), id, req.Resource, req.IncludeDisabled)
		}
	} else {
		before, err := h.cfg.Raccoon.Get(r.Context(), id)
		if err != nil {
			raccoonError(w, err)
			return
		}
		e = manager.RunTask(r.Context(), collection.TaskRequest{UID: "raccoon/" + id, Kind: "refresh-" + req.Resource, Manual: true, Run: func(ctx context.Context) error {
			// A queued request cannot inherit authorization for a replacement.
			if !authorized() {
				return rc.Fail(403, "origin_rejected")
			}
			current, err := h.cfg.Raccoon.Get(ctx, id)
			if err != nil {
				return err
			}
			if current.Ref != before.Ref || current.Version != before.Version {
				return rc.Fail(409, "account_changed")
			}
			if req.Resource == "keepalive" {
				return h.cfg.Raccoon.RenewQueued(ctx, current, true, manager.WaitRequest)
			}
			_, err = h.cfg.Raccoon.RefreshQueued(ctx, current, req.Resource, req.IncludeDisabled, manager.WaitRequest)
			return err
		}})
	}
	if e != nil {
		raccoonError(w, e)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}
