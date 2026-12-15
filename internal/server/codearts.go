package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/provider"
	"workbuddy2api/internal/providers/codearts"
	"workbuddy2api/internal/upstream"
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

func providerAllowed(scope requestScope, id string) bool {
	if id == "" {
		id = provider.WorkBuddy
	}
	if scope.adminKey || scope.kind == "admin" && scope.keyID == "" || scope.kind == "playground" {
		return true
	}
	return provider.Allows(scope.providers, id)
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
	scope, err := h.currentProviderScope(r)
	if err != nil {
		return nil, err
	}
	if !providerAllowed(scope, provider.CodeArts) {
		return nil, codeartsruntime.ErrUnavailable
	}
	return h.allowSet(scope), nil
}

func (h *Handler) registerCodeArts() {
	h.mux.HandleFunc("GET /admin/providers/codearts", h.withFrontend(h.codeArtsStatus))
	h.mux.HandleFunc("POST /admin/providers/codearts/accounts/import/preview", h.withFrontend(func(w http.ResponseWriter, r *http.Request) { h.codeArtsAccountImport(w, r, false) }))
	h.mux.HandleFunc("POST /admin/providers/codearts/accounts/import", h.withFrontend(func(w http.ResponseWriter, r *http.Request) { h.codeArtsAccountImport(w, r, true) }))
	h.mux.HandleFunc("PUT /admin/providers/codearts/accounts/{id}", h.withFrontend(h.codeArtsAccount))
	h.mux.HandleFunc("DELETE /admin/providers/codearts/accounts/{id}", h.withFrontend(h.codeArtsAccount))
	h.mux.HandleFunc("POST /admin/providers/codearts/accounts/{id}/models/refresh", h.withFrontend(h.codeArtsRefreshModels))
}

// This explicit action reads the vendor's model directories. Ordinary status
// and /v1/models requests only read the persisted catalog.
func (h *Handler) codeArtsRefreshModels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.validAPIKey(r) && !h.playgroundSameOrigin(r) {
		writeJSON(w, 403, map[string]string{"error": "origin_rejected"})
		return
	}
	if h.cfg.CodeArts == nil {
		codeArtsAdminError(w, codeartsruntime.ErrUnavailable)
		return
	}
	// Accept an empty body or an empty JSON object, without silently accepting
	// credentials, model overrides or a second JSON document.
	if r.Body != nil {
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		var body map[string]json.RawMessage
		if err := decoder.Decode(&body); err != io.EOF {
			if err != nil || body == nil || len(body) != 0 {
				writeJSON(w, 400, map[string]string{"error": "invalid_model_refresh_request"})
				return
			}
			var trailing any
			if decoder.Decode(&trailing) != io.EOF {
				writeJSON(w, 400, map[string]string{"error": "invalid_model_refresh_request"})
				return
			}
		}
	}
	id := r.PathValue("id")
	if _, err := h.cfg.CodeArts.Get(r.Context(), id); err != nil {
		codeArtsAdminError(w, err)
		return
	}
	account, err := h.cfg.CodeArts.RefreshModels(r.Context(), id)
	if err != nil {
		codeArtsAdminError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "provider": provider.CodeArts, "account_id": id, "account": account})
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

