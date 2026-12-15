package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
)

// The ordinary API accepts accounts + groups. A v1 export may be posted
// directly or nested in document when the operator overrides the groups.
type raccoonImportBody struct {
	transferGroups [][]string
	Accounts       []json.RawMessage `json:"accounts"`
	Groups         []string          `json:"groups"`
	Document       json.RawMessage   `json:"document"`
	Documents      []json.RawMessage `json:"documents"`
	Version        *int              `json:"version"`
	Realm          string            `json:"realm"`
	Count          *int              `json:"count"`
	ExportedAt     string            `json:"exported_at"`
}

func parseRaccoonImport(raw []byte) (raccoonImportBody, bool) {
	var b raccoonImportBody
	if !utf8.Valid(raw) || !validUniqueJSON(raw) {
		return b, false
	}
	decode := func(data []byte, dst *raccoonImportBody, allowBatch bool) bool {
		var fields map[string]json.RawMessage
		if json.Unmarshal(data, &fields) != nil {
			return false
		}
		for k := range fields {
			switch k {
			case "accounts", "groups", "document", "version", "realm", "count", "exported_at":
			case "documents":
				if !allowBatch {
					return false
				}
			default:
				return false
			}
		}
		if json.Unmarshal(data, dst) != nil {
			return false
		}
		_, v := fields["version"]
		_, r := fields["realm"]
		_, c := fields["count"]
		_, at := fields["exported_at"]
		_, hasGroups := fields["groups"]
		_, hasAccounts := fields["accounts"]
		if _, batch := fields["documents"]; batch {
			return len(dst.Documents) > 0 && len(dst.Documents) <= 100 &&
				!hasAccounts && dst.Document == nil && !v && !r && !c && !at
		}
		if dst.Document != nil && hasAccounts {
			return false
		}
		if v || r || c || at {
			if hasGroups {
				return false
			}
			return dst.Version != nil && *dst.Version == 1 && dst.Realm == "raccoon" && dst.Count != nil && *dst.Count == len(dst.Accounts) && dst.Document == nil
		}
		return true
	}
	if !decode(raw, &b, true) {
		return b, false
	}
	// Keep envelopes intact until each version, realm and count has been
	// checked. Plan the flattened rows together for cross-file deduplication.
	for _, doc := range b.Documents {
		var rows []json.RawMessage
		if len(doc) > 0 && doc[0] == '[' {
			if json.Unmarshal(doc, &rows) != nil {
				return b, false
			}
		} else {
			var inner raccoonImportBody
			if !decode(doc, &inner, false) || inner.Version == nil {
				return b, false
			}
			rows = inner.Accounts
		}
		if len(rows) == 0 || len(b.Accounts)+len(rows) > 100 {
			return b, false
		}
		b.Accounts = append(b.Accounts, rows...)
	}
	if b.Document != nil {
		var inner raccoonImportBody
		if b.Accounts != nil || !decode(b.Document, &inner, false) || inner.Version == nil || inner.Groups != nil {
			return b, false
		}
		inner.Groups = b.Groups
		b = inner
	}
	return b, len(b.Accounts) > 0 && len(b.Accounts) <= 100
}

type raccoonImportItem struct {
	rc.Credential
	Label          string          `json:"label"`
	UID            json.RawMessage `json:"uid"`
	Nickname       string          `json:"nickname"`
	Note           string          `json:"note"`
	ClientDeviceID string          `json:"client_device_id"`
	Expires        *int64          `json:"expires_at"`
	Group          string          `json:"group"`
	ProxySlot      string          `json:"proxy_slot"`
	Weight         *float64        `json:"weight"`
	Reserve        *float64        `json:"reserve_credits"`
	Disabled       []string        `json:"disabled_models"`
	// These fields are accepted for compatibility and never enter storage.
	Phone        string   `json:"phone"`
	DeviceState  string   `json:"device_state"`
	Points       *float64 `json:"points"`
	Email        string   `json:"email"`
	RefreshToken string   `json:"refresh_token"`
}

func parseRaccoonItem(raw json.RawMessage, reauthorize bool) (raccoonImportItem, error) {
	var item raccoonImportItem
	var fields map[string]json.RawMessage
	invalid := rc.Fail(400, "invalid_raccoon_import_item")
	if len(raw) > 0 && raw[0] == '"' {
		if json.Unmarshal(raw, &item.AccessToken) != nil {
			return item, invalid
		}
		item.AccessToken = strings.TrimSpace(item.AccessToken)
		return item, nil
	}
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return item, invalid
	}
	for k := range fields {
		switch k {
		case "access_token", "device_id", "uid", "client_device_id", "expires_at":
		case "label", "nickname", "note", "group", "proxy_slot", "weight", "reserve_credits", "disabled_models", "email", "refresh_token", "phone", "device_state", "points":
			if reauthorize {
				delete(fields, k)
			}
		default:
			return item, invalid
		}
	}
	if reauthorize {
		raw, _ = json.Marshal(fields)
	}
	if json.Unmarshal(raw, &item) != nil {
		return item, invalid
	}
	if item.DeviceID != "" && item.ClientDeviceID != "" && item.DeviceID != item.ClientDeviceID {
		return item, rc.Fail(400, "device_mismatch")
	}
	if item.DeviceID == "" {
		item.DeviceID = item.ClientDeviceID
	}
	item.Label = strings.TrimSpace(item.Label)
	if item.Label == "" {
		item.Label = strings.TrimSpace(item.Nickname)
		if note := strings.TrimSpace(item.Note); note != "" && item.Label != note {
			if item.Label != "" {
				item.Label += " · "
			}
			item.Label += note
		}
	}
	if len(item.Label) > 200 {
		return item, rc.Fail(400, "invalid_label")
	}
	item.Group = strings.TrimSpace(item.Group)
	item.ProxySlot = strings.TrimSpace(item.ProxySlot)
	return item, nil
}

