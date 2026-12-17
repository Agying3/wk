package codeartsruntime

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"
	"unicode"

	"workbuddy2api/internal/providers/codearts"
)

// ModelDiscoveryState describes cached, read-only catalogs. Account.Models is
// the effective union; ordinary account/model reads never call the provider.
type ModelDiscoveryState struct {
	Status      string             `json:"status"`
	LastAttempt time.Time          `json:"last_attempt"`
	LastSuccess time.Time          `json:"last_success"`
	NextRefresh time.Time          `json:"next_refresh"`
	ErrorCode   string             `json:"error_code"`
	Sources     []ModelSourceState `json:"sources"`
}

type ModelSourceState struct {
	Source      string               `json:"source"`
	Models      []codearts.ModelInfo `json:"models"`
	LastAttempt time.Time            `json:"last_attempt"`
	LastSuccess time.Time            `json:"last_success"`
	NextRefresh time.Time            `json:"next_refresh"`
	ErrorCode   string               `json:"error_code"`
	Failures    int                  `json:"failures"`
}

type modelDiscoveryIntent struct {
	AttemptID        string    `json:"attempt_id"`
	Deadline         time.Time `json:"deadline"`
	Generation       uint64    `json:"generation"`
	CredentialRef    string    `json:"credential_ref"`
	CommittedAttempt string    `json:"committed_attempt"`
}
type modelFlightKey struct {
	id, ref, publication, mode string
	generation                 uint64
}

type modelFlight struct {
	done    chan struct{}
	account Account
	err     error
}
type modelDiscoverer interface {
	DiscoverModels(context.Context, codearts.Credential) (codearts.ModelCatalog, error)
}

var modelSources = []string{"agent-center", "builtin", "benefit"}

func knownModelSource(source string) bool {
	for _, item := range modelSources {
		if item == source {
			return true
		}
	}
	return false
}

