package codeartsruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/providers/codearts"
)

func (r *Runtime) PickLease(ctx context.Context, model string, allow map[string]bool) (*Lease, error) {
	return r.PickLeaseWithAffinity(ctx, model, allow, "")
}

// PickLeaseWithAffinity never moves an existing affinity to another account
// merely because its original account is busy or unavailable. Caller-supplied
// keys are hashed before persistence so conversation text cannot enter metadata.
func (r *Runtime) PickLeaseWithAffinity(ctx context.Context, model string, allow map[string]bool, affinityKey string) (*Lease, error) {
	return r.pickLease(ctx, model, allow, affinityKey, "")
}

func (r *Runtime) pickLease(ctx context.Context, model string, allow map[string]bool, affinityKey, waiter string) (*Lease, error) {
	if e := r.start(); e != nil {
		return nil, e
	}
	success := false
	defer func() {
		if !success {
			r.end()
		}
	}()
	model = strings.TrimPrefix(model, "codearts/")
	if _, e := normalizeModels([]string{model}); e != nil {
		return nil, e
	}
	if len(affinityKey) > 4096 {
		return nil, ErrUnavailable
	}
	affinity := ""
	if affinityKey != "" {
		hash := sha256.Sum256([]byte("codearts/v1/" + affinityKey))
		affinity = hex.EncodeToString(hash[:])
	}
	id, e := randomID("lease_")
	if e != nil {
		return nil, e
	}
	var selected Account
	e = r.update(ctx, func(s *runtimeState) error {
		if waiter != "" && !r.queueTurn(s, waiter) {
			return ErrBusy
		}
		now := r.now()
		counts := map[string]int{}
		for key, l := range s.Leases {
			if !now.Before(l.ExpiresAt) {
				delete(s.Leases, key)
			} else {
				counts[l.AccountID]++
			}
		}
		for key, a := range s.Affinities {
			if !now.Before(a.ExpiresAt) {
				delete(s.Affinities, key)
			}
		}
		// A brief preference preserves capacity for recently active sessions.
		// It never occupies a lease or rejects an otherwise admissible request.
		reserved := map[string]int{}
		for _, binding := range s.Affinities {
			if now.Before(binding.SoftUntil) {
				reserved[binding.AccountID]++
			}
		}
		eligible := func(a *accountRecord) bool {
			return a != nil && a.DeletedAt == nil && !handoffBlocks(a) && a.Enabled && (a.State == "ready" || a.State == "refreshing" || a.State == "refresh_uncertain") && (allow == nil || allow[a.ID]) && hasModel(a.Account, model) && !a.ModelBlocked[model] && !now.Before(a.NextAllowed)
		}
		var chosen *accountRecord
		if a, ok := s.Affinities[affinity]; affinity != "" && ok {
			chosen = s.Accounts[a.AccountID]
			if !eligible(chosen) {
				return ErrUnavailable
			}
			if counts[chosen.ID] >= r.opts.MaxConcurrency {
				return ErrBusy
			}
		} else {
			ids := []string{}
			for id, a := range s.Accounts {
				if eligible(a) {
					ids = append(ids, id)
				}
			}
			sort.Strings(ids)
			for _, id := range ids {
				a := s.Accounts[id]
				if counts[id] >= r.opts.MaxConcurrency {
					continue
				}
				if chosen == nil || counts[id] < counts[chosen.ID] || counts[id] == counts[chosen.ID] && reserved[id] < reserved[chosen.ID] {
					chosen = a
				}
			}
			if chosen == nil {
				if len(ids) > 0 {
					return ErrBusy
				}
				return ErrUnavailable
			}
		}
		if len(s.Leases) >= 10000 || affinity != "" && len(s.Affinities) >= 100000 {
			return ErrBusy
		}
		selected = cloneAccount(chosen.Account)
		if waiter != "" {
			delete(s.Waiters, waiter)
		}
		s.Leases[id] = leaseRecord{ID: id, AccountID: chosen.ID, Model: model, Generation: chosen.Generation, ExpiresAt: now.Add(r.opts.LeaseTTL)}
		if affinity != "" {
			binding := affinityRecord{AccountID: chosen.ID, ExpiresAt: now.Add(24 * time.Hour)}
			prior := s.Affinities[affinity]
			if now.Before(prior.SoftUntil) || reserved[chosen.ID] < r.opts.SoftReserveLimit {
				binding.SoftUntil = now.Add(r.opts.SoftReserveTTL)
			}
			s.Affinities[affinity] = binding
		}
		return nil
	})
	if e != nil {
		if selected.ID != "" && e == ErrAuthority {
			return nil, &accountpolicy.LeaseAdmissionError{Cause: e}
		}
		return nil, e
	}
	l := &Lease{Account: selected, ID: id, Model: model, ConversationID: affinity, runtime: r, stop: make(chan struct{}), done: make(chan struct{})}
	success = true
	go l.heartbeat()
	return l, nil
}

