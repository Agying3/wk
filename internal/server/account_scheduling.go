package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/provider"
	rc "workbuddy2api/internal/providers/raccoon"
	"workbuddy2api/internal/upstream"
)

type schedulingInput struct {
	Weight   *float64 `json:"weight"`
	Reserve  *float64 `json:"reserve_credits"`
	Disabled []string `json:"disabled_models"`
}

func (item schedulingInput) providerPolicy(source string) (accountpolicy.Scheduling, error) {
	var p accountpolicy.Scheduling
	invalid := rc.Fail(400, "invalid_"+source+"_policy")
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
		name = strings.TrimSpace(name)
		if source == provider.Raccoon {
			name = strings.TrimPrefix(name, "raccoon/")
		} else {
			name = upstream.NormalizeModelID(name)
		}
		public := name
		if source == provider.Raccoon {
			public = "raccoon/" + name
		}
		m, e := provider.Parse(public)
		if e != nil || m.Provider != source || len(name) > 256 || m.Native != name || name == "-" || strings.ContainsAny(name, " \t\r\n\x00") {
			return p, invalid
		}
		if !seen[name] {
			p.DisabledModels = append(p.DisabledModels, name)
			seen[name] = true
		}
	}
	return p, nil
}

// Complete replacement requires all three settings and the revision displayed
// when the editor was opened. Missing fields cannot silently clear a limit.
func (h *Handler) raccoonScheduling(w http.ResponseWriter, r *http.Request) {
	h.accountScheduling(w, r, provider.Raccoon)
}
func (h *Handler) workBuddyScheduling(w http.ResponseWriter, r *http.Request) {
	h.accountScheduling(w, r, provider.WorkBuddy)
}
func (h *Handler) accountScheduling(w http.ResponseWriter, r *http.Request, source string) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.validAPIKey(r) && !h.playgroundSameOrigin(r) {
		raccoonError(w, rc.Fail(403, "origin_rejected"))
		return
	}
	if source == provider.Raccoon && h.cfg.Raccoon == nil {
		raccoonError(w, rc.Fail(503, "raccoon_unavailable"))
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	var fields map[string]json.RawMessage
	var item schedulingInput
	var revision string
	if err != nil || !utf8.Valid(raw) || !validUniqueJSON(raw) || json.Unmarshal(raw, &fields) != nil || len(fields) != 4 ||
		json.Unmarshal(fields["policy_revision"], &revision) != nil || revision == "" || fields["reserve_credits"] == nil ||
		json.Unmarshal(raw, &item) != nil || item.Weight == nil || item.Disabled == nil || fields["weight"] == nil || fields["disabled_models"] == nil {
		raccoonError(w, rc.Fail(400, "invalid_"+source+"_policy"))
		return
	}
	policy, err := item.providerPolicy(source)
	if err != nil {
		raccoonError(w, err)
		return
	}
	if source == provider.WorkBuddy {
		h.saveWorkBuddyPolicy(w, r.PathValue("id"), revision, &policy, nil)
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
