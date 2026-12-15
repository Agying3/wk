package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/promptguard"
	"workbuddy2api/internal/provider"
	"workbuddy2api/internal/upstream"
)

var errCodeArtsPromptScopeChanged = errors.New("CodeArts diagnostic account scope changed")

func (h *Handler) codeArtsPromptSession(parent context.Context, item promptguard.Case, model string) promptguard.ProbeSession {
	started := time.Now()
	_, kind, group := h.promptAccountAllow(item)
	selection := promptguard.AccountSelection{ScopeKind: kind, Group: group, Reason: "codearts_fixed_account"}
	failed := func(reason string) promptguard.ProbeSession {
		selection.Reason = reason
		selection.WaitMS = time.Since(started).Milliseconds()
		return promptguard.ProbeSession{Selection: selection, Probe: func(context.Context, []promptguard.Message, bool) promptguard.ProbeResult {
			attempted := false
			return promptguard.ProbeResult{Outcome: "inconclusive", Reason: reason, RequestAttempted: &attempted}
		}}
	}
	if h.cfg.CodeArts == nil {
		return failed("upstream_unavailable")
	}
	scope := func() (map[string]bool, error) {
		if h.cfg.Groups != nil && h.cfg.Groups.CheckShared() != nil {
			return nil, codeartsruntime.ErrAuthority
		}
		allow, _, _ := h.promptAccountAllow(item)
		return allow, nil
	}
	allow, err := scope()
	if err != nil {
		return failed("account_pool_unavailable")
	}
	accounts, err := h.cfg.CodeArts.List(parent)
	if err != nil {
		return failed("account_pool_unavailable")
	}
	for _, a := range accounts {
		if allow == nil || allow[a.ID] {
			selection.ScopeCount++
		}
	}
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	lease, err := h.cfg.CodeArts.AcquireLease(ctx, model, scope, "")
	cancel()
	if err != nil {
		return failed("no_available_account")
	}
	selection.UID = lease.Account.ID
	selection.Nickname = lease.Account.Label
	selection.AvailableCount = 1
	selection.WaitMS = time.Since(started).Milliseconds()
	var once sync.Once
	close := func() { once.Do(func() { _ = lease.Release(context.Background()) }) }
	probe := func(ctx context.Context, messages []promptguard.Message, rewrite bool) (result promptguard.ProbeResult) {
		attempted := false
		defer func() { result.RequestAttempted = &attempted }()
		unknown := func(reason string) promptguard.ProbeResult {
			return promptguard.ProbeResult{Outcome: "inconclusive", Reason: reason}
		}
		current, err := scope()
		if err != nil {
			return unknown("account_pool_unavailable")
		}
		if current != nil && !current[lease.Account.ID] {
			return unknown("account_scope_changed")
		}
		if ctx.Err() != nil {
			return unknown("request_cancelled")
		}
		doc := probeDocument(provider.CodeArts+"/"+model, messages)
		if rewrite {
			raw, err := h.prepareDiagnosticBody(doc, item)
			if err != nil {
				return unknown("invalid_prompt")
			}
			if json.Unmarshal(raw, &doc) != nil {
				return unknown("invalid_prompt")
			}
		}
		requestCtx, stop := context.WithTimeout(upstream.DiagnosticContext(ctx), 45*time.Second)
		defer stop()
		before := lease.AttemptCount()
		rc, err := lease.ProbeStreamWithAdmission(requestCtx, doc, "", func() error {
			current, err := scope()
			if err != nil {
				return err
			}
			if current != nil && !current[lease.Account.ID] {
				return errCodeArtsPromptScopeChanged
			}
			return nil
		})
		attempted = lease.AttemptCount() > before
		if err != nil {
			if errors.Is(err, errCodeArtsPromptScopeChanged) {
				return unknown("account_scope_changed")
			}
			if errors.Is(err, codeartsruntime.ErrAuthority) {
				return unknown("account_pool_unavailable")
			}
			return unknown("codearts_upstream_inconclusive")
		}
		defer rc.Close()
		reader := &codeArtsPublicReader{ReadCloser: rc, reader: bufio.NewReaderSize(rc, 32<<10), model: provider.CodeArts + "/" + model, onFailure: func(err error) { _ = lease.ReportFailure(requestCtx, err) }}
		if _, err := upstream.AggregateWithID(reader, ""); err != nil {
			return unknown("codearts_upstream_inconclusive")
		}
		// No Huawei content-blocking business code is verified. Tencent's 11128
		// must never turn an unknown Huawei error into a blocked-prompt verdict.
		return promptguard.ProbeResult{Outcome: "pass", HTTP: 200}
	}
	return promptguard.ProbeSession{Selection: selection, Probe: probe, Close: close}
}