// heartbeat keeps admission occupied for the complete HTTP/SSE lifetime. A
// failed renewal closes the transport rather than continuing after lease loss.
func (l *Lease) heartbeat() {
	defer l.runtime.end()
	defer func() {
		// Lease lifetime includes durable release, not just stopping its ticker.
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := l.runtime.update(cleanup, func(s *runtimeState) error {
			if rec, ok := s.Leases[l.ID]; ok && rec.AccountID == l.Account.ID {
				delete(s.Leases, l.ID)
			}
			return nil
		})
		l.mu.Lock()
		l.releaseErr = err
		l.mu.Unlock()
		close(l.done)
	}()
	ticker := time.NewTicker(l.runtime.opts.LeaseTTL / 3)
	defer ticker.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), l.runtime.opts.LeaseTTL/4)
			e := l.renew(ctx)
			cancel()
			if e != nil {
				return
			}
		}
	}
}

func (l *Lease) renew(ctx context.Context) error {
	err := l.runtime.update(ctx, func(s *runtimeState) error {
		rec, ok := s.Leases[l.ID]
		if !ok || rec.AccountID != l.Account.ID || !l.runtime.now().Before(rec.ExpiresAt) {
			return ErrUnavailable
		}
		rec.ExpiresAt = l.runtime.now().Add(l.runtime.opts.LeaseTTL)
		s.Leases[l.ID] = rec
		return nil
	})
	if err != nil {
		l.mu.Lock()
		l.lost = true
		if l.cancel != nil {
			l.cancel()
		}
		stream := l.stream
		l.mu.Unlock()
		if stream != nil {
			_ = stream.Close()
		}
		l.once.Do(func() { close(l.stop) })
	}
	return err
}

func (l *Lease) Release(ctx context.Context) error {
	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		<-l.done
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.releaseErr
	}
	l.released = true
	if l.cancel != nil {
		l.cancel()
	}
	stream := l.stream
	l.mu.Unlock()
	if stream != nil {
		_ = stream.Close()
	}
	l.once.Do(func() { close(l.stop) })
	<-l.done
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.releaseErr
}

func (l *Lease) ChatStream(ctx context.Context, body map[string]any, traceID string) (io.ReadCloser, error) {
	return l.ChatStreamWithAdmission(ctx, body, traceID, nil)
}

// ChatStreamWithAdmission checks the caller's current authorization immediately
// before every protocol send, including a permitted same-account retry.
func (l *Lease) ChatStreamWithAdmission(ctx context.Context, body map[string]any, traceID string, admission func() error) (io.ReadCloser, error) {
	return l.chatStream(ctx, body, traceID, false, admission)
}

// ProbeStream retains the job's reserved slot between bounded diagnostic steps.
// Closing each stream permits the next step; Release ends the complete job.
func (l *Lease) ProbeStream(ctx context.Context, body map[string]any, traceID string) (io.ReadCloser, error) {
	return l.ProbeStreamWithAdmission(ctx, body, traceID, nil)
}

