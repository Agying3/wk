package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
	rr "workbuddy2api/internal/raccoonruntime"
)

// V2 is deliberately metadata-only. Credentials, verified identities, local
// backend references and discovery permissions are not portable account data.
type accountMetadataEntry struct {
	ExportUID       string         `json:"export_uid,omitempty"`
	Scheduling      *rr.Scheduling `json:"scheduling,omitempty"`
	Provider        string         `json:"provider"`
	SourceAccountID string         `json:"source_account_id"`
	Label           string         `json:"label"`
	Region          string         `json:"region"`
	Groups          []string       `json:"groups"`
	ManualModels    []string       `json:"manual_models"`
}
type accountMetadataDocument struct {
	Format    string                 `json:"format"`
	Version   int                    `json:"version"`
	Mode      string                 `json:"mode"`
	CreatedAt time.Time              `json:"created_at"`
	Accounts  []accountMetadataEntry `json:"accounts"`
}
type accountMetadataRequest struct {
	Document accountMetadataDocument `json:"document"`
	Accounts []accountReference      `json:"accounts,omitempty"`
}
type accountMetadataReceipt struct {
	Provider              string   `json:"provider"`
	SourceAccountID       string   `json:"source_account_id"`
	AccountID             string   `json:"account_id,omitempty"`
	Label                 string   `json:"label"`
	Status                string   `json:"status"`
	Code                  string   `json:"code,omitempty"`
	Enabled               bool     `json:"enabled"`
	RequiresAuthorization bool     `json:"requires_authorization"`
	Groups                []string `json:"groups"`
	ManualModels          []string `json:"manual_models"`
}

func decodeMetadataRequest(w http.ResponseWriter, r *http.Request, dst any) bool {
	w.Header().Set("Cache-Control", "no-store")
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, accountTransferBytes))
	d.DisallowUnknownFields()
	if d.Decode(dst) != nil || d.Decode(new(any)) != io.EOF {
		transferError(w, 400, "invalid_metadata_document")
		return false
	}
	return true
}

func (h *Handler) accountMetadataExport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Accounts []accountReference `json:"accounts"`
	}
	if !decodeMetadataRequest(w, r, &req) {
		return
	}
	refs, err := normalizedRegistryRefs(req.Accounts, accountTransferLimit)
	if err != nil {
		writeRegistryActionError(w, err)
		return
	}
	if refs[0].Provider == provider.Raccoon {
		doc := accountMetadataDocument{Format: accountTransferFormat, Version: 2, Mode: "metadata", CreatedAt: time.Now().UTC()}
		if h.cfg.Raccoon == nil || h.cfg.Groups == nil || h.cfg.Groups.CheckShared() != nil {
			transferError(w, 503, "account_store_unavailable")
			return
		}
		accounts, err := h.cfg.Raccoon.List(r.Context())
		if err != nil {
			raccoonError(w, err)
			return
		}
		memberships := h.cfg.Groups.SnapshotAccountGroups()
		if h.cfg.Groups.CheckShared() != nil {
			transferError(w, 503, "group_store_unavailable")
			return
		}
		for _, ref := range refs {
			a := accounts[ref.AccountID]
			if ref.Provider != provider.Raccoon || a == nil || a.Deleted {
				transferError(w, 400, "invalid_metadata_account")
				return
			}
			doc.Accounts = append(doc.Accounts, accountMetadataEntry{Provider: provider.Raccoon, ExportUID: a.ExportUID, Scheduling: &a.Scheduling, SourceAccountID: a.ID, Label: a.Label, Region: groups.RegionCN, Groups: append([]string{}, memberships[provider.GroupKey(ref.Provider, a.ID)]...), ManualModels: []string{}})
		}
		writeJSON(w, 200, doc)
		return
	}
	for _, ref := range refs {
		if ref.Provider != provider.CodeArts {
			transferError(w, 400, "workbuddy_use_v1_transfer")
			return
		}
	}
	if h.cfg.CodeArts == nil {
		codeArtsAdminError(w, codeartsruntime.ErrUnavailable)
		return
	}
	if h.cfg.Groups != nil && h.cfg.Groups.CheckShared() != nil {
		codeArtsAdminError(w, codeartsruntime.ErrAuthority)
		return
	}
	accounts, err := h.cfg.CodeArts.List(r.Context())
	if err != nil {
		codeArtsAdminError(w, err)
		return
	}
	byID := map[string]codeartsruntime.Account{}
	for _, a := range accounts {
		byID[a.ID] = a
	}
	doc := accountMetadataDocument{Format: accountTransferFormat, Version: 2, Mode: "metadata", CreatedAt: time.Now().UTC(), Accounts: make([]accountMetadataEntry, 0, len(refs))}
	for _, ref := range refs {
		if err := h.ensureUnambiguousAccountID(r.Context(), ref.AccountID); err != nil {
			writeRegistryActionError(w, err)
			return
		}
		a, ok := byID[ref.AccountID]
		if !ok {
			codeArtsAdminError(w, codeartsruntime.ErrNotFound)
			return
		}
		doc.Accounts = append(doc.Accounts, accountMetadataEntry{Provider: provider.CodeArts, SourceAccountID: a.ID, Label: a.Label, Region: groups.RegionCN, Groups: h.managedAccountGroups(a.ID, provider.CodeArts), ManualModels: append([]string{}, a.ManualModels...)})
	}
	writeJSON(w, 200, doc)
}

