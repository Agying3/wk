package server

import (
	"encoding/json"
	"time"

	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

// The WorkBuddy catalog is advisory. Apply account restrictions even to
// static fallbacks, without making per-account discovery an admission rule.
func (h *Handler) filterWorkBuddyModels(items []map[string]any, allow map[string]bool) []map[string]any {
	if h.cfg.Pool == nil {
		return items
	}
	accounts := h.cfg.Pool.List()
	if h.cfg.Pool.SharedError() != nil {
		return []map[string]any{}
	}
	if len(accounts) == 0 && allow == nil {
		return items // compatibility for a discovery-only instance
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		id, _ := item["id"].(string)
		for i := range accounts {
			s := &accounts[i]
			if (allow == nil || allow[s.UID]) && workBuddyModelBlock(s, id) == "" {
				out = append(out, item)
				break
			}
		}
	}
	return out
}

func workBuddyModelBlock(s *pool.Status, id string) string {
	if s.Disabled || s.Deleting || len(s.PendingGroups) != 0 {
		return "disabled"
	}
	model := upstream.NormalizeModelID(id)
	if reason := s.Scheduling.Block(model, s.EffectiveCredits, s.CreditUpdatedAt > 0 && s.UnknownCharges == 0, false); reason != "" {
		return reason
	}
	if c, ok := s.ModelCooldowns[model]; ok && time.Now().Before(c.Until) {
		return "model_rate_limited"
	}
	if time.Now().Before(s.AuthUntil) {
		return "authentication_isolated"
	}
	if time.Now().Before(s.BreakerUntil) {
		return "circuit_breaker"
	}
	if s.Cooling {
		return "cooldown"
	}
	return ""
}

func (h *Handler) workBuddyModelSnapshots(statuses []pool.Status, allow map[string]bool, includeDisabled bool) map[string]json.RawMessage {
	if h.cfg.Collection == nil {
		return nil
	}
	uids := make([]string, 0, len(statuses))
	for _, st := range statuses {
		if (includeDisabled || !st.Disabled) && (allow == nil || allow[st.UID]) {
			uids = append(uids, st.UID)
		}
	}
	return h.cfg.Collection.SnapshotData(uids, "models")
}

func workBuddyCatalog(s pool.Status, accountReason string, data json.RawMessage) ([]string, []map[string]string) {
	models, catalog := []string{}, []map[string]string{}
	var infos []upstream.ModelInfo
	if json.Unmarshal(data, &infos) != nil {
		return models, catalog
	}
	for _, info := range infos {
		if info.ID == "" {
			continue
		}
		reason := accountReason
		if reason == "" {
			reason = workBuddyModelBlock(&s, info.ID)
		}
		if reason == "" {
			models = append(models, info.ID)
		}
		catalog = append(catalog, map[string]string{"name": info.ID, "reason": reason})
	}
	return models, catalog
}