func (item raccoonImportItem) checkExpiry(exp int64) error {
	if item.Expires != nil {
		t := *item.Expires
		if t >= 1e12 {
			t /= 1000
		}
		if t != exp {
			return rc.Fail(400, "expiry_mismatch")
		}
	}
	return nil
}

func (item raccoonImportItem) policy() (rr.Scheduling, error) {
	var p rr.Scheduling
	invalid := rc.Fail(400, "invalid_raccoon_policy")
	if item.Weight != nil {
		if *item.Weight <= 0 || *item.Weight > 1e6 {
			return p, invalid
		}
		p.Weight = *item.Weight
	}
	if item.Reserve != nil && *item.Reserve < 0 || len(item.Disabled) > 1000 {
		return p, invalid
	}
	p.ReserveCredits = item.Reserve
	seen := map[string]bool{}
	for _, name := range item.Disabled {
		name = strings.TrimPrefix(strings.TrimSpace(name), "raccoon/")
		m, e := provider.Parse("raccoon/" + name)
		if e != nil || len(name) > 256 || m.Native != name {
			return p, invalid
		}
		if !seen[name] {
			p.DisabledModels = append(p.DisabledModels, name)
			seen[name] = true
		}
	}
	return p, nil
}

func (known raccoonGroupSet) targets(overrides []string, source string) ([]string, bool, error) {
	if len(overrides) > 0 {
		return overrides, false, nil
	}
	if source != "" && known[source] {
		return []string{source}, false, nil
	}
	target := []string{groups.DefaultGroup}
	return target, source != "", known.validate(target)
}

func (h *Handler) raccoonImportSlot(id string, names []string, slot string, commit bool, pending int) bool {
	if h.cfg.ReqProxy == nil {
		return false
	}
	allowed := (proxyGroupResolver{h: h}).forGroups(names)
	return h.cfg.Groups.CheckShared() == nil && h.cfg.ReqProxy.MatchImportSlot(provider.GroupKey(provider.Raccoon, id), groups.RegionCN, slot, allowed, commit, pending)
}