// ProbeStreamWithAdmission also checks the diagnostic's current scope after
// credential and protocol setup, immediately before the reserved account sends.
func (l *Lease) ProbeStreamWithAdmission(ctx context.Context, body map[string]any, traceID string, admission func() error) (io.ReadCloser, error) {
	return l.chatStream(ctx, body, traceID, true, admission)
}

func (l *Lease) chatStream(ctx context.Context, body map[string]any, traceID string, retain bool, admission func() error) (io.ReadCloser, error) {
	if err := l.runtime.start(); err != nil {
		return nil, err
	}
	defer l.runtime.end()
	l.mu.Lock()
	if l.released || l.lost || l.streaming {
		l.mu.Unlock()
		return nil, ErrUnavailable
	}
	l.streaming = true
	streamCtx, cancel := context.WithCancel(ctx)
	l.cancel = cancel
	l.mu.Unlock()
	fail := func(e error) (io.ReadCloser, error) {
		cancel()
		if retain {
			l.mu.Lock()
			l.streaming = false
			l.mu.Unlock()
		}
		return nil, e
	}
	if body == nil {
		return fail(ErrModels)
	}
	if e := ValidateChatRequest(body); e != nil {
		return fail(e)
	}
	messages, e := json.Marshal(body["messages"])
	if e != nil || bytes.Equal(bytes.TrimSpace(messages), []byte("[]")) {
		return fail(ErrModels)
	}
	messages, e = codearts.NormalizeMessages(messages)
	if e != nil {
		return fail(e)
	}
	req := codearts.ChatRequest{Model: l.Model, Messages: messages, TraceID: traceID, ChatID: l.ConversationID, SessionID: l.ConversationID, Options: map[string]json.RawMessage{}}
	if raw, ok := body["tools"]; ok {
		req.Tools, e = json.Marshal(raw)
		if e != nil {
			return fail(ErrModels)
		}
	}
	if raw, ok := body["tool_choice"]; ok {
		req.ToolChoice, e = json.Marshal(raw)
		if e != nil {
			return fail(ErrModels)
		}
	}
	for key, value := range body {
		switch key {
		case "model", "messages", "tools", "tool_choice", "stream", "stream_options", "metadata", "user", "conversation", "conversation_id", "session_id", "prompt_cache_key":
			continue
		case "n":
			if n, ok := value.(float64); ok && n == 1 {
				continue
			}
			if n, ok := value.(int); ok && n == 1 {
				continue
			}
			return fail(ErrModels)
		case "max_completion_tokens":
			if _, exists := body["max_tokens"]; exists {
				continue
			}
			key = "max_tokens"
		}
		encoded, e := json.Marshal(value)
		if e != nil {
			return fail(ErrModels)
		}
		req.Options[key] = encoded
	}
	checkAdmission := func() error {
		if err := streamCtx.Err(); err != nil {
			return err
		}
		if admission != nil {
			return admission()
		}
		return nil
	}
	// Factory setup and OS reads can block while another process reauthorizes.
	// Recheck the loaded publication immediately before each protocol send, and
	// reacquire on change. No authority lock spans the HTTP/SSE operation.
	send := func() (io.ReadCloser, codearts.Credential, error) {
		for {
			if err := checkAdmission(); err != nil {
				return nil, codearts.Credential{}, err
			}
			cred, publication, err := l.runtime.credentialsSnapshot(streamCtx, l.Account.ID)
			if err != nil {
				return nil, cred, err
			}
			p, err := l.runtime.protocol(streamCtx, l.Account.ID, "chat")
			if err != nil {
				return nil, cred, err
			}
			s, err := l.runtime.view(streamCtx)
			if err != nil {
				return nil, cred, err
			}
			a := s.Accounts[l.Account.ID]
			rec, ok := s.Leases[l.ID]
			if a == nil || a.DeletedAt != nil || handoffBlocks(a) || !a.Enabled || !hasModel(a.Account, l.Model) || a.ModelBlocked[l.Model] || !ok || !l.runtime.now().Before(rec.ExpiresAt) {
				return nil, cred, ErrUnavailable
			}
			if !samePublication(a, publication) || a.Refresh == nil && a.RefreshRequired == a.Generation {
				continue
			}
			if err := checkAdmission(); err != nil {
				return nil, cred, err
			}
			req.Benefit = accountModelBenefit(a.Account, l.Model)
			l.mu.Lock()
			l.publication = publication
			l.attempts++
			l.mu.Unlock()
			finishAttempt := observeChatAttempt(streamCtx)
			stream, err := p.ChatStream(streamCtx, cred, req)
			finishAttempt(err)
			return stream, cred, err
		}
	}
	stream, cred, e := send()
	// Only an explicit HTTP authentication rejection permits one same-account
	// refresh/re-sign. A 200/SSE error or an unknown execution result never does.
	if !retain && e != nil && safeCredentialRetry(e) {
		if err := checkAdmission(); err != nil {
			return fail(err)
		}
		if requestErr := l.runtime.requestRefresh(streamCtx, l.Account.ID, cred); requestErr != nil {
			return fail(requestErr)
		}
		stream, _, e = send()
	} else if !retain && e != nil && safeAdmissionRetry(e) {
		// Only an explicit pre-execution queue rejection is replayable. A
		// transport failure, generic 429 or 200/SSE error is never sufficient.
		if reportErr := l.ReportFailure(streamCtx, e); reportErr != nil {
			return fail(reportErr)
		}
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-streamCtx.Done():
			timer.Stop()
			return fail(streamCtx.Err())
		case <-timer.C:
		}
		stream, _, e = send()
	}
	if e != nil {
		if reportErr := l.ReportFailure(streamCtx, e); reportErr != nil {
			return fail(reportErr)
		}
		return fail(e)
	}
	if stream == nil {
		return fail(ErrUnavailable)
	}
	l.mu.Lock()
	if l.released || l.lost {
		l.mu.Unlock()
		_ = stream.Close()
		return fail(ErrUnavailable)
	}
	l.stream = stream
	l.mu.Unlock()
	if retain {
		return &probeStream{ReadCloser: stream, lease: l, cancel: cancel}, nil
	}
	return &leasedStream{ReadCloser: stream, lease: l}, nil
}

