package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"time"
	"workbuddy2api/internal/accountpolicy"
	"workbuddy2api/internal/lifecycle"
	"workbuddy2api/internal/provider"
	rc "workbuddy2api/internal/providers/raccoon"
	rr "workbuddy2api/internal/raccoonruntime"
	"workbuddy2api/internal/traffic"
	"workbuddy2api/internal/upstream"
)

func (h *Handler) raccoonChat(w http.ResponseWriter, r *http.Request, doc map[string]any, ref provider.Model) {
	stream, _ := doc["stream"].(bool)
	st := newChatStatWithOptions(time.Now(), doc, stream, h.cfg.MetricsStore, h.cfg.RequestLogStore, CreditPolicy{}, false, r.URL.Path)
	st.completionStore = h.cfg.CompletionStore
	st.creditSource = "unknown"
	st.trafficResult, _ = r.Context().Value(trafficResultKey{}).(*trafficResult)
	defer st.done()
	defer captureChatStat(r.Context(), st)
	defer finishPlaygroundStat(r, st)
	var failure *rc.Failure
	fail := func(err error) {
		failure = rr.Failure(err)
		st.status = failure.Status
		setRequestError(st, failure.Code, failure.Code)
		writeOpenAIError(w, st.status, failure.Code, failure.Code)
	}
	rt := h.cfg.Raccoon
	if rt == nil {
		fail(rc.Fail(503, "raccoon_unavailable"))
		return
	}
	if msgs, ok := doc["messages"].([]any); !ok || len(msgs) == 0 {
		fail(rc.Fail(400, "invalid_messages"))
		return
	}
	normalized, err := upstream.NormalizeChatTools(doc["messages"].([]any))
	if err != nil {
		fail(rc.Fail(400, "invalid_tool_history"))
		return
	}
	doc["messages"] = normalized
	resolved, err := h.resolveSession(doc, r)
	if err != nil {
		fail(rc.Fail(400, "invalid_session"))
		return
	}
	r = withRequestSession(r, resolved)
	if h.cfg.PromptGuard != nil {
		if e := h.cfg.PromptGuard.ApplyIdentity(doc, resolved.Identity, resolved.LegacyPrompt); e != nil {
			fail(rc.Fail(400, "invalid_request"))
			return
		}
	}
	raw, _ := json.Marshal(doc)
	captureNormalized(r.Context(), raw)
	policy := upstream.StreamPolicy{Idle: 120 * time.Second}
	if h.cfg.Upstream != nil {
		policy = h.cfg.Upstream.RequestPolicy(stream)
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if policy.Total > 0 {
		var deadline context.CancelFunc
		ctx, deadline = context.WithTimeout(ctx, policy.Total)
		defer deadline()
	}
	// Both vendors recheck the same authenticated principal and latest grants.
	current := func() (map[string]bool, error) {
		scope, e := h.currentProviderScope(r)
		if e != nil || !providerAllowed(scope, provider.Raccoon) {
			return nil, rc.Fail(403, "provider_not_allowed")
		}
		return h.raccoonAllow(scope), nil
	}
	key := resolved.Identity.AccountKey(ref.Public)
	route := rr.Route{Router: h.cacheRouter, Tried: map[string]bool{}, Recheck: current}
	route.DisableBinding = resolved.Identity.Source == "prefix" && (h.cacheRouter == nil || h.cacheRouter.Config().Shadow)
	if h.cacheRouter != nil {
		route.Tenant = h.cacheRouter.Hash(routeNamespace(r))
		route.Trace = h.cacheRouter.Build(routeNamespace(r), ref.Public, doc)
		route.Wait = h.cacheRouter.Config().WaitTimeout
	}
	var lease *rr.Lease
	var body io.ReadCloser
	var sent time.Time
	var last error
	var aborted bool
	for {
		allowed, e := current()
		if e != nil {
			fail(e)
			return
		}
		started := time.Now()
		lease, e = rt.AcquireRoute(ctx, ref.Native, key, allowed, route)
		waited := time.Since(started)
		st.queueWait += waited
		route.Wait -= waited
		if e != nil {
			if errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded) {
				fail(rc.Fail(503, "queue_canceled"))
				return
			}
			if last != nil && rr.Failure(e).Code == "no_healthy_account" {
				e = last
			}
			fail(e)
			return
		}
		a := lease.Account
		attempt, stop := context.WithCancel(ctx)
		go lease.Keep(attempt, stop)
		st.uid, st.region = provider.GroupKey(provider.Raccoon, a.ID), "cn"
		if h.cfg.Traffic != nil {
			attempt = h.beginTrafficAttempt(attempt, st, st.uid, a.Label, time.Now())
		}
		client, e := rt.Client(attempt, &a, "chat")
		localFailure := e != nil
		if e == nil {
			allowed, e = current()
			if e != nil || allowed != nil && !allowed[a.ID] {
				stop()
				_ = lease.Finish(nil, true)
				fail(rc.Fail(403, "provider_not_allowed"))
				return
			}
			latest, check := rt.Get(attempt, a.ID)
			if check != nil || latest.Ref != a.Ref || latest.Reason(ref.Native) != "" {
				stop()
				_ = lease.Finish(nil, true)
				fail(rc.Fail(503, "account_unavailable"))
				return
			}
			st.upstreamAttempts++
			sent = time.Now()
			body, e = client.Chat(attempt, doc, ref.Native)
		}
		if e == nil {
			defer stop()
			break
		}
		f := rr.Failure(e)
		canceled := attempt.Err() != nil
		stop()
		var finishErr error
		if !localFailure && f.Code == "raccoon_network_error" {
			finishErr = lease.SettleDispatched(f, canceled, 0, false)
		} else {
			finishErr = lease.Finish(f, canceled)
		}
		if finishErr == nil && !canceled && f.Renewable401 && a.Renewable {
			lifecycle.Go(func() {
				recovery, cancel := context.WithTimeout(context.Background(), authRecoveryTimeout)
				defer cancel()
				_ = rt.RecoverUnauthorized(recovery, a)
			})
		}
		// A transport error after dispatch is ambiguous. Never replay a
		// request once the server accepted it, including first-frame errors.
		delivery := accountpolicy.Uncertain
		if f.Rejected {
			delivery = accountpolicy.Refused
		} else if localFailure && (f.Code == "credential_unavailable" || f.Code == "proxy_unavailable" || f.Code == "authorization_required") {
			delivery = accountpolicy.NotSent
		}
		if canceled || finishErr != nil || !accountpolicy.CanRotate(delivery, len(route.Tried)+1, 3) {
			fail(e)
			return
		}
		st.finishTrafficAttempt(traffic.Counters{Completed: 1, Failures: 1, CreditUnknownRequests: 1})
		route.Tried[a.ID] = true
		last = e
	}
	defer func() {
		cancel()
		if e := lease.SettleDispatched(failure, aborted || (st.status != 200 && r.Context().Err() != nil), st.creditsConsumed, st.creditSource != "unknown"); e != nil {
			log.Print("[raccoon] could not commit lease settlement")
		}
	}()
	body = upstream.WrapStreamBody(body, 0, policy.Idle, cancel)
	defer body.Close()
	reader, e := newRaccoonBillingStream(body, ref.Native, st)
	if e != nil {
		fail(e)
		return
	}
	stats := newChatStatsReaderSince(reader, st.start)
	st.status = 200
	if stream {
		err = upstream.StreamWithOptionsAndID(w, stats, false, "")
	} else {
		var response map[string]any
		response, err = upstream.AggregateWithID(stats, "")
		if err == nil && reader.Failure == nil {
			response["model"] = ref.Public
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
	if err == nil && reader.Failure == nil {
		if st.creditSource == "unknown" {
			if lease.Account.Free(ref.Native) {
				st.creditSource = "estimated"
			} else if rate := rt.Rates[ref.Native]; len(rate) == 3 && st.inputTokens > 0 && stats.hasOutputUsage && st.toks >= 0 && st.cacheRead <= st.inputTokens && (st.trafficCacheKnown || rate[0] == rate[1]) {
				p := CreditPolicy{InputPer1K: rate[0], CachedInputPer1K: rate[1], OutputPer1K: rate[2]}
				if v, ok := p.Estimate(st.inputTokens, st.toks, st.cacheRead); ok && validCreditValue(v) {
					st.creditsConsumed, st.creditSource = v, "estimated"
				}
			}
		}
		if route.Router != nil {
			route.Router.Observe(lease.Account.ID, route.Trace, st.inputTokens, st.cacheRead, lease.Predicted, st.trafficCacheKnown, max(0, st.ttfb-sent.Sub(st.start)), time.Since(sent))
		}
	}
	if err != nil || reader.Failure != nil {
		failure = reader.Failure
		if failure == nil {
			failure = rc.Fail(502, "raccoon_stream_error")
		}
		if errors.Is(err, context.Canceled) {
			aborted = true
		}
		st.status = failure.Status
		setRequestError(st, failure.Code, failure.Code)
		if !stream {
			writeOpenAIError(w, st.status, failure.Code, failure.Code)
		}
	}
}

// Observe billing at the frame boundary, before the provider replaces errors
// with safe messages. Wrapping the raw body would include scanner read-ahead,
// while observing only the sanitized stream loses first-frame and late costs.
func newRaccoonBillingStream(body io.Reader, native string, st *chatStat) (*rc.Stream, error) {
	return rc.NewStreamWithObserver(body, native, func(payload []byte) {
		var chunk sseStatsChunk
		if json.Unmarshal(payload, &chunk) != nil {
			return
		}
		if credits, ok := chunk.creditUsage(); ok {
			st.creditsConsumed, st.creditSource = credits, "upstream"
		}
	})
}
