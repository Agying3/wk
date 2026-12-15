package server

import (
	"encoding/json"
	"net/http"
	"path"
	"time"

	"workbuddy2api/internal/provider"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

const raccoonTransferFormat = "workbuddy2api-raccoon"

type raccoonTransferRequest struct {
	Password string                `json:"password"`
	IDs      []string              `json:"account_ids"`
	Bundle   accountTransferBundle `json:"bundle"`
	Groups   []string              `json:"groups"`
}
type raccoonTransferEntry struct {
	ID     string          `json:"account_id"`
	Groups []string        `json:"groups"`
	Item   json.RawMessage `json:"item"`
}

func (h *Handler) raccoonTransfer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.validAPIKey(r) && !h.playgroundSameOrigin(r) {
		raccoonError(w, rc.Fail(403, "origin_rejected"))
		return
	}
	if h.cfg.Raccoon == nil {
		raccoonError(w, rc.Fail(503, "raccoon_unavailable"))
		return
	}
	if !h.accountTransferMu.TryLock() {
		raccoonError(w, rc.Fail(409, "transfer_busy"))
		return
	}
	defer h.accountTransferMu.Unlock()
	var req raccoonTransferRequest
	if !decodeTransfer(w, r, &req) {
		return
	}
	invalid := func() { raccoonError(w, rc.Fail(400, "invalid_raccoon_transfer")) }
	if !transferPasswordOK(req.Password) {
		invalid()
		return
	}
	action := path.Base(r.URL.Path)
	var entries []raccoonTransferEntry
	if action != "export" {
		if len(req.IDs) > 0 || openTransfer(req.Bundle, req.Password, raccoonTransferFormat, &entries) != nil || len(entries) == 0 || len(entries) > 100 {
			invalid()
			return
		}
	} else if len(req.IDs) == 0 || len(req.IDs) > 100 || len(req.Groups) > 0 || req.Bundle.Format != "" {
		invalid()
		return
	}
	if action == "export" {
		h.accountAdminMu.Lock()
		defer h.accountAdminMu.Unlock()
	}
	known, err := h.compatibleRaccoonGroups()
	if err != nil {
		raccoonError(w, err)
		return
	}
	accounts, err := h.cfg.Raccoon.List(r.Context())
	if err != nil {
		raccoonError(w, err)
		return
	}
	if action == "export" {
		bundle, e := h.exportRaccoon(r, req, accounts, known)
		if e != nil {
			raccoonError(w, e)
			return
		}
		writeJSON(w, 200, bundle)
		return
	}
	if err = known.validate(req.Groups); err != nil {
		raccoonError(w, err)
		return
	}
	body := raccoonImportBody{Groups: req.Groups}
	seen := map[string]bool{}
	for _, entry := range entries {
		if seen[entry.ID] || entry.ID == "" || !validUniqueJSON(entry.Item) || len(entry.Groups) == 0 {
			invalid()
			return
		}
		seen[entry.ID] = true
		body.Accounts = append(body.Accounts, entry.Item)
		body.transferGroups = append(body.transferGroups, entry.Groups)
	}
	rows, count, _ := h.planRaccoonImport(body, known, accounts, false)
	for i, row := range rows {
		if row.ID != entries[i].ID {
			invalid()
			return
		}
	}
	// Bind both the encrypted input and the target group override. Credentials
	// and passwords are never returned by preview or cached between requests.
	raw, _ := json.Marshal(struct {
		Bundle accountTransferBundle
		Groups []string
	}{req.Bundle, req.Groups})
	digest := raccoonPreviewID(raw, rows)
	if action == "preview" {
		writeJSON(w, 200, map[string]any{"preview": true, "preview_id": digest, "success": count, "results": rows})
		return
	}
	if r.Header.Get("X-Raccoon-Preview") != digest {
		raccoonError(w, rc.Fail(409, "raccoon_preview_changed"))
		return
	}
	h.applyRaccoonRows(w, r, rows, count, "", known)
}

func (h *Handler) exportRaccoon(r *http.Request, req raccoonTransferRequest, accounts map[string]*rr.Account, known raccoonGroupSet) (accountTransferBundle, error) {
	var empty accountTransferBundle
	invalid := rc.Fail(409, "raccoon_export_unavailable")
	slots := map[string]string{}
	if h.cfg.ReqProxy != nil {
		_, bindings := h.cfg.ReqProxy.Views()
		for _, b := range bindings {
			slots[b.UID] = b.SlotID
		}
	}
	seen := map[string]bool{}
	entries := make([]raccoonTransferEntry, 0, len(req.IDs))
	for _, id := range req.IDs {
		a := accounts[id]
		if a == nil || a.RenewAttempt != "" || a.RenewError != "" || a.ID != id || seen[id] || a.AuthFailed || a.Deleted || a.Version == 0 || a.Ref == "" || len(a.PendingGroups) > 0 || a.Expires <= time.Now().Unix() {
			return empty, invalid
		}
		seen[id] = true
		key := provider.GroupKey(provider.Raccoon, id)
		names := h.cfg.Groups.RegisteredGroups(key)
		if len(names) == 0 || known.validate(names) != nil || h.cfg.Groups.CheckShared() != nil {
			return empty, invalid
		}
		rec, e := h.cfg.Raccoon.Secrets.Load(r.Context(), a.Ref)
		var c rc.Credential
		if e != nil || rec.Generation != a.Version || json.Unmarshal(rec.Payload, &c) != nil {
			return empty, invalid
		}
		item := map[string]any{"access_token": c.AccessToken, "device_id": c.DeviceID, "label": a.Label, "weight": a.Scheduling.WeightFactor(), "reserve_credits": a.Scheduling.ReserveCredits, "disabled_models": a.Scheduling.DisabledModels, "proxy_slot": slots[key]}
		if c.RefreshToken != "" {
			item["refresh_token"] = c.RefreshToken
		}
		var uid json.RawMessage
		if a.ExportUID != "" {
			item["uid"] = a.ExportUID
			uid, _ = json.Marshal(a.ExportUID)
		}
		identity, exp, _, e := c.ImportIdentity(time.Now(), uid)
		if e != nil || identity != id || exp != a.Expires {
			return empty, invalid
		}
		raw, e := json.Marshal(item)
		if e != nil {
			return empty, invalid
		}
		entries = append(entries, raccoonTransferEntry{ID: id, Groups: names, Item: raw})
	}
	b, err := sealTransfer(entries, req.Password, raccoonTransferFormat)
	if err != nil {
		return empty, invalid
	}
	// The credential backend and PBKDF2 may be slow. Reauthorization is
	// allowed to finish meanwhile, including in another process. Check the
	// entire sealed batch against one fresh authority snapshot before release.
	current, e := h.cfg.Raccoon.List(r.Context())
	if e != nil {
		return empty, e
	}
	now := time.Now().Unix()
	for _, id := range req.IDs {
		old, a := accounts[id], current[id]
		if a == nil || a.RenewAttempt != "" || a.RenewError != "" || a.Deleted || a.AuthFailed || len(a.PendingGroups) > 0 || a.Version != old.Version || a.Ref != old.Ref || a.Expires != old.Expires || a.Expires <= now {
			return empty, rc.Fail(409, "raccoon_export_changed")
		}
	}
	return b, nil
}