// AttemptCount counts admitted protocol chat sends, including only the
// explicitly permitted same-account retries. Local admission errors count zero.
func (l *Lease) AttemptCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.attempts
}

func safeAdmissionRetry(err error) bool {
	c := codearts.Classify(err)
	return c.Kind == codearts.KindQueue && c.Code == "TM.00001041" && c.HTTPStatus >= 400 && c.HTTPStatus < 500 && !c.UnknownResult
}

func safeCredentialRetry(err error) bool {
	c := codearts.Classify(err)
	return c.Kind == codearts.KindAuthExpired && c.Action == codearts.ActionRefresh &&
		(c.HTTPStatus == 401 || c.HTTPStatus == 403) && !c.UnknownResult
}

type probeStream struct {
	io.ReadCloser
	lease  *Lease
	cancel context.CancelFunc
	once   sync.Once
}

func (s *probeStream) Close() error {
	err := s.ReadCloser.Close()
	s.once.Do(func() {
		s.cancel()
		s.lease.mu.Lock()
		s.lease.streaming = false
		s.lease.stream = nil
		s.lease.mu.Unlock()
	})
	return err
}

type leasedStream struct {
	io.ReadCloser
	lease *Lease
	once  sync.Once
}

func (s *leasedStream) Close() error {
	e := s.ReadCloser.Close()
	s.once.Do(func() { _ = s.lease.Release(context.Background()) })
	return e
}
func (s *leasedStream) Read(p []byte) (int, error) {
	n, e := s.ReadCloser.Read(p)
	if e != nil {
		s.once.Do(func() { _ = s.lease.Release(context.Background()) })
	}
	return n, e
}