func normalizeModelInfo(in []codearts.ModelInfo, source string) ([]codearts.ModelInfo, error) {
	if len(in) > 2000 {
		return nil, ErrModelDiscovery
	}
	byID := map[string]codearts.ModelInfo{}
	for _, model := range in {
		ids, err := normalizeModels([]string{model.ID})
		if err != nil || len(ids) != 1 || ids[0] != model.ID || len(model.Name) > 512 || strings.IndexFunc(model.Name, unicode.IsControl) >= 0 || model.ContextWindow < 0 || model.MaxTokens < 0 {
			return nil, ErrModelDiscovery
		}
		model.Benefit = source == "benefit" && model.Benefit
		byID[model.ID] = model
	}
	out := make([]codearts.ModelInfo, 0, len(byID))
	for _, model := range byID {
		out = append(out, model)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func mergeAccountModels(a *Account) {
	models := map[string]codearts.ModelInfo{}
	// Keep useful metadata from every source. A benefit catalog entry routes
	// this account through the benefit endpoint even when a normal source also
	// advertises the same model, matching the provider's account-specific map.
	for _, source := range modelSources {
		for _, cached := range a.ModelDiscovery.Sources {
			if cached.Source != source {
				continue
			}
			for _, model := range cached.Models {
				if current, exists := models[model.ID]; exists {
					models[model.ID] = codearts.MergeModelInfo(current, model)
				} else {
					models[model.ID] = codearts.CloneModelInfo(model)
				}
			}
		}
	}
	a.DiscoveredModels = make([]codearts.ModelInfo, 0, len(models))
	ids := map[string]bool{}
	for _, id := range a.ManualModels {
		ids[id] = true
	}
	for id, model := range models {
		ids[id] = true
		a.DiscoveredModels = append(a.DiscoveredModels, model)
	}
	sort.Slice(a.DiscoveredModels, func(i, j int) bool { return a.DiscoveredModels[i].ID < a.DiscoveredModels[j].ID })
	a.Models = make([]string, 0, len(ids))
	for id := range ids {
		a.Models = append(a.Models, id)
	}
	sort.Strings(a.Models)
}

func migrateModelState(a *accountRecord) error {
	if a.ManualModels == nil {
		a.ManualModels = append([]string{}, a.Models...)
	}
	manual, err := normalizeModels(a.ManualModels)
	if err != nil {
		return ErrAuthority
	}
	a.ManualModels = manual
	seen := map[string]bool{}
	if len(a.ModelDiscovery.Sources) > len(modelSources) {
		return ErrAuthority
	}
	for i := range a.ModelDiscovery.Sources {
		s := &a.ModelDiscovery.Sources[i]
		if !knownModelSource(s.Source) || seen[s.Source] || s.Failures < 0 || s.Failures > 1000000 {
			return ErrAuthority
		}
		seen[s.Source] = true
		s.Models, err = normalizeModelInfo(s.Models, s.Source)
		if err != nil {
			return ErrAuthority
		}
	}
	mergeAccountModels(&a.Account)
	return nil
}

// RefreshModels explicitly refreshes one account, including a disabled account.
// It does not enable it or consume a chat admission slot. Cancellation stops only
// this waiter; the tracked, bounded shared task still publishes its result.
func (r *Runtime) RefreshModels(ctx context.Context, id string) (Account, error) {
	// Manual work can outlive its HTTP waiter. Admit it before starting the
	// detached worker, which then only tracks its already accepted children.
	if r.opts.ModelRefreshAdmission != nil && r.opts.RunModelTask != nil {
		release, ok := r.opts.ModelRefreshAdmission()
		if !ok {
			return Account{}, ErrBusy
		}
		if release != nil {
			defer release()
		}
	}
	return r.refreshModels(ctx, id, "manual", false)
}

func (r *Runtime) refreshModels(ctx context.Context, id, mode string, admitted bool) (Account, error) {
	if err := ctx.Err(); err != nil {
		return Account{}, err
	}
	snapshot, err := r.view(ctx)
	if err != nil {
		return Account{}, err
	}
	a := snapshot.Accounts[id]
	if a == nil || a.DeletedAt != nil || handoffBlocks(a) {
		return Account{}, ErrNotFound
	}
	flightID := modelFlightKey{id: id, ref: a.CredentialRef, publication: a.CommittedAttempt, generation: a.Generation, mode: mode}
	r.mu.Lock()
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return Account{}, err
	}
	if r.closed && !admitted {
		r.mu.Unlock()
		return Account{}, ErrClosed
	}
	f := r.modelFlights[flightID]
	if f == nil {
		f = &modelFlight{done: make(chan struct{})}
		r.modelFlights[flightID] = f
		r.wg.Add(1)
		trackDone := r.opts.Track()
		go func() {
			defer r.end()
			defer trackDone()
			worker, cancel := context.WithTimeout(context.Background(), r.opts.ModelRefreshTimeout)
			defer cancel()
			run := func(task context.Context) error {
				result, err := r.runModelDiscovery(task, id, mode, a)
				f.account = result
				return err
			}
			if r.opts.RunModelTask != nil {
				f.err = r.opts.RunModelTask(worker, id, mode == "manual", run)
			} else {
				f.err = run(worker)
			}
			r.mu.Lock()
			delete(r.modelFlights, flightID)
			close(f.done)
			r.mu.Unlock()
		}()
	}
	r.mu.Unlock()
	select {
	case <-ctx.Done():
		return Account{}, ctx.Err()
	case <-f.done:
		return cloneAccount(f.account), f.err
	}
}

// RefreshDueModels is a single scheduling pass; the host owns periodic timing.
// A failed account does not prevent other due accounts from being refreshed.
func (r *Runtime) RefreshDueModels(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.start(); err != nil {
		return err
	}
	defer r.end()
	s, err := r.view(ctx)
	if err != nil {
		return err
	}
	ids := []string{}
	for id, a := range s.Accounts {
		if a.DeletedAt == nil && !handoffBlocks(a) && a.Enabled && !r.now().Before(a.ModelDiscovery.NextRefresh) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	limit := 1
	if r.opts.ModelWorkers != nil {
		limit = min(16, max(1, r.opts.ModelWorkers()))
	}
	// Bound outstanding submissions, including those waiting for other
	// providers. Each periodic task obtains admission before detaching.
	results := make(chan error, limit)
	var failures []error
	pending := 0
	collect := func() {
		if err := <-results; err != nil {
			failures = append(failures, err)
		}
		pending--
	}
	for _, id := range ids {
		if pending == limit {
			collect()
		}
		if ctx.Err() != nil {
			break
		}
		done := func() {}
		if r.opts.ModelRefreshAdmission != nil {
			var allowed bool
			done, allowed = r.opts.ModelRefreshAdmission()
			if !allowed {
				break
			}
			if done == nil {
				done = func() {}
			}
		}
		pending++
		go func(id string, release func()) {
			_, refreshErr := r.refreshModels(ctx, id, "periodic", true)
			release()
			results <- refreshErr
		}(id, done)
	}
	for pending > 0 {
		collect()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.Join(failures...)
}

func (r *Runtime) runModelDiscovery(ctx context.Context, id, mode string, queued *accountRecord) (Account, error) {
	attempt, err := randomID("models_")
	if err != nil {
		return Account{}, err
	}
	waited := false
	for {
		var snapshot *accountRecord
		var wait, skip bool
		err = r.update(ctx, func(s *runtimeState) error {
			a := s.Accounts[id]
			if a == nil || a.DeletedAt != nil || handoffBlocks(a) {
				return ErrNotFound
			}
			// A waiting request must not silently migrate across a login or a
			// credential replacement. A refresh owned by this task may still
			// publish its successor below under the original intent.
			if !samePublication(a, queued) {
				return ErrUnavailable
			}
			if mode == "periodic" && (!a.Enabled || r.now().Before(a.ModelDiscovery.NextRefresh)) {
				skip = true
				snapshot = a
				return nil
			}
			if a.ModelTask != nil && !modelTaskMatches(a, a.ModelTask) {
				// A normal credential refresh may replace the publication while
				// discovery is in flight. Its old task cannot block a fresh read.
				a.ModelTask = nil
				waited = false
			}
			if a.ModelTask != nil && r.now().Before(a.ModelTask.Deadline) {
				wait = true
				return nil
			}
			if waited && a.ModelTask == nil {
				skip = true
				snapshot = a
				return nil
			}
			a.ModelTask = &modelDiscoveryIntent{AttemptID: attempt, Deadline: r.now().Add(r.opts.ModelRefreshTimeout + 10*time.Second), Generation: a.Generation, CredentialRef: a.CredentialRef, CommittedAttempt: a.CommittedAttempt}
			a.ModelDiscovery.LastAttempt = r.now()
			a.ModelDiscovery.Status = "refreshing"
			snapshot = a
			return nil
		})
		if err != nil {
			return Account{}, err
		}
		if skip {
			if snapshot.ModelDiscovery.Status == "failed" {
				return cloneAccount(snapshot.Account), ErrModelDiscovery
			}
			return cloneAccount(snapshot.Account), nil
		}
		if wait {
			waited = true
			select {
			case <-ctx.Done():
				return Account{}, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		break
	}
	cred, publication, err := r.credentialsSnapshotMode(ctx, id, mode != "periodic")
	if err != nil {
		return r.finishModelDiscovery(id, attempt, nil, codearts.ModelCatalog{}, err)
	}
	p, err := r.protocol(ctx, id, "models")
	if err != nil {
		return r.finishModelDiscovery(id, attempt, publication, codearts.ModelCatalog{}, err)
	}
	discoverer, ok := p.(modelDiscoverer)
	if !ok {
		return r.finishModelDiscovery(id, attempt, publication, codearts.ModelCatalog{}, ErrModelDiscovery)
	}
	// Bind the reserved task to the actual post-refresh credential publication.
	err = r.update(ctx, func(s *runtimeState) error {
		a := s.Accounts[id]
		if !samePublication(a, publication) || handoffBlocks(a) || a.ModelTask == nil || a.ModelTask.AttemptID != attempt {
			return ErrUnavailable
		}
		if mode == "periodic" && !a.Enabled {
			return ErrUnavailable
		}
		a.ModelTask.Generation = publication.Generation
		a.ModelTask.CredentialRef = publication.CredentialRef
		a.ModelTask.CommittedAttempt = publication.CommittedAttempt
		return nil
	})
	if err != nil {
		return r.finishModelDiscovery(id, attempt, publication, codearts.ModelCatalog{}, err)
	}
	ctx = codearts.WithModelRequestCheck(ctx, func(request context.Context) error {
		// Directory sources pace independently. A deletion, replacement or
		// policy change during that wait must stop the old signed request too,
		// rather than only rejecting its eventual publication.
		current, err := r.view(request)
		if err != nil {
			return err
		}
		a := current.Accounts[id]
		if !samePublication(a, publication) || handoffBlocks(a) || a.ModelTask == nil ||
			a.ModelTask.AttemptID != attempt || !modelTaskMatches(a, a.ModelTask) ||
			!r.now().Before(a.ModelTask.Deadline) || mode == "periodic" && !a.Enabled {
			return ErrUnavailable
		}
		return request.Err()
	})
	catalog, err := discoverer.DiscoverModels(ctx, cred)
	return r.finishModelDiscovery(id, attempt, publication, catalog, err)
}

func safeDiscoveryCode(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, ErrCredential) || errors.Is(err, ErrRefreshUncertain) {
		return "credential_unavailable"
	}
	class := codearts.Classify(err)
	if class.Kind == codearts.KindTimeout {
		return "timeout"
	}
	if class.Kind == codearts.KindCanceled {
		return "canceled"
	}
	if class.Kind == codearts.KindDPoPBinding {
		return "dpop_binding"
	}
	return "discovery_failed"
}

func safeSourceCode(raw string) string {
	switch raw {
	case "invalid_request", "oauth_session_invalid", "identity_unverified", "transport", "protocol", "preflight_timeout", "canceled", "auth_expired", "reauthenticate", "dpop_binding", "signature", "queue", "rate_limit", "model_permission", "daily_quota", "insufficient_funds", "forbidden", "upstream", "duplicate_source", "invalid_catalog":
		return raw
	case "invalid_grant", "invalid_client", "InvalidDPoPHeader", "ExpiredRefreshToken", "SignatureDoesNotMatch":
		return raw
	}
	parts := strings.Split(raw, ".")
	if len(parts) == 2 && (parts[0] == "TM" || parts[0] == "APIG" || strings.EqualFold(parts[0], "InferHub")) && len(parts[1]) >= 3 && len(parts[1]) <= 16 {
		for _, c := range parts[1] {
			if c < '0' || c > '9' {
				return "source_failed"
			}
		}
		return raw
	}
	return "source_failed"
}

func (r *Runtime) discoveryBackoff(failures int) time.Duration {
	delay := time.Minute
	for i := 1; i < failures && delay < 15*time.Minute; i++ {
		delay *= 2
	}
	if delay > 15*time.Minute {
		delay = 15 * time.Minute
	}
	if delay > r.opts.ModelRefreshInterval {
		delay = r.opts.ModelRefreshInterval
	}
	return delay
}

func modelTaskMatches(a *accountRecord, task *modelDiscoveryIntent) bool {
	return a.Generation == task.Generation && a.CredentialRef == task.CredentialRef && a.CommittedAttempt == task.CommittedAttempt
}

func (r *Runtime) finishModelDiscovery(id, attempt string, publication *accountRecord, catalog codearts.ModelCatalog, discoveryErr error) (Account, error) {
	commit, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	results := map[string]codearts.ModelSourceResult{}
	for _, source := range catalog.Sources {
		if !knownModelSource(source.Source) {
			continue
		}
		if _, duplicate := results[source.Source]; duplicate {
			source.Success = false
			source.ErrorCode = "duplicate_source"
		}
		if source.Success {
			models, err := normalizeModelInfo(source.Models, source.Source)
			if err != nil {
				source.Success = false
				source.ErrorCode = "invalid_catalog"
			} else {
				source.Models = models
			}
		}
		results[source.Source] = source
	}
	var account Account
	var successes int
	var fenced bool
	err := r.update(commit, func(s *runtimeState) error {
		a := s.Accounts[id]
		if a == nil || a.DeletedAt != nil || a.ModelTask == nil || a.ModelTask.AttemptID != attempt {
			return ErrUnavailable
		}
		intent := a.ModelTask
		if publication != nil && !samePublication(a, publication) || publication == nil && !modelTaskMatches(a, intent) {
			a.ModelTask = nil
			a.ModelDiscovery.Status = "failed"
			a.ModelDiscovery.ErrorCode = "publication_changed"
			a.ModelDiscovery.NextRefresh = time.Time{}
			account = cloneAccount(a.Account)
			fenced = true
			// Commit the cleanup before returning a fenced result to the waiter.
			return nil
		}
		now := r.now()
		previous := map[string]ModelSourceState{}
		for _, source := range a.ModelDiscovery.Sources {
			previous[source.Source] = source
		}
		sources := make([]ModelSourceState, 0, len(modelSources))
		next := now.Add(r.opts.ModelRefreshInterval)
		for _, name := range modelSources {
			cached := previous[name]
			cached.Source = name
			cached.LastAttempt = now
			result, present := results[name]
			if present && result.Success {
				cached.Models = result.Models
				cached.LastSuccess = now
				cached.ErrorCode = ""
				cached.Failures = 0
				cached.NextRefresh = now.Add(r.opts.ModelRefreshInterval)
				successes++
			} else {
				cached.Failures++
				if cached.Failures > 1000000 {
					cached.Failures = 1000000
				}
				cached.ErrorCode = "missing_source"
				if present {
					cached.ErrorCode = safeSourceCode(result.ErrorCode)
				} else if discoveryErr != nil {
					cached.ErrorCode = safeDiscoveryCode(discoveryErr)
				}
				cached.NextRefresh = now.Add(r.discoveryBackoff(cached.Failures))
			}
			if cached.Models == nil {
				cached.Models = []codearts.ModelInfo{}
			}
			if cached.NextRefresh.Before(next) {
				next = cached.NextRefresh
			}
			sources = append(sources, cached)
		}
		a.ModelDiscovery.Sources = sources
		a.ModelDiscovery.NextRefresh = next
		a.ModelDiscovery.ErrorCode = ""
		if successes == len(modelSources) {
			a.ModelDiscovery.Status = "ready"
		} else if successes > 0 {
			a.ModelDiscovery.Status = "partial"
			a.ModelDiscovery.ErrorCode = "partial_failure"
		} else {
			a.ModelDiscovery.Status = "failed"
			a.ModelDiscovery.ErrorCode = safeDiscoveryCode(discoveryErr)
		}
		if successes > 0 {
			a.ModelDiscovery.LastSuccess = now
		}
		mergeAccountModels(&a.Account)
		a.ModelTask = nil
		account = cloneAccount(a.Account)
		return nil
	})
	if err != nil {
		return Account{}, err
	}
	if fenced {
		return account, ErrUnavailable
	}
	if successes == 0 {
		return account, ErrModelDiscovery
	}
	return account, nil
}

func accountModelBenefit(a Account, id string) bool {
	for _, model := range a.DiscoveredModels {
		if model.ID == id {
			return model.Benefit
		}
	}
	return false
}