// Only exported fields are returned or hashed as preview results. Credentials
// and proposed policy stay private until the whole batch passes preflight.
type raccoonImportRow struct {
	Index      int      `json:"index"`
	ID         string   `json:"account_id"`
	Expiry     int64    `json:"expires_at"`
	Status     string   `json:"status"`
	Code       string   `json:"code,omitempty"`
	Groups     []string `json:"groups,omitempty"`
	Slot       string   `json:"proxy_slot,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
	credential rc.Credential
	exportUID  json.RawMessage
	label      string
	policy     rr.Scheduling
	resume     bool
}

func (h *Handler) planRaccoonImport(body raccoonImportBody, known raccoonGroupSet, accounts map[string]*rr.Account, replace bool) ([]raccoonImportRow, int, bool) {
	seen := map[string]bool{}
	pending := map[string]int{}
	rows := make([]raccoonImportRow, len(body.Accounts))
	ready := 0
	needsConfirmation := len(body.Documents) > 0
	now := time.Now()
	for i, raw := range body.Accounts {
		targets := body.Groups
		if len(body.transferGroups) > 0 && len(targets) == 0 {
			targets = body.transferGroups[i]
		}
		row := &rows[i]
		row.Index = i
		row.Status = "failed"
		item, err := parseRaccoonItem(raw, replace)
		if err == nil {
			row.ID, row.Expiry, _, err = item.ImportIdentity(now, item.UID)
		}
		if err == nil {
			err = item.checkExpiry(row.Expiry)
		}
		existing := accounts[row.ID]
		if err == nil && !replace && !seen[row.ID] && existing != nil && !existing.Enabled && !existing.Deleted && existing.Version > 0 && len(existing.PendingGroups) > 0 {
			row.resume = true
			row.Groups = existing.PendingGroups
			err = known.validate(row.Groups)
			if err == nil && len(targets) > 0 && !slices.Equal(targets, row.Groups) {
				err = rc.Fail(409, "pending_groups_changed")
			}
			row.Warnings = append(row.Warnings, "resume_groups")
		}
		if err == nil && !replace && !row.resume && (existing != nil || seen[row.ID]) {
			row.Status = "skipped"
			row.Code = "account_exists"
			continue
		}
		if err == nil && !replace && !row.resume {
			row.policy, err = item.policy()
			if err == nil {
				var fallback bool
				row.Groups, fallback, err = known.targets(targets, item.Group)
				if err == nil && len(body.transferGroups) > 0 {
					err = known.validate(row.Groups)
				}
				if err == nil && fallback {
					needsConfirmation = true
					row.Warnings = append(row.Warnings, "group_fallback")
				}
			}
			if item.RefreshToken != "" {
				row.Warnings = append(row.Warnings, "refresh_ignored")
			}
			if err == nil && item.ProxySlot != "" {
				if h.raccoonImportSlot(row.ID, row.Groups, item.ProxySlot, false, pending[item.ProxySlot]) {
					row.Slot = item.ProxySlot
					pending[item.ProxySlot]++
				} else {
					row.Warnings = append(row.Warnings, "slot_unmatched")
				}
			}
		}
		if err != nil {
			row.Code = rr.Failure(err).Code
			continue
		}
		row.Status = "new"
		row.credential, row.label = item.Credential, item.Label
		row.exportUID = item.UID
		seen[row.ID] = true
		ready++
	}
	return rows, ready, needsConfirmation
}

// Bind a confirmation to the exact input and all resolved outcomes. There is
// no credential cache, and no process-local preview session to lose at handoff.
func raccoonPreviewID(raw []byte, rows []raccoonImportRow) string {
	h := sha256.New()
	h.Write(raw)
	h.Write([]byte{0})
	_ = json.NewEncoder(h).Encode(rows)
	return hex.EncodeToString(h.Sum(nil))
}

func (h *Handler) commitRaccoonRow(r *http.Request, row *raccoonImportRow, replace string) error {
	var err error
	if !row.resume {
		_, err = h.cfg.Raccoon.ImportPending(r.Context(), row.credential, row.label, replace, row.policy, row.exportUID, row.Groups)
	}
	if err != nil && rr.Failure(err).Code == "previous_credential_cleanup_failed" {
		// The credential switch committed. Do not encourage a second replacement.
		row.Code = "previous_credential_cleanup_failed"
	} else if err != nil {
		return err
	}
	key := provider.GroupKey(provider.Raccoon, row.ID)
	if replace != "" {
		if h.cfg.Collection != nil {
			h.cfg.Collection.Forget(key)
		}
		return nil
	}
	if err = h.finishRaccoonGroups(r, row.ID, row.Groups); err != nil {
		row.Slot = ""
		return rc.Fail(503, "imported_disabled_group_assignment_failed")
	}
	if row.Slot != "" && !h.raccoonImportSlot(row.ID, row.Groups, row.Slot, true, 0) {
		row.Slot = ""
		row.Warnings = append(row.Warnings, "slot_unmatched")
	}
	return nil
}

// A retry only completes the recorded membership. It never replaces the
// credential, policy, or an intervening administrator's group changes.
func (h *Handler) finishRaccoonGroups(r *http.Request, id string, names []string) error {
	a, e := h.cfg.Raccoon.Get(r.Context(), id)
	if e != nil || a.Enabled || a.Deleted || !slices.Equal(a.PendingGroups, names) || len(names) == 0 {
		return rc.Fail(409, "account_changed")
	}
	key := provider.GroupKey(provider.Raccoon, id)
	current := h.cfg.Groups.RegisteredGroups(key)
	if h.cfg.Groups.CheckShared() != nil {
		return rc.Fail(503, "group_store_unavailable")
	}
	if len(current) == 0 {
		if err := h.cfg.Groups.ChangeAccountGroups(key, provider.Raccoon, groups.RegionCN, names, "replace"); err != nil {
			return err
		}
	} else if !slices.Equal(current, names) {
		return rc.Fail(409, "pending_groups_changed")
	}
	return h.cfg.Raccoon.Control(r.Context(), id, "groups-assigned", "")
}

// Complete replacement requires all three settings and the revision displayed
// when the editor was opened. Missing fields cannot silently clear a limit.
func (h *Handler) raccoonScheduling(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.validAPIKey(r) && !h.playgroundSameOrigin(r) {
		raccoonError(w, rc.Fail(403, "origin_rejected"))
		return
	}
	if h.cfg.Raccoon == nil {
		raccoonError(w, rc.Fail(503, "raccoon_unavailable"))
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	var fields map[string]json.RawMessage
	var item raccoonImportItem
	var revision string
	if err != nil || !utf8.Valid(raw) || !validUniqueJSON(raw) || json.Unmarshal(raw, &fields) != nil || len(fields) != 4 ||
		json.Unmarshal(fields["policy_revision"], &revision) != nil || revision == "" || fields["reserve_credits"] == nil ||
		json.Unmarshal(raw, &item) != nil || item.Weight == nil || item.Disabled == nil || fields["weight"] == nil || fields["disabled_models"] == nil {
		raccoonError(w, rc.Fail(400, "invalid_raccoon_policy"))
		return
	}
	policy, err := item.policy()
	if err != nil {
		raccoonError(w, err)
		return
	}
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	if err = h.cfg.Raccoon.SetScheduling(r.Context(), r.PathValue("id"), policy, revision); err != nil {
		raccoonError(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}