func (h *Handler) codeArtsAccount(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.validAPIKey(r) && !h.playgroundSameOrigin(r) {
		writeJSON(w, 403, map[string]string{"error": "origin_rejected"})
		return
	}
	if h.cfg.CodeArts == nil {
		codeArtsAdminError(w, codeartsruntime.ErrUnavailable)
		return
	}
	id := r.PathValue("id")
	h.accountAdminMu.Lock()
	defer h.accountAdminMu.Unlock()
	if r.Method == http.MethodDelete {
		// A tombstone may still need secret cleanup after an earlier failure.
		// Do not require Get (which correctly hides deleted accounts). Also do
		// not erase memberships if a WorkBuddy account now owns this bare ID.
		if h.cfg.Pool != nil {
			account := h.cfg.Pool.AuthByUID(id)
			if h.cfg.Pool.SharedError() != nil {
				codeArtsAdminError(w, codeartsruntime.ErrAuthority)
				return
			}
			if account != nil {
				writeRegistryActionError(w, errAmbiguousAccountID)
				return
			}
		}
		if err := h.cfg.CodeArts.Delete(r.Context(), id); err != nil {
			codeArtsAdminError(w, err)
			return
		}
		if h.cfg.Groups != nil {
			if err := h.cfg.Groups.SetAccountGroups(id, []string{}); err != nil {
				codeArtsAdminError(w, codeartsruntime.ErrAuthority)
				return
			}
		}
		writeJSON(w, 200, map[string]any{"ok": true, "account_id": id})
		return
	}
	if _, err := h.cfg.CodeArts.Get(r.Context(), id); err != nil {
		codeArtsAdminError(w, err)
		return
	}
	var req struct {
		Enabled *bool     `json:"enabled"`
		Label   *string   `json:"label"`
		Models  *[]string `json:"models"`
		Groups  *[]string `json:"groups"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&req) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid_account_patch"})
		return
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		writeJSON(w, 400, map[string]string{"error": "invalid_account_patch"})
		return
	}
	if req.Groups != nil && req.Enabled != nil && *req.Enabled {
		writeJSON(w, 400, map[string]string{"error": "enable_in_separate_request"})
		return
	}
	if err := codeartsruntime.ValidatePatch(codeartsruntime.Patch{Enabled: req.Enabled, Label: req.Label, Models: req.Models}); err != nil {
		codeArtsAdminError(w, err)
		return
	}
	if req.Groups != nil {
		if err := h.ensureUnambiguousAccountID(r.Context(), id); err != nil {
			writeRegistryActionError(w, err)
			return
		}
		if h.cfg.Groups == nil {
			codeArtsAdminError(w, codeartsruntime.ErrAuthority)
			return
		}
		if err := h.validateCodeArtsGroups(*req.Groups); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid_codearts_groups"})
			return
		}
		// Reassignment is a separate, disable-first operation. This also means
		// a failure updating either authority cannot expose an active account.
		if err := h.cfg.CodeArts.SetEnabled(r.Context(), id, false); err != nil {
			codeArtsAdminError(w, err)
			return
		}
		if err := h.cfg.Groups.SetAccountGroups(id, *req.Groups); err != nil {
			codeArtsAdminError(w, codeartsruntime.ErrAuthority)
			return
		}
	}
	if req.Enabled != nil && *req.Enabled {
		if err := h.ensureUnambiguousAccountID(r.Context(), id); err != nil {
			writeRegistryActionError(w, err)
			return
		}
		if h.cfg.Groups == nil || h.cfg.Groups.CheckShared() != nil {
			codeArtsAdminError(w, codeartsruntime.ErrAuthority)
			return
		}
		memberships := h.cfg.Groups.SnapshotAccountGroups()[id]
		if len(memberships) == 0 || h.validateCodeArtsGroups(memberships) != nil {
			writeJSON(w, 400, map[string]string{"error": "codearts_group_required"})
			return
		}
	}
	err := h.cfg.CodeArts.Update(r.Context(), id, codeartsruntime.Patch{Enabled: req.Enabled, Label: req.Label, Models: req.Models})
	if err != nil {
		codeArtsAdminError(w, err)
		return
	}
	account, err := h.cfg.CodeArts.Get(r.Context(), id)
	if err != nil {
		codeArtsAdminError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "account_id": id, "account": account})
}

func (h *Handler) validateCodeArtsGroups(names []string) error {
	if h.cfg.Groups == nil || h.cfg.Groups.CheckShared() != nil {
		return codeartsruntime.ErrAuthority
	}
	existing := map[string]string{}
	for _, g := range h.cfg.Groups.ListDetailed() {
		existing[g.Name] = g.Region
	}
	for _, name := range names {
		region, ok := existing[name]
		if !ok || name == groups.DefaultGroup || !groups.RegionCompatible(region, groups.RegionCN) {
			return codeartsruntime.ErrModels
		}
	}
	return nil
}

func codeArtsFailure(err error) (int, string, string) {
	switch {
	case errors.Is(err, codeartsruntime.ErrEntitlements):
		return 409, "codearts_entitlements_verification_required", "CodeArts entitlement status or operation requires explicit verification"
	case errors.Is(err, codeartsruntime.ErrNotFound):
		return 404, "codearts_account_not_found", "CodeArts account not found"
	case errors.Is(err, codeartsruntime.ErrDuplicate):
		return 409, "codearts_duplicate_account", "CodeArts account is already registered"
	case errors.Is(err, codeartsruntime.ErrBusy):
		return 429, "codearts_busy", "CodeArts account is busy; retry later"
	case errors.Is(err, codeartsruntime.ErrModels):
		return 400, "codearts_model_not_permitted", "CodeArts model or request capability is not permitted"
	case errors.Is(err, codeartsruntime.ErrModelDiscovery):
		return 502, "codearts_model_discovery_unavailable", "CodeArts model catalog could not be refreshed; previous models are retained"
	case errors.Is(err, codeartsruntime.ErrLogin):
		return 400, "codearts_login_invalid", "CodeArts authorization session or callback is invalid; start a new authorization"
	case errors.Is(err, codeartsruntime.ErrRefreshUncertain):
		return 503, "codearts_refresh_uncertain", "CodeArts refresh requires recovery or reauthorization"
	case errors.Is(err, context.Canceled):
		return 499, "request_cancelled", "request cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return 504, "codearts_timeout", "CodeArts request timed out"
	case errors.Is(err, codeartsruntime.ErrAuthority), errors.Is(err, codeartsruntime.ErrCredential), errors.Is(err, codeartsruntime.ErrUnavailable), errors.Is(err, codeartsruntime.ErrClosed):
		return 503, "codearts_unavailable", "CodeArts runtime or secure credential is unavailable"
	}
	c := codearts.Classify(err)
	switch c.Code {
	case "codearts_model_not_multimodal":
		return 400, c.Code, "The selected CodeArts model does not support image input; choose a vision-capable model"
	case "codearts_invalid_image":
		return 400, c.Code, "CodeArts images require a valid HTTP(S) URL or PNG, JPEG, GIF or WebP Base64 data URL; file_id references are not supported"
	case "codearts_unsupported_content":
		return 400, c.Code, "CodeArts supports text, image inputs and native tools; audio, video and file inputs are not supported"
	}
	status := 502
	if c.Kind == codearts.KindInvalidRequest {
		status = 400
	}
	if c.Kind == codearts.KindTimeout {
		status = 504
	}
	if c.Kind == codearts.KindQueue || c.Kind == codearts.KindRateLimit {
		status = 429
	}
	code := "codearts_" + string(c.Kind)
	if c.Code != "" {
		code = c.Code
	}
	return status, code, "CodeArts upstream rejected or could not complete the request"
}

func codeArtsAdminError(w http.ResponseWriter, err error) {
	status, code, message := codeArtsFailure(err)
	writeJSON(w, status, map[string]any{"ok": false, "error": map[string]string{"code": code, "message": message}})
}

func (h *Handler) codeArtsChat(w http.ResponseWriter, r *http.Request, original []byte, doc map[string]any, model provider.Model) {
	stream, _ := doc["stream"].(bool)
	// Vendor pricing is deliberately unknown until a CodeArts-specific policy
	// is configured. No Tencent rate estimate or shadow balance is applied.
	st := newChatStatWithOptions(time.Now(), doc, stream, h.cfg.MetricsStore, h.cfg.RequestLogStore, CreditPolicy{}, false, r.URL.Path)
	st.completionStore = h.cfg.CompletionStore
	st.creditSource = "unknown"
	st.trafficResult, _ = r.Context().Value(trafficResultKey{}).(*trafficResult)
	defer st.done()
	defer captureChatStat(r.Context(), st)
	defer finishPlaygroundStat(r, st)
	fail := func(err error) {
		status, code, message := codeArtsFailure(err)
		st.status = status
		setRequestError(st, code, message)
		writeOpenAIError(w, status, code, message)
	}
	if h.cfg.CodeArts == nil {
		fail(codeartsruntime.ErrUnavailable)
		return
	}
	resolved, err := h.resolveSession(doc, r)
	if err != nil {
		st.status = 400
		setRequestError(st, "invalid_request", "invalid conversation identity")
		writeOpenAIError(w, 400, "invalid_request", "invalid conversation identity")
		return
	}
	r = withRequestSession(r, resolved)
	// Clone the complete transcript before optional user-authored prompt rules;
	// no WorkBuddy normalizer, model alias, or reasoning injection runs here.
	raw, err := json.Marshal(doc)
	if err != nil {
		fail(codeartsruntime.ErrModels)
		return
	}
	var outbound map[string]any
	if json.Unmarshal(raw, &outbound) != nil {
		fail(codeartsruntime.ErrModels)
		return
	}
	if h.cfg.PromptGuard != nil {
		if err = h.cfg.PromptGuard.ApplyIdentity(outbound, resolved.Identity, resolved.LegacyPrompt); err != nil {
			fail(codeartsruntime.ErrModels)
			return
		}
	}
	// Validate and normalize image parts before reserving an account or writing
	// conversation affinity. The protocol validates again before signing.
	messages, err := json.Marshal(outbound["messages"])
	if err != nil {
		fail(codeartsruntime.ErrModels)
		return
	}
	messages, err = codearts.NormalizeMessages(messages)
	if err != nil {
		fail(err)
		return
	}
	outbound["messages"] = json.RawMessage(messages)
	if err = codeartsruntime.ValidateChatRequest(outbound); err != nil {
		fail(err)
		return
	}
	normalized, _ := json.Marshal(outbound)
	captureNormalized(r.Context(), normalized)
	policy := upstream.StreamPolicy{Idle: 120 * time.Second}
	if h.cfg.Upstream != nil {
		policy = h.cfg.Upstream.RequestPolicy(stream)
	}
	var requestCtx context.Context
	var cancel context.CancelFunc
	if policy.Total > 0 {
		requestCtx, cancel = context.WithTimeout(r.Context(), policy.Total)
	} else {
		requestCtx, cancel = context.WithCancel(r.Context())
	}
	defer cancel()
	queueStarted := time.Now()
	currentAllow := func() (map[string]bool, error) { return h.codeArtsCurrentAllow(r) }
	lease, err := h.cfg.CodeArts.AcquireLease(requestCtx, model.Native, currentAllow, resolved.Identity.AccountKey(model.Public))
	st.queueWait = time.Since(queueStarted)
	if err != nil {
		fail(err)
		return
	}
	defer lease.Release(context.Background())
	st.uid, st.region = lease.Account.ID, "cn"
	attemptCtx := h.codeArtsTrafficContext(requestCtx, st, lease.Account.ID, lease.Account.Label)
	rc, err := lease.ChatStreamWithAdmission(attemptCtx, outbound, st.id, func() error {
		allow, err := currentAllow()
		if err != nil {
			return err
		}
		if allow != nil && !allow[lease.Account.ID] {
			return codeartsruntime.ErrUnavailable
		}
		return nil
	})
	st.upstreamAttempts = lease.AttemptCount()
	if err != nil {
		fail(err)
		return
	}
	rc = upstream.WrapStreamBody(rc, 0, policy.Idle, cancel)
	defer rc.Close()
	// The shared response converters consume the standard OpenAI SSE shape.
	// Only public model names are rewritten, without touching signed requests.
	reader := &codeArtsPublicReader{ReadCloser: rc, reader: bufio.NewReaderSize(rc, 32<<10), model: model.Public, onFailure: func(failure error) {
		_ = lease.ReportFailure(attemptCtx, failure)
	}}
	stats := newChatStatsReaderSince(reader, st.start)
	if stream {
		st.status = 200
		err = upstream.StreamWithOptionsAndID(w, stats, false, "")
	} else {
		var response map[string]any
		response, err = upstream.AggregateWithID(stats, "")
		if err == nil {
			st.status = 200
			response["model"] = model.Public
			writeJSON(w, 200, response)
		}
	}
	st.ttfb = stats.TTFB()
	st.inputTokens, st.toks, st.totalTokens, st.cacheRead, st.cacheWrite, st.toolCalls = stats.UsageStats()
	st.trafficCacheKnown = stats.CacheUsageKnown()
	if _, ok := stats.Tokens(); !ok {
		st.toks = -1
	}
	if id := stats.ResponseID(); id != "" {
		st.id = id
	}
	if err != nil {
		st.status = 502
		setRequestError(st, "codearts_stream_error", "CodeArts stream ended without a complete response")
		if !stream {
			writeOpenAIError(w, 502, "codearts_stream_error", "CodeArts stream ended without a complete response")
		}
		return
	}
	st.status = 200
}

// A bounded event reader preserves native tool/reasoning/usage events. There is
// no goroutine or retry after output, and Close always reaches the lease.
type codeArtsPublicReader struct {
	io.ReadCloser
	reader    *bufio.Reader
	pending   []byte
	model     string
	terminal  error
	onFailure func(error)
}

func (r *codeArtsPublicReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.pending) > 0 {
		n := copy(p, r.pending)
		r.pending = r.pending[n:]
		return n, nil
	}
	if r.terminal != nil {
		return 0, r.terminal
	}
	for {
		var data [][]byte
		total := 0
		for {
			var line []byte
			for {
				part, err := r.reader.ReadSlice('\n')
				total += len(part)
				if total > 1<<20 {
					r.terminal = errors.New("CodeArts stream frame too large")
					return 0, r.terminal
				}
				line = append(line, part...)
				if err == bufio.ErrBufferFull {
					continue
				}
				if err != nil {
					r.terminal = err
				}
				break
			}
			line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
			if bytes.HasPrefix(line, []byte("data:")) {
				data = append(data, bytes.TrimPrefix(line[5:], []byte(" ")))
			}
			if len(line) == 0 || r.terminal != nil {
				break
			}
		}
		if len(data) == 0 {
			if r.terminal != nil {
				return 0, r.terminal
			}
			continue
		}
		payload := bytes.TrimSpace(bytes.Join(data, []byte("\n")))
		var line []byte
		if bytes.Equal(payload, []byte("[DONE]")) {
			line = []byte("data: [DONE]\n\n")
		} else {
			var obj map[string]any
			if json.Unmarshal(payload, &obj) != nil || obj == nil {
				r.terminal = errors.New("CodeArts stream contains an invalid event")
				return 0, r.terminal
			}
			if failure := codearts.ParseStreamError(payload); failure != nil {
				_, code, message := codeArtsFailure(failure)
				obj = map[string]any{"error": map[string]string{"code": code, "message": message, "type": "upstream_error"}}
				if r.onFailure != nil {
					r.onFailure(failure)
				}
				r.terminal = io.EOF
			}
			if _, ok := obj["model"]; ok {
				obj["model"] = r.model
			}
			encoded, err := json.Marshal(obj)
			if err != nil {
				return 0, err
			}
			line = append(append([]byte("data: "), encoded...), '\n', '\n')
		}
		n := copy(p, line)
		r.pending = line[n:]
		return n, nil
	}
}