func validateMetadataDocument(doc accountMetadataDocument) ([]accountMetadataEntry, error) {
	if doc.Format != accountTransferFormat || doc.Version != 2 || doc.Mode != "metadata" || len(doc.Accounts) == 0 || len(doc.Accounts) > accountTransferLimit {
		return nil, &registryActionError{400, "invalid_metadata_document", false}
	}
	seen := map[string]bool{}
	for i, a := range doc.Accounts {
		if a.Provider != doc.Accounts[0].Provider {
			return nil, &registryActionError{400, "mixed_metadata_providers", false}
		}
		if a.Provider == provider.Raccoon {
			if a.ExportUID != "" {
				n, err := strconv.ParseInt(a.ExportUID, 10, 64)
				if err != nil || n <= 0 || strconv.FormatInt(n, 10) != a.ExportUID {
					return nil, &registryActionError{400, "invalid_metadata_account", false}
				}
			}
			p := rr.Scheduling{}
			if a.Scheduling != nil {
				weight := a.Scheduling.Weight
				item := raccoonImportItem{Reserve: a.Scheduling.ReserveCredits, Disabled: a.Scheduling.DisabledModels}
				if weight != 0 {
					item.Weight = &weight
				}
				var e error
				p, e = item.policy()
				if e != nil {
					return nil, &registryActionError{400, "invalid_raccoon_policy", false}
				}
			}
			doc.Accounts[i].Scheduling = &p
			if !rr.ValidID(a.SourceAccountID) || len(a.ManualModels) > 0 || len(a.Groups) == 0 {
				return nil, &registryActionError{400, "invalid_metadata_account", false}
			}
		} else if a.Provider != provider.CodeArts || a.Scheduling != nil || a.ExportUID != "" {
			return nil, &registryActionError{400, "workbuddy_use_v1_transfer", false}
		}
		if !validTransferUID(a.SourceAccountID) || seen[a.SourceAccountID] || (a.Region != "" && a.Region != groups.RegionCN) {
			return nil, &registryActionError{400, "invalid_metadata_account", false}
		}
		seen[a.SourceAccountID] = true
		if codeartsruntime.ValidatePatch(codeartsruntime.Patch{Label: &a.Label, Models: &a.ManualModels}) != nil || len(a.Groups) > 100 {
			return nil, &registryActionError{400, "invalid_metadata_account", false}
		}
	}
	return doc.Accounts, nil
}

func metadataSelection(req accountMetadataRequest) ([]accountMetadataEntry, error) {
	entries, err := validateMetadataDocument(req.Document)
	if err != nil {
		return nil, err
	}
	if req.Accounts == nil {
		return entries, nil
	}
	refs, err := normalizedRegistryRefs(req.Accounts, accountTransferLimit)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, ref := range refs {
		if ref.Provider != entries[0].Provider {
			return nil, &registryActionError{400, "workbuddy_use_v1_transfer", false}
		}
		want[ref.AccountID] = true
	}
	out := make([]accountMetadataEntry, 0, len(refs))
	for _, a := range entries {
		if want[a.SourceAccountID] {
			out = append(out, a)
			delete(want, a.SourceAccountID)
		}
	}
	if len(want) != 0 {
		return nil, &registryActionError{400, "unknown_metadata_selection", false}
	}
	return out, nil
}

