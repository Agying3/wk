package server

import (
	"encoding/json"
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
	UpdateExisting bool              `json:"update_existing,omitempty"`
	AppendGroups   bool              `json:"append_groups,omitempty"`
	Label          string            `json:"override_label,omitempty"`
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
			case "documents", "update_existing", "append_groups", "override_label":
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
			return len(dst.Documents) > 0 && len(dst.Documents) <= 1000 &&
				!hasAccounts && dst.Document == nil && !v && !r && !c && !at
		}
		if dst.Document != nil && hasAccounts {
			return false
		}
		if v || r || c || at {
			if hasGroups || dst.UpdateExisting || dst.AppendGroups || dst.Label != "" {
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
		if len(rows) == 0 || len(b.Accounts)+len(rows) > 1000 {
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
		inner.UpdateExisting, inner.AppendGroups, inner.Label = b.UpdateExisting, b.AppendGroups, b.Label
		b = inner
	}
	b.Label = strings.TrimSpace(b.Label)
	if b.UpdateExisting && (len(b.Groups) != 0 || b.AppendGroups || b.Label != "") || b.Label != "" && (len(b.Accounts) != 1 || len(b.Label) > 200) || b.AppendGroups && len(b.Groups) == 0 {
		return b, false
	}
	return b, len(b.Accounts) > 0 && len(b.Accounts) <= 1000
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
	Phone       string   `json:"phone"`
	DeviceState string   `json:"device_state"`
	Points      *float64 `json:"points"`
	Email       string   `json:"email"`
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
		case "access_token", "device_id", "uid", "client_device_id", "expires_at", "refresh_token":
		case "label", "nickname", "note", "group", "proxy_slot", "weight", "reserve_credits", "disabled_models", "email", "phone", "device_state", "points":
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
	return (schedulingInput{Weight: item.Weight, Reserve: item.Reserve, Disabled: item.Disabled}).providerPolicy(provider.Raccoon)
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
	Renewable  bool     `json:"renewable,omitempty"`
	credential rc.Credential
	exportUID  json.RawMessage
	label      string
	policy     rr.Scheduling
	expected   string
	resume     bool
}

func (h *Handler) planRaccoonImport(body raccoonImportBody, known raccoonGroupSet, accounts map[string]*rr.Account, replace bool) ([]raccoonImportRow, int, bool) {
	seen := map[string]bool{}
	pending := map[string]int{}
	rows := make([]raccoonImportRow, len(body.Accounts))
	ready := 0
	needsConfirmation := len(body.Documents) > 0 || body.UpdateExisting || body.AppendGroups || body.Label != ""
	replace = replace || body.UpdateExisting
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
			var uid string
			row.ID, row.Expiry, uid, err = item.ImportIdentity(now, item.UID)
			if existing := accounts[row.ID]; err == nil && body.UpdateExisting && existing != nil && uid != "" && existing.ExportUID != "" && uid != existing.ExportUID {
				err = rc.Fail(409, "identity_mismatch")
			}
		}
		if err == nil {
			err = item.checkExpiry(row.Expiry)
		}
		existing := accounts[row.ID]
		if err == nil && body.UpdateExisting {
			switch {
			case existing == nil || existing.Deleted:
				row.Status, row.Code = "skipped", "account_not_found"
				continue
			case seen[row.ID]:
				row.Status, row.Code = "skipped", "account_exists"
				continue
			case existing.Renewable && item.RefreshToken == "":
				err = rc.Fail(409, "refresh_missing")
			case existing.Expires > row.Expiry && !existing.AuthFailed:
				err = rc.Fail(409, "older_credential")
			default:
				row.expected = existing.ImportRevision()
				row.Warnings = append(row.Warnings, "replace_authorization")
			}
		}
		if err == nil && !replace && !seen[row.ID] && existing != nil && !existing.Enabled && !existing.Deleted && existing.Version > 0 && len(existing.PendingGroups) > 0 {
			row.resume = true
			row.Groups = existing.PendingGroups
			err = known.validate(row.Groups)
			if err == nil && len(targets) > 0 && !groups.EqualMemberships(targets, row.Groups) {
				err = rc.Fail(409, "pending_groups_changed")
			}
			if err == nil {
				current, registered, membershipErr := h.cfg.Groups.RegisteredMembership(provider.GroupKey(provider.Raccoon, row.ID))
				if membershipErr != nil {
					err = rc.Fail(503, "group_store_unavailable")
				} else if registered && !groups.EqualMemberships(current, row.Groups) {
					err = rc.Fail(409, "pending_groups_changed")
				}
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
				if body.AppendGroups {
					row.Groups, fallback, err = known.targets(nil, item.Group)
					for _, g := range targets {
						if !slices.Contains(row.Groups, g) {
							row.Groups = append(row.Groups, g)
						}
					}
					if err == nil {
						err = known.validate(row.Groups)
					}
				} else {
					row.Groups, fallback, err = known.targets(targets, item.Group)
				}
				if err == nil && len(body.transferGroups) > 0 {
					err = known.validate(row.Groups)
				}
				if err == nil && fallback {
					needsConfirmation = true
					row.Warnings = append(row.Warnings, "group_fallback")
				}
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
		row.Renewable = item.RefreshToken != "" && !row.resume
		row.credential, row.label = item.Credential, item.Label
		if body.Label != "" {
			row.label = body.Label
		}
		row.exportUID = item.UID
		seen[row.ID] = true
		ready++
	}
	return rows, ready, needsConfirmation
}

// Bind a confirmation to the exact input and all resolved outcomes. There is
// no credential cache, and no process-local preview session to lose at handoff.
func raccoonPreviewID(raw []byte, rows []raccoonImportRow) string {
	var revisions []string
	for _, row := range rows {
		if row.expected != "" {
			revisions = append(revisions, row.expected)
		}
	}
	return importDigest(raw, rows, revisions...)
}

func (h *Handler) commitRaccoonRow(r *http.Request, row *raccoonImportRow, replace string) error {
	var err error
	if !row.resume {
		_, err = h.cfg.Raccoon.ImportChecked(r.Context(), row.credential, row.label, replace, row.policy, row.exportUID, row.Groups, row.expected)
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
	if e != nil || a.Enabled || a.Deleted || !groups.EqualMemberships(a.PendingGroups, names) || len(names) == 0 {
		return rc.Fail(409, "account_changed")
	}
	key := provider.GroupKey(provider.Raccoon, id)
	if err := h.cfg.Groups.ResumeAccountGroups(key, provider.Raccoon, groups.RegionCN, names); err != nil {
		if err == errMembershipChanged {
			return rc.Fail(409, "pending_groups_changed")
		}
		return err
	}
	return h.cfg.Raccoon.Control(r.Context(), id, "groups-assigned", "")
}