func (h *Handler) metadataPreviewRows(ctx context.Context, entries []accountMetadataEntry) []accountMetadataReceipt {
	rows := make([]accountMetadataReceipt, 0, len(entries))
	for _, entry := range entries {
		row := accountMetadataReceipt{Provider: provider.CodeArts, SourceAccountID: entry.SourceAccountID, Label: entry.Label, Status: "ready", Enabled: false, RequiresAuthorization: true, Groups: append([]string{}, entry.Groups...), ManualModels: append([]string{}, entry.ManualModels...)}
		if entry.Provider == provider.Raccoon {
			row.Provider = provider.Raccoon
			if h.cfg.Raccoon == nil {
				row.Status = "failed"
				row.Code = "account_store_unavailable"
			} else if h.raccoonGroups(entry.Groups) != nil {
				row.Status = "failed"
				row.Code = "invalid_account_groups"
			} else if a, e := h.cfg.Raccoon.Get(ctx, entry.SourceAccountID); e == nil {
				if !a.Deleted && a.Version == 0 && slices.Equal(a.PendingGroups, entry.Groups) {
					row.Code = "resume_groups"
					rows = append(rows, row)
					continue
				}
				row.Status = "failed"
				row.Code = "account_exists"
			} else if rr.Failure(e).Status != 404 {
				row.Status = "failed"
				row.Code = "account_store_unavailable"
			}
		} else if h.cfg.CodeArts == nil {
			row.Status = "failed"
			row.Code = "account_store_unavailable"
		} else if h.validateCodeArtsGroups(entry.Groups) != nil {
			row.Status = "failed"
			row.Code = "invalid_codearts_groups"
		} else {
			existing, err := h.cfg.CodeArts.PreviewMetadata(ctx, entry.Label, entry.ManualModels, entry.SourceAccountID)
			if err != nil {
				row.Status = "failed"
				row.Code = registryError(err).code
			} else if existing.ID != "" {
				row.AccountID = existing.ID
				if err := h.ensureUnambiguousAccountID(ctx, existing.ID); err != nil {
					row.Status = "failed"
					row.Code = registryError(err).code
				}
			}
		}
		rows = append(rows, row)
	}
	return rows
}

func (h *Handler) accountMetadataPreview(w http.ResponseWriter, r *http.Request) {
	var req accountMetadataRequest
	if !decodeMetadataRequest(w, r, &req) {
		return
	}
	entries, err := metadataSelection(req)
	if err != nil {
		writeRegistryActionError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"version": 2, "mode": "metadata", "results": h.metadataPreviewRows(r.Context(), entries), "requires_authorization": true, "credentials_included": false})
}

func (h *Handler) accountMetadataImport(w http.ResponseWriter, r *http.Request) {
	var req accountMetadataRequest
	if !decodeMetadataRequest(w, r, &req) {
		return
	}
	entries, err := metadataSelection(req)
	if err != nil {
		writeRegistryActionError(w, err)
		return
	}
	rows := h.metadataPreviewRows(r.Context(), entries)
	stop := false
	for i, entry := range entries {
		if rows[i].Status == "failed" {
			continue
		}
		if stop || r.Context().Err() != nil {
			rows[i].Status = "skipped"
			rows[i].Code = "batch_stopped"
			stop = true
			continue
		}
		if entry.Provider == provider.Raccoon {
			h.accountAdminMu.Lock()
			id := entry.SourceAccountID
			var e error
			if rows[i].Code != "resume_groups" {
				e = h.cfg.Raccoon.StagePolicy(r.Context(), id, entry.Label, entry.ExportUID, *entry.Scheduling, entry.Groups)
			}
			if e == nil {
				rows[i].AccountID = id
				e = h.finishRaccoonGroups(r, id, entry.Groups)
			}
			h.accountAdminMu.Unlock()
			if e != nil {
				rows[i].Status = "failed"
				rows[i].Code = rr.Failure(e).Code
				stop = rr.Failure(e).Status >= 500
			} else {
				rows[i].Status = "success"
			}
			continue
		}
		// The source reference is untrusted provenance only. StageMetadata
		// allocates a new local ca_ ID and installs no authentication facts.
		h.accountAdminMu.Lock()
		account, err := h.cfg.CodeArts.StageMetadata(r.Context(), entry.Label, entry.ManualModels, entry.SourceAccountID)
		if err != nil {
			h.accountAdminMu.Unlock()
			rows[i].Status = "failed"
			rows[i].Code = registryError(err).code
			stop = true
			continue
		}
		rows[i].AccountID = account.ID
		if err := h.ensureUnambiguousAccountID(r.Context(), account.ID); err != nil {
			rows[i].Status = "failed"
			if errors.Is(err, errAmbiguousAccountID) {
				rows[i].Code = "ambiguous_account_id"
			} else {
				rows[i].Code = "account_state_unavailable"
			}
			stop = true
			h.accountAdminMu.Unlock()
			continue
		}
		if err := h.cfg.Groups.SetAccountGroups(account.ID, entry.Groups); err != nil {
			h.accountAdminMu.Unlock()
			rows[i].Status = "failed"
			rows[i].Code = "group_update_failed"
			stop = true
			continue
		}
		h.accountAdminMu.Unlock()
		rows[i].Status = "success"
	}
	writeJSON(w, 200, map[string]any{"version": 2, "mode": "metadata", "results": rows, "stop": stop, "requires_authorization": true, "credentials_included": false})
}
