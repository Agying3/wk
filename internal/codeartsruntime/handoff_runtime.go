package codeartsruntime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"

	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/providers/codearts"
)

const (
	handoffTicketDefaultTTL = 10 * time.Minute
	handoffTicketMinTTL     = time.Minute
	handoffTicketMaxTTL     = time.Hour
	handoffRunTTL           = 5 * time.Minute
	handoffDrainTimeout     = 5 * time.Minute
)

func validHexID(value, prefix string) bool {
	if len(value) != len(prefix)+40 || !strings.HasPrefix(value, prefix) {
		return false
	}
	_, err := hex.DecodeString(value[len(prefix):])
	return err == nil && strings.ToLower(value) == value
}

func validHandoffID(id string) bool { return validHexID(id, "cah_") }

func validHandoffToken(token string) bool { return validHexID(token, "ht_") }

func validCodeArtsAccountID(id string) bool {
	if len(id) < 4 || len(id) > 131 || !strings.HasPrefix(id, "ca_") {
		return false
	}
	for _, ch := range id[3:] {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_' || ch == '-') {
			return false
		}
	}
	return true
}

func newHandoffToken() (string, error) {
	var b [20]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", ErrUnavailable
	}
	return "ht_" + hex.EncodeToString(b[:]), nil
}

func tokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func validTokenHash(value string) bool {
	if len(value) != sha256.Size*2 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func ticketMatches(h *handoffRecord, token string, now time.Time) bool {
	if h == nil || h.Role != "target" || !validHandoffToken(token) || !validTokenHash(h.TokenHash) || !now.Before(h.ExpiresAt) {
		return false
	}
	a, errA := hex.DecodeString(h.TokenHash)
	b, errB := hex.DecodeString(tokenDigest(token))
	return errA == nil && errB == nil && subtle.ConstantTimeCompare(a, b) == 1
}

func validateHandoffTTL(ttl time.Duration) (time.Duration, error) {
	if ttl == 0 {
		ttl = handoffTicketDefaultTTL
	}
	if ttl < handoffTicketMinTTL || ttl > handoffTicketMaxTTL {
		return 0, ErrHandoffTicket
	}
	return ttl, nil
}

func normalizeHandoffGroups(groups []string) ([]string, error) {
	if len(groups) == 0 || len(groups) > 64 {
		return nil, ErrModels
	}
	seen := make(map[string]bool, len(groups))
	out := make([]string, 0, len(groups))
	for _, group := range groups {
		if group == "" || strings.TrimSpace(group) != group || len(group) > 100 || strings.IndexFunc(group, unicode.IsControl) >= 0 || strings.ContainsAny(group, "/\\\x00") || seen[group] {
			return nil, ErrModels
		}
		seen[group] = true
		out = append(out, group)
	}
	sort.Strings(out)
	return out, nil
}

func validateHandoffURL(raw string) (string, error) {
	if raw == "" || len(raw) > 2048 || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, "\r\n\x00") {
		return "", ErrHandoffTicket
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || u.RawPath != "" || u.Path != "" && u.Path != "/" {
		return "", ErrHandoffTicket
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		host := strings.ToLower(u.Hostname())
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", ErrHandoffTicket
		}
	default:
		return "", ErrHandoffTicket
	}
	u.Scheme = strings.ToLower(u.Scheme)
	return strings.TrimSuffix(u.String(), "/"), nil
}

func (r *Runtime) handoffOriginID() string {
	sum := sha256.Sum256([]byte(r.opts.Secrets.Identity()))
	return hex.EncodeToString(sum[:])
}

func validVerifiedSubject(s codearts.VerifiedSubject) bool {
	for _, value := range []string{s.Subject, s.Tenant, s.Scope} {
		if value == "" || strings.TrimSpace(value) != value || len(value) > 512 || strings.IndexFunc(value, unicode.IsControl) >= 0 {
			return false
		}
	}
	return true
}

func equalSubject(a, b codearts.VerifiedSubject) bool {
	return a.Subject == b.Subject && a.Tenant == b.Tenant && a.Scope == b.Scope
}

func validateHandoffCredential(c codearts.Credential, now time.Time) error {
	if c.AccessKey == "" || c.SecretKey == "" || c.SecurityToken == "" || c.RefreshToken == "" || c.ClientID == "" || c.PKCEVerifier == "" || c.DPoPPrivateJWK.D == "" || c.ExpiresAt.IsZero() || !now.Before(c.ExpiresAt) {
		return ErrCredential
	}
	return nil
}

func handoffCredentialDigest(c codearts.Credential) (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", ErrCredential
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func validHandoffErrorCode(code string) bool {
	switch code {
	case "", "handoff_outcome_uncertain", "refresh_recovery_required", "credential_cleanup_pending", "target_identity_unverified", "target_group_binding_failed", "ticket_expired":
		return true
	default:
		return false
	}
}

func markEntitlementsGenerationChanged(state *EntitlementState, now time.Time) {
	state.Status = "unknown"
	state.LastAttempt = time.Time{}
	state.LastSuccess = time.Time{}
	state.NextRefresh = time.Time{}
	state.ErrorCode = ""
	state.Snapshot = nil
	state.Activities = nil
	_ = now
}

// clearExpiredReadOnlyIntent is fenced by the authority transaction: an old
// owner may finish later, but its result cannot publish after its attempt ID
// has been removed. Expired reward sends become durable unknown ledger entries
// before their attempt fence is removed, so the peer must retain that guard.
func clearExpiredReadOnlyIntent(a *accountRecord, now time.Time) error {
	if a.ModelTask != nil && !now.Before(a.ModelTask.Deadline) {
		a.ModelTask = nil
	}
	if task := a.EntitlementTask; task != nil && !now.Before(task.Deadline) {
		return recoverExpiredEntitlementIntent(a, now)
	}
	return nil
}

// handoffQuiet promotes v1 only after an atomic authority check has fenced
// active leases and credential writes. Expired read-only attempts can be
// retired because their commits compare attempt IDs. Credential intents on a
// live account stay busy; cleaned tombstones may retire terminal/expired ones.
func handoffQuiet(s *runtimeState, now time.Time) error {
	if s.Version == 2 {
		return nil
	}
	if s.Version != 1 {
		return ErrAuthority
	}
	for id, lease := range s.Leases {
		if !now.Before(lease.ExpiresAt) {
			delete(s.Leases, id)
			continue
		}
		return ErrBusy
	}
	for _, a := range s.Accounts {
		if a == nil {
			continue
		}
		if a.DeletedAt != nil && a.CredentialCleanupComplete {
			// A tombstone fences every later publication. Only cleanup proved
			// durable may retire terminal/expired credential intents; an admitted
			// writer whose deadline has not elapsed must still drain first.
			if a.Refresh != nil && a.Refresh.Phase == "pending" && now.Before(a.Refresh.Deadline) || a.InstallAttempt != "" && now.Before(a.InstallDeadline) {
				return ErrBusy
			}
			if err := recoverExpiredEntitlementIntent(a, now); err != nil {
				return err
			}
			a.Refresh = nil
			a.InstallAttempt = ""
			a.InstallDeadline = time.Time{}
			a.InstallResume = false
		}
		if a.Refresh != nil || a.InstallAttempt != "" {
			return ErrBusy
		}
		if err := clearExpiredReadOnlyIntent(a, now); err != nil {
			return err
		}
		if a.ModelTask != nil || a.EntitlementTask != nil {
			return ErrBusy
		}
	}
	s.Version = 2
	return nil
}

// CreateReceiveTicket creates a target-side capability. Only the hash is
// persisted; the returned token exists once in the caller's response memory.
func (r *Runtime) CreateReceiveTicket(ctx context.Context, groups []string, ttl time.Duration) (ReceiveTicket, error) {
	if err := r.start(); err != nil {
		return ReceiveTicket{}, err
	}
	defer r.end()
	var err error
	groups, err = normalizeHandoffGroups(groups)
	if err != nil {
		return ReceiveTicket{}, err
	}
	ttl, err = validateHandoffTTL(ttl)
	if err != nil {
		return ReceiveTicket{}, err
	}
	id, err := randomID("cah_")
	if err != nil {
		return ReceiveTicket{}, err
	}
	token, err := newHandoffToken()
	if err != nil {
		return ReceiveTicket{}, err
	}
	now := r.now()
	record := &handoffRecord{HandoffStatus: HandoffStatus{HandoffID: id, Role: "target", State: "waiting", Phase: "waiting", Groups: groups, CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(ttl), RewardLedgerVersion: 1}, TokenHash: tokenDigest(token)}
	err = r.update(ctx, func(s *runtimeState) error {
		if err := handoffQuiet(s, now); err != nil {
			return err
		}
		if len(s.Handoffs) >= maxRuntimeHandoffs || s.Handoffs[id] != nil {
			return ErrBusy
		}
		s.Handoffs[id] = record
		return nil
	})
	if err != nil {
		return ReceiveTicket{}, err
	}
	return ReceiveTicket{HandoffID: id, Token: token, ExpiresAt: record.ExpiresAt, State: "waiting"}, nil
}

// RotateReceiveTicket replaces the target capability without changing the
// handoff identity, target groups, or any credential operation state.
func (r *Runtime) RotateReceiveTicket(ctx context.Context, id string, ttl time.Duration) (ReceiveTicket, error) {
	if err := r.start(); err != nil {
		return ReceiveTicket{}, err
	}
	defer r.end()
	if !validHandoffID(id) {
		return ReceiveTicket{}, ErrHandoffTicket
	}
	var err error
	ttl, err = validateHandoffTTL(ttl)
	if err != nil {
		return ReceiveTicket{}, err
	}
	token, err := newHandoffToken()
	if err != nil {
		return ReceiveTicket{}, err
	}
	expires := r.now().Add(ttl)
	err = r.update(ctx, func(s *runtimeState) error {
		if s.Version != 2 {
			return ErrAuthority
		}
		h := s.Handoffs[id]
		if h == nil || h.Role != "target" || h.Phase == "aborted" && !h.Revoked {
			return ErrNotFound
		}
		if h.RunAttempt != "" && r.now().Before(h.RunDeadline) {
			return ErrBusy
		}
		h.TokenHash = tokenDigest(token)
		h.ExpiresAt = expires
		h.UpdatedAt = r.now()
		h.RunAttempt = ""
		h.RunDeadline = time.Time{}
		if h.Phase == "waiting" && h.TargetAccountID == "" {
			h.RewardLedgerVersion = 1
		}
		return nil
	})
	if err != nil {
		return ReceiveTicket{}, err
	}
	return ReceiveTicket{HandoffID: id, Token: token, ExpiresAt: expires, State: "waiting"}, nil
}

// GetHandoff returns only persisted metadata; it never loads the secret store.
func (r *Runtime) GetHandoff(ctx context.Context, id string) (HandoffStatus, error) {
	if !validHandoffID(id) {
		return HandoffStatus{}, ErrNotFound
	}
	s, err := r.view(ctx)
	if err != nil {
		return HandoffStatus{}, err
	}
	h := s.Handoffs[id]
	if h == nil {
		return HandoffStatus{}, ErrNotFound
	}
	return copyHandoff(h), nil
}

// PeerHandoffStatus is used only by a receiver that presents its scoped token.
func (r *Runtime) PeerHandoffStatus(ctx context.Context, id, token string) (HandoffStatus, error) {
	if !validHandoffID(id) {
		return HandoffStatus{}, ErrHandoffTicket
	}
	s, err := r.view(ctx)
	if err != nil {
		return HandoffStatus{}, err
	}
	h := s.Handoffs[id]
	if !ticketMatches(h, token, r.now()) {
		return HandoffStatus{}, ErrHandoffTicket
	}
	return copyHandoff(h), nil
}

// AbortHandoff can undo only a source-side pause before any credential body is
// sent. After phase sending, recovery is status-query and forward-only.
func (r *Runtime) AbortHandoff(ctx context.Context, id string) (HandoffStatus, error) {
	if err := r.start(); err != nil {
		return HandoffStatus{}, err
	}
	defer r.end()
	if !validHandoffID(id) {
		return HandoffStatus{}, ErrNotFound
	}
	err := r.update(ctx, func(s *runtimeState) error {
		h := s.Handoffs[id]
		if h == nil || h.Role != "source" {
			return ErrNotFound
		}
		if h.SourceRetired || h.Phase != "pausing" && h.Phase != "waiting_for_work" {
			return ErrHandoffUnknown
		}
		a := s.Accounts[h.SourceAccountID]
		if a == nil || a.Handoff == nil || a.Handoff.ID != id {
			return ErrUnavailable
		}
		a.Enabled = h.ResumeEnabled
		if h.ResumeState != "" {
			a.State = h.ResumeState
		}
		a.Handoff = nil
		h.Phase = "aborted"
		h.ErrorCode = ""
		h.State = "aborted"
		h.UpdatedAt = r.now()
		h.RunAttempt = ""
		h.RunDeadline = time.Time{}
		return nil
	})
	if err != nil {
		return HandoffStatus{}, err
	}
	return r.GetHandoff(ctx, id)
}

// TransferAccount pauses a source account, drains admitted work, and moves the
// latest complete credential bundle through a scoped peer. The source is
// durably retired before the target is finalized. Unknown responses stay
// disabled and must be reconciled by calling this method again with the same ID.
func (r *Runtime) TransferAccount(ctx context.Context, accountID string, destination HandoffDestination, peer HandoffPeer) (HandoffStatus, error) {
	if err := r.start(); err != nil {
		return HandoffStatus{}, err
	}
	defer r.end()
	unlock, err := r.lockHandoffIO(ctx)
	if err != nil {
		return HandoffStatus{}, err
	}
	defer unlock()
	if peer == nil || !validHandoffID(destination.HandoffID) || !validHandoffToken(destination.Token) {
		return HandoffStatus{}, ErrHandoffTicket
	}
	canonicalURL, err := validateHandoffURL(destination.URL)
	if err != nil {
		return HandoffStatus{}, err
	}
	destination.URL = canonicalURL
	remote, err := peer.Status(ctx, destination.HandoffID, destination.Token)
	if err != nil || remote.HandoffID != destination.HandoffID || remote.Role != "target" || len(remote.Groups) == 0 || remote.RewardLedgerVersion != 1 {
		return HandoffStatus{}, ErrHandoffTicket
	}
	if remote.Phase == "aborted" || remote.Phase == "waiting" && remote.TargetAccountID != "" {
		return HandoffStatus{}, ErrHandoffTicket
	}
	groups, err := normalizeHandoffGroups(remote.Groups)
	if err != nil {
		return HandoffStatus{}, ErrHandoffTicket
	}
	remote.Groups = groups
	runAttempt, err := randomID("handoff_run_")
	if err != nil {
		return HandoffStatus{}, err
	}
	var preRetired bool
	err = r.update(ctx, func(s *runtimeState) error {
		if s.Version == 1 {
			if err := handoffQuiet(s, r.now()); err != nil {
				return err
			}
		} else if s.Version != 2 {
			return ErrAuthority
		}
		a := s.Accounts[accountID]
		if a == nil || a.DeletedAt != nil {
			return ErrNotFound
		}
		h := s.Handoffs[destination.HandoffID]
		if h != nil && h.Reclaiming {
			return ErrHandoffUnknown
		}
		if h != nil && (h.Role != "source" || h.SourceAccountID != accountID || h.DestinationURL != destination.URL || h.Phase == "aborted") {
			return ErrHandoffTicket
		}
		if h == nil {
			if len(s.Handoffs) >= maxRuntimeHandoffs {
				return ErrBusy
			}
			if handoffBlocks(a) {
				return ErrHandoff
			}
			if a.State == "pending_credential" || a.State == "credential_error" || a.State == "refresh_uncertain" || a.State == "refresh_rejected" {
				return ErrCredential
			}
			now := r.now()
			h = &handoffRecord{HandoffStatus: HandoffStatus{HandoffID: destination.HandoffID, Role: "source", State: "pending", Phase: "pausing", AccountID: accountID, SourceAccountID: accountID, OriginID: r.handoffOriginID(), DestinationURL: destination.URL, Groups: groups, CreatedAt: now, UpdatedAt: now, ExpiresAt: remote.ExpiresAt, RewardLedgerVersion: 1}, TokenHash: tokenDigest(destination.Token), ResumeEnabled: a.Enabled, ResumeState: a.State}
			s.Handoffs[destination.HandoffID] = h
			a.Handoff = &accountHandoff{ID: destination.HandoffID, Role: "source", Phase: "pausing"}
			a.Enabled = false
		} else {
			if !h.SourceRetired && h.Phase != "pausing" && h.Phase != "waiting_for_work" && h.Phase != "sending" && h.Phase != "source_retired" && h.Phase != "complete" {
				return ErrHandoffUnknown
			}
			if h.RunAttempt != "" && r.now().Before(h.RunDeadline) {
				return ErrBusy
			}
			h.TokenHash = tokenDigest(destination.Token)
			h.ExpiresAt = remote.ExpiresAt
			h.UpdatedAt = r.now()
		}
		if h.RunAttempt != "" && r.now().Before(h.RunDeadline) {
			return ErrBusy
		}
		h.RunAttempt = runAttempt
		h.RunDeadline = r.now().Add(handoffRunTTL)
		preRetired = h.SourceRetired || h.Phase == "source_retired" || h.Phase == "complete"
		return nil
	})
	if err != nil {
		return HandoffStatus{}, err
	}
	defer r.releaseHandoffRun(destination.HandoffID, runAttempt)

	if !preRetired {
		if err := r.waitSourceDrain(ctx, destination.HandoffID, accountID, runAttempt); err != nil {
			return r.handoffResult(ctx, destination.HandoffID, err)
		}
	}
	current, err := r.GetHandoff(ctx, destination.HandoffID)
	if err != nil {
		return HandoffStatus{}, err
	}
	if current.Phase == "complete" && current.SourceRetired {
		if err := r.cleanupRetiredSource(ctx, destination.HandoffID); err != nil {
			return r.handoffResult(ctx, destination.HandoffID, ErrHandoffCleanup)
		}
		return r.handoffResult(ctx, destination.HandoffID, nil)
	}
	if preRetired {
		if err := r.cleanupRetiredSource(ctx, destination.HandoffID); err != nil {
			return r.handoffResult(ctx, destination.HandoffID, ErrHandoffCleanup)
		}
	}
	if !preRetired && current.Phase == "sending" {
		// The receiver may already have verified/saved the complete bundle
		// before a source crash. Its scoped prepared receipt is sufficient to
		// retire this exact fenced publication even after temporary STS expiry.
		prepared, statusErr := peer.Status(ctx, destination.HandoffID, destination.Token)
		if statusErr != nil {
			return r.handoffResult(ctx, destination.HandoffID, ErrHandoffUnknown)
		}
		if prepared.Phase == "received_pending" && remoteMatchesSource(prepared, HandoffBundle{}, current.SourceAccountID, current.OriginID, current.SourceGeneration, true) {
			if err := r.setSourceTarget(ctx, destination.HandoffID, runAttempt, prepared.TargetAccountID); err != nil {
				return r.handoffResult(ctx, destination.HandoffID, err)
			}
			if err := r.retireSource(ctx, destination.HandoffID, accountID, runAttempt); err != nil {
				return r.handoffResult(ctx, destination.HandoffID, err)
			}
			preRetired = true
			current, err = r.GetHandoff(ctx, destination.HandoffID)
			if err != nil {
				return HandoffStatus{}, err
			}
		}
	}

	var bundle HandoffBundle
	if !preRetired {
		bundle, err = r.captureHandoffBundle(ctx, accountID, destination.HandoffID, runAttempt)
		if err != nil {
			return r.handoffResult(ctx, destination.HandoffID, err)
		}
		if err = r.markHandoffSending(ctx, destination.HandoffID, accountID, runAttempt, bundle); err != nil {
			return r.handoffResult(ctx, destination.HandoffID, err)
		}
		current, err = r.GetHandoff(ctx, destination.HandoffID)
		if err != nil {
			return HandoffStatus{}, err
		}
	}

	remote, err = peer.Status(ctx, destination.HandoffID, destination.Token)
	if err != nil {
		return r.handoffResult(ctx, destination.HandoffID, ErrHandoffUnknown)
	}
	if !remoteMatchesSource(remote, bundle, current.SourceAccountID, current.OriginID, current.SourceGeneration, preRetired) {
		if remote.Phase != "waiting" || preRetired {
			return r.handoffResult(ctx, destination.HandoffID, ErrHandoffUnknown)
		}
	}
	if !preRetired {
		switch remote.Phase {
		case "waiting":
			remote, err = peer.Receive(ctx, destination.HandoffID, destination.Token, bundle)
		case "receiving", "groups_pending":
			remote, err = peer.Resume(ctx, destination.HandoffID, destination.Token)
		case "received_pending", "complete":
		default:
			err = ErrHandoffUnknown
		}
		if err != nil {
			remote, err = peer.Status(ctx, destination.HandoffID, destination.Token)
			if err != nil {
				return r.handoffResult(ctx, destination.HandoffID, ErrHandoffUnknown)
			}
		}
		if remote.Phase == "receiving" || remote.Phase == "groups_pending" {
			remote, err = peer.Resume(ctx, destination.HandoffID, destination.Token)
			if err != nil {
				return r.handoffResult(ctx, destination.HandoffID, ErrHandoffUnknown)
			}
		}
		if remote.Phase != "received_pending" && remote.Phase != "complete" {
			return r.handoffResult(ctx, destination.HandoffID, ErrHandoffUnknown)
		}
		if !remoteMatchesSource(remote, bundle, current.SourceAccountID, current.OriginID, current.SourceGeneration, false) {
			return r.handoffResult(ctx, destination.HandoffID, ErrHandoffUnknown)
		}
		if remote.Phase == "complete" {
			// A target cannot be complete before this source has durably retired.
			return r.handoffResult(ctx, destination.HandoffID, ErrHandoffUnknown)
		}
		if err := r.setSourceTarget(ctx, destination.HandoffID, runAttempt, remote.TargetAccountID); err != nil {
			return r.handoffResult(ctx, destination.HandoffID, err)
		}
		if err := r.retireSource(ctx, destination.HandoffID, accountID, runAttempt); err != nil {
			return r.handoffResult(ctx, destination.HandoffID, err)
		}
	} else {
		if remote.Phase != "received_pending" && remote.Phase != "complete" {
			return r.handoffResult(ctx, destination.HandoffID, ErrHandoffUnknown)
		}
		if remote.SourceAccountID != current.SourceAccountID || remote.OriginID != current.OriginID || remote.SourceGeneration != current.SourceGeneration {
			return r.handoffResult(ctx, destination.HandoffID, ErrHandoffUnknown)
		}
	}

	latest, err := r.GetHandoff(ctx, destination.HandoffID)
	if err != nil {
		return HandoffStatus{}, err
	}
	if latest.Phase == "complete" {
		return r.handoffResult(ctx, destination.HandoffID, nil)
	}
	commit := HandoffCommit{OriginID: latest.OriginID, SourceAccountID: accountID, SourceGeneration: latest.SourceGeneration, TargetAccountID: remote.TargetAccountID, RetirementID: latest.RetirementID}
	if commit.TargetAccountID == "" || commit.RetirementID == "" {
		return r.handoffResult(ctx, destination.HandoffID, ErrHandoffUnknown)
	}
	remote, err = peer.Finalize(ctx, destination.HandoffID, destination.Token, commit)
	if err != nil {
		remote, err = peer.Status(ctx, destination.HandoffID, destination.Token)
		if err != nil || remote.Phase != "complete" {
			return r.handoffResult(ctx, destination.HandoffID, ErrHandoffUnknown)
		}
	}
	if remote.Phase != "complete" || !remote.SourceRetired || remote.SourceAccountID != accountID || remote.OriginID != commit.OriginID || remote.SourceGeneration != commit.SourceGeneration || remote.TargetAccountID != commit.TargetAccountID || remote.RewardLedgerVersion != 1 {
		return r.handoffResult(ctx, destination.HandoffID, ErrHandoffUnknown)
	}
	if err := r.completeSourceHandoff(ctx, destination.HandoffID, runAttempt); err != nil {
		return r.handoffResult(ctx, destination.HandoffID, ErrHandoffUnknown)
	}
	return r.handoffResult(ctx, destination.HandoffID, nil)
}

func remoteMatchesSource(remote HandoffStatus, bundle HandoffBundle, sourceID, originID string, generation uint64, preRetired bool) bool {
	if remote.HandoffID == "" || remote.Role != "target" || remote.RewardLedgerVersion != 1 {
		return false
	}
	if preRetired {
		return remote.SourceAccountID == sourceID && remote.OriginID == originID && remote.SourceGeneration == generation
	}
	return remote.SourceAccountID == bundle.SourceAccountID && remote.OriginID == bundle.OriginID && remote.SourceGeneration == bundle.SourceGeneration
}

func (r *Runtime) waitSourceDrain(ctx context.Context, handoffID, accountID, runAttempt string) error {
	deadline := time.NewTimer(handoffDrainTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		var busy bool
		err := r.update(ctx, func(s *runtimeState) error {
			h := s.Handoffs[handoffID]
			a := s.Accounts[accountID]
			if h == nil || h.Role != "source" || h.RunAttempt != runAttempt || a == nil || a.Handoff == nil || a.Handoff.ID != handoffID || h.SourceRetired {
				return ErrHandoffUnknown
			}
			if h.Phase == "pausing" {
				h.Phase = "waiting_for_work"
				a.Handoff.Phase = h.Phase
			}
			now := r.now()
			for _, lease := range s.Leases {
				if lease.AccountID == accountID && now.Before(lease.ExpiresAt) {
					busy = true
					break
				}
			}
			if a.Refresh != nil || a.InstallAttempt != "" {
				return ErrBusy
			}
			if err := clearExpiredReadOnlyIntent(a, now); err != nil {
				return err
			}
			busy = busy || a.ModelTask != nil || a.EntitlementTask != nil
			return nil
		})
		if err != nil {
			return err
		}
		if !busy {
			return nil
		}
		select {
		case <-ctx.Done():
			return ErrBusy
		case <-deadline.C:
			return ErrBusy
		case <-ticker.C:
		}
	}
}

func (r *Runtime) captureHandoffBundle(ctx context.Context, accountID, handoffID, runAttempt string) (HandoffBundle, error) {
	s, err := r.view(ctx)
	if err != nil {
		return HandoffBundle{}, err
	}
	h := s.Handoffs[handoffID]
	a := s.Accounts[accountID]
	if h == nil || a == nil || h.RunAttempt != runAttempt || h.Role != "source" || h.Phase != "waiting_for_work" && h.Phase != "sending" || h.SourceRetired || a.Handoff == nil || a.Handoff.ID != handoffID || a.Refresh != nil || a.InstallAttempt != "" || a.ModelTask != nil || a.EntitlementTask != nil || a.State != "ready" && a.State != "handoff_paused" {
		if a != nil && a.State == "refresh_uncertain" {
			return HandoffBundle{}, ErrRefreshUncertain
		}
		return HandoffBundle{}, ErrBusy
	}
	publication := cloneAccountRecord(a)
	record, loadErr := r.opts.Secrets.Load(ctx, a.CredentialRef)
	latest, err := r.view(ctx)
	if err != nil {
		return HandoffBundle{}, err
	}
	current := latest.Accounts[accountID]
	currentHandoff := latest.Handoffs[handoffID]
	if !samePublication(current, &publication) || currentHandoff == nil || currentHandoff.RunAttempt != runAttempt || currentHandoff.Phase != "waiting_for_work" && currentHandoff.Phase != "sending" || current.Refresh != nil || current.InstallAttempt != "" || current.ModelTask != nil || current.EntitlementTask != nil {
		return HandoffBundle{}, ErrHandoff
	}
	if loadErr != nil || !matchesCommitted(current, record) {
		return HandoffBundle{}, ErrCredential
	}
	credential, err := decodeCredential(record)
	if err != nil || validateHandoffCredential(credential, r.now()) != nil {
		return HandoffBundle{}, ErrCredential
	}
	protocol, err := r.protocol(ctx, accountID, "handoff-identity")
	if err != nil {
		return HandoffBundle{}, err
	}
	verified, err := protocol.VerifySubject(ctx, credential)
	if err != nil || !validVerifiedSubject(verified) || verified.Subject != current.Subject || verified.Tenant != current.Tenant || verified.Scope != current.Scope {
		return HandoffBundle{}, ErrCredential
	}
	ledger := handoffRewardLedger(current.Entitlements)
	if _, err := receiveRewardLedger(ledger); err != nil {
		return HandoffBundle{}, err
	}
	return HandoffBundle{OriginID: currentHandoff.OriginID, SourceAccountID: accountID, SourceGeneration: current.Generation, Subject: verified, Label: safeHandoffLabel(current.Label), ManualModels: append([]string{}, current.ManualModels...), RewardLedger: &ledger, RewardLedgerVersion: 1, Credential: credential}, nil
}

func safeHandoffLabel(label string) string {
	if len(label) > 200 || strings.IndexFunc(label, unicode.IsControl) >= 0 {
		return "CodeArts account"
	}
	return label
}

func cloneAccountRecord(in *accountRecord) accountRecord {
	copy := *in
	copy.Account = cloneAccount(in.Account)
	if in.Handoff != nil {
		h := *in.Handoff
		copy.Handoff = &h
	}
	if in.Refresh != nil {
		v := *in.Refresh
		copy.Refresh = &v
	}
	return copy
}

func (r *Runtime) markHandoffSending(ctx context.Context, id, accountID, runAttempt string, bundle HandoffBundle) error {
	digest, err := handoffCredentialDigest(bundle.Credential)
	if err != nil {
		return err
	}
	return r.update(ctx, func(s *runtimeState) error {
		h := s.Handoffs[id]
		a := s.Accounts[accountID]
		if h == nil || a == nil || h.RunAttempt != runAttempt || h.Role != "source" || h.Phase != "waiting_for_work" || h.SourceRetired || a.Handoff == nil || a.Handoff.ID != id || a.Generation != bundle.SourceGeneration || a.CredentialRef == "" || a.Refresh != nil || a.InstallAttempt != "" || a.ModelTask != nil || a.EntitlementTask != nil {
			if h != nil && a != nil && h.RunAttempt == runAttempt && h.Phase == "sending" && !h.SourceRetired && h.CredentialDigest == digest && h.SourceGeneration == a.Generation && h.SourceCredentialRef == a.CredentialRef && h.SourceCommittedAttempt == a.CommittedAttempt {
				return nil
			}
			return ErrHandoff
		}
		h.Phase = "sending"
		h.State = "pending"
		h.UpdatedAt = r.now()
		h.OriginID = bundle.OriginID
		h.SourceGeneration = bundle.SourceGeneration
		h.SourceCredentialRef = a.CredentialRef
		h.SourceCommittedAttempt = a.CommittedAttempt
		h.Subject = bundle.Subject
		h.CredentialDigest = digest
		a.State = "handoff_paused"
		a.Handoff.Phase = "sending"
		return nil
	})
}

func (r *Runtime) setSourceTarget(ctx context.Context, id, runAttempt, targetID string) error {
	if !validCodeArtsAccountID(targetID) {
		return ErrHandoffUnknown
	}
	return r.update(ctx, func(s *runtimeState) error {
		h := s.Handoffs[id]
		if h == nil || h.Role != "source" || h.RunAttempt != runAttempt || h.SourceRetired || h.TargetAccountID != "" && h.TargetAccountID != targetID {
			return ErrHandoffUnknown
		}
		h.TargetAccountID = targetID
		return nil
	})
}

func (r *Runtime) handoffResult(ctx context.Context, id string, opErr error) (HandoffStatus, error) {
	if opErr != nil {
		code := "handoff_outcome_uncertain"
		switch {
		case errors.Is(opErr, ErrRefreshUncertain):
			code = "refresh_recovery_required"
		case errors.Is(opErr, ErrHandoffCleanup):
			code = "credential_cleanup_pending"
		case errors.Is(opErr, ErrCredential):
			code = "target_identity_unverified"
		}
		commit, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.update(commit, func(s *runtimeState) error {
			if h := s.Handoffs[id]; h != nil {
				h.ErrorCode = code
				h.UpdatedAt = r.now()
			}
			return nil
		})
	}
	status, err := r.GetHandoff(ctx, id)
	if err != nil {
		return HandoffStatus{}, err
	}
	return status, opErr
}

func (r *Runtime) releaseHandoffRun(id, attempt string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = r.update(ctx, func(s *runtimeState) error {
		if h := s.Handoffs[id]; h != nil && h.RunAttempt == attempt {
			h.RunAttempt = ""
			h.RunDeadline = time.Time{}
		}
		return nil
	})
}

func (r *Runtime) retireSource(ctx context.Context, handoffID, accountID, runAttempt string) error {
	retirementID, err := randomID("retire_")
	if err != nil {
		return err
	}
	err = r.update(ctx, func(s *runtimeState) error {
		h := s.Handoffs[handoffID]
		a := s.Accounts[accountID]
		if h == nil || a == nil || h.Role != "source" || h.RunAttempt != runAttempt || h.Phase != "sending" || h.SourceRetired || a.Handoff == nil || a.Handoff.ID != handoffID || a.Generation != h.SourceGeneration || a.CredentialRef != h.SourceCredentialRef || a.CommittedAttempt != h.SourceCommittedAttempt {
			return ErrHandoffUnknown
		}
		if a.Refresh != nil || a.InstallAttempt != "" || a.ModelTask != nil || a.EntitlementTask != nil {
			return ErrBusy
		}
		for _, lease := range s.Leases {
			if lease.AccountID == accountID && r.now().Before(lease.ExpiresAt) {
				return ErrBusy
			}
		}
		h.SourceRetired = true
		h.RetirementID = retirementID
		h.Phase = "source_retired"
		h.UpdatedAt = r.now()
		a.Handoff.Phase = "source_retired"
		a.Enabled = false
		a.State = "handoff_retired"
		return nil
	})
	if err != nil {
		return err
	}
	if err := r.cleanupRetiredSource(ctx, handoffID); err != nil {
		commit, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.update(commit, func(s *runtimeState) error {
			if h := s.Handoffs[handoffID]; h != nil && h.SourceRetired {
				h.ErrorCode = "credential_cleanup_pending"
				h.UpdatedAt = r.now()
			}
			return nil
		})
		return ErrHandoffCleanup
	}
	return nil
}

func (r *Runtime) cleanupRetiredSource(ctx context.Context, handoffID string) error {
	s, err := r.view(ctx)
	if err != nil {
		return err
	}
	h := s.Handoffs[handoffID]
	if h == nil || !h.SourceRetired || h.Role != "source" {
		return ErrHandoff
	}
	a := s.Accounts[h.SourceAccountID]
	if a == nil || a.State != "handoff_retired" || !handoffBlocks(a) {
		return ErrHandoff
	}
	refs := map[string]bool{}
	refs[h.SourceCredentialRef] = true
	for _, ref := range a.SecretRefs {
		refs[ref] = true
	}
	var failed bool
	for ref := range refs {
		if ref == "" {
			continue
		}
		err := r.opts.Secrets.Delete(ctx, ref)
		if err != nil && !errors.Is(err, credentialstore.ErrNotFound) {
			failed = true
		}
	}
	if failed {
		return ErrCredential
	}
	return r.update(ctx, func(state *runtimeState) error {
		current := state.Handoffs[handoffID]
		if current == nil || !current.SourceRetired || current.SourceAccountID != h.SourceAccountID {
			return ErrHandoffUnknown
		}
		current.ErrorCode = ""
		current.UpdatedAt = r.now()
		return nil
	})
}

func (r *Runtime) completeSourceHandoff(ctx context.Context, handoffID, runAttempt string) error {
	return r.update(ctx, func(s *runtimeState) error {
		h := s.Handoffs[handoffID]
		a := (*accountRecord)(nil)
		if h != nil {
			a = s.Accounts[h.SourceAccountID]
		}
		if h == nil || a == nil || h.Role != "source" || h.RunAttempt != runAttempt || !h.SourceRetired || h.Phase != "source_retired" || a.Handoff == nil || a.Handoff.ID != handoffID || a.Enabled || a.State != "handoff_retired" {
			return ErrHandoffUnknown
		}
		h.Phase = "complete"
		h.State = "complete"
		h.UpdatedAt = r.now()
		a.Handoff.Phase = "complete"
		return nil
	})
}

// ReceiveHandoff persists a target credential under a unique immutable OS
// reference, verifies its identity, binds ticket-selected groups, then publishes
// a disabled pending account. It never exchanges or refreshes credentials.
func (r *Runtime) ReceiveHandoff(ctx context.Context, id, token string, bundle HandoffBundle, bind HandoffBindGroups) (HandoffStatus, error) {
	if err := r.start(); err != nil {
		return HandoffStatus{}, err
	}
	defer r.end()
	unlock, err := r.lockHandoffIO(ctx)
	if err != nil {
		return HandoffStatus{}, err
	}
	defer unlock()
	return r.receiveHandoff(ctx, id, token, bundle, bind)
}

func (r *Runtime) receiveHandoff(ctx context.Context, id, token string, bundle HandoffBundle, bind HandoffBindGroups) (HandoffStatus, error) {
	if !validHandoffID(id) || !validHandoffToken(token) || bind == nil || !validCodeArtsAccountID(bundle.SourceAccountID) || !validTokenHash(bundle.OriginID) || bundle.SourceGeneration == 0 || !validVerifiedSubject(bundle.Subject) || !validLabel(bundle.Label) {
		return HandoffStatus{}, ErrHandoffTicket
	}
	if bundle.RewardLedgerVersion != 1 {
		return HandoffStatus{}, ErrHandoffTicket
	}
	models, err := normalizeModels(bundle.ManualModels)
	if err != nil || validateHandoffCredential(bundle.Credential, r.now()) != nil {
		return HandoffStatus{}, ErrCredential
	}
	if bundle.OriginID == r.handoffOriginID() {
		return HandoffStatus{}, ErrDuplicate
	}
	if bundle.RewardLedger == nil {
		return HandoffStatus{}, ErrEntitlements
	}
	entitlements, err := receiveRewardLedger(*bundle.RewardLedger)
	if err != nil {
		return HandoffStatus{}, err
	}
	digest, err := handoffCredentialDigest(bundle.Credential)
	if err != nil {
		return HandoffStatus{}, err
	}
	runAttempt, err := randomID("handoff_receive_")
	if err != nil {
		return HandoffStatus{}, err
	}
	var targetID string
	var receiveRef string
	var receiveAttempt string
	var alreadyReceived bool
	err = r.update(ctx, func(s *runtimeState) error {
		if s.Version != 2 {
			return ErrAuthority
		}
		h := s.Handoffs[id]
		if !ticketMatches(h, token, r.now()) {
			return ErrHandoffTicket
		}
		if h.RewardLedgerVersion != 1 {
			return ErrHandoffUnknown
		}
		if h.RunAttempt != "" && r.now().Before(h.RunDeadline) {
			return ErrBusy
		}
		if h.Phase == "aborted" || h.Phase == "revoking" {
			return ErrHandoffUnknown
		}
		if h.CredentialDigest != "" {
			if h.CredentialDigest != digest || h.OriginID != bundle.OriginID || h.SourceAccountID != bundle.SourceAccountID || h.SourceGeneration != bundle.SourceGeneration || !equalSubject(h.Subject, bundle.Subject) {
				return ErrHandoffUnknown
			}
			targetID, receiveRef, receiveAttempt = h.TargetAccountID, h.ReceiveRef, h.ReceiveAttempt
			alreadyReceived = h.Phase == "received_pending" || h.Phase == "complete"
			h.RunAttempt = runAttempt
			h.RunDeadline = r.now().Add(handoffRunTTL)
			return nil
		}
		if h.Phase != "waiting" || h.TargetAccountID != "" {
			return ErrHandoffUnknown
		}
		for _, existing := range s.Accounts {
			if existing != nil && existing.DeletedAt == nil && existing.Subject == bundle.Subject.Subject && existing.Tenant == bundle.Subject.Tenant && existing.Scope == bundle.Subject.Scope {
				return ErrDuplicate
			}
		}
		if len(s.Accounts) >= maxRuntimeAccounts {
			return ErrUnavailable
		}
		var idErr error
		targetID, idErr = randomID("ca_")
		if idErr != nil {
			return idErr
		}
		receiveAttempt, idErr = randomID("receive_")
		if idErr != nil {
			return idErr
		}
		receiveRef = credentialRef(targetID, receiveAttempt)
		now := r.now()
		a := Account{ID: targetID, Provider: "codearts", Subject: bundle.Subject.Subject, Tenant: bundle.Subject.Tenant, Scope: bundle.Subject.Scope, Label: bundle.Label, Region: "cn-north-4", CredentialRef: receiveRef, Enabled: false, ManualModels: append([]string{}, models...), DiscoveredModels: []codearts.ModelInfo{}, State: "handoff_pending", ExpiresAt: bundle.Credential.ExpiresAt, Generation: 1, CreatedAt: now, Capabilities: Capabilities{Chat: true, Tools: true, Images: true}}
		created := &accountRecord{Account: a, Handoff: &accountHandoff{ID: id, Role: "target", Phase: "receiving"}, SecretRefs: []string{receiveRef}, Entitlements: entitlements}
		if _, _, err := planDeletedEntitlements(s, created, now); err != nil {
			return err
		}
		s.Accounts[targetID] = created
		h.HandoffStatus.Role = "target"
		h.TargetAccountID = targetID
		h.AccountID = targetID
		h.SourceAccountID = bundle.SourceAccountID
		h.OriginID = bundle.OriginID
		h.SourceGeneration = bundle.SourceGeneration
		h.Subject = bundle.Subject
		h.CredentialDigest = digest
		h.ReceiveAttempt = receiveAttempt
		h.ReceiveRef = receiveRef
		h.Phase = "receiving"
		h.State = "pending"
		h.ErrorCode = ""
		h.RunAttempt = runAttempt
		h.RunDeadline = r.now().Add(handoffRunTTL)
		h.UpdatedAt = now
		return nil
	})
	if err != nil {
		return HandoffStatus{}, err
	}
	defer r.releaseHandoffRun(id, runAttempt)
	if alreadyReceived {
		return r.resumeReceiveWithRun(ctx, id, token, runAttempt, bind)
	}
	current, err := r.GetHandoff(ctx, id)
	if err != nil || current.TargetAccountID != targetID {
		return HandoffStatus{}, ErrHandoffUnknown
	}
	encoded, err := json.Marshal(bundle.Credential)
	if err != nil {
		return HandoffStatus{}, ErrCredential
	}
	if err := r.ensureTargetRun(ctx, id, token, runAttempt, digest); err != nil {
		return HandoffStatus{}, err
	}
	saveErr := r.opts.Secrets.Save(ctx, receiveRef, credentialstore.Record{Version: 1, Generation: 1, AttemptID: receiveAttempt, Payload: encoded})
	if saveErr != nil {
		// A backend may report failure after an atomic rename/CredWrite. Read the
		// unique target and verify it; never exchange the one-time refresh token.
		loaded, loadErr := r.opts.Secrets.Load(ctx, receiveRef)
		if loadErr != nil || loaded.Version != 1 || loaded.Generation != 1 || loaded.AttemptID != receiveAttempt {
			_ = r.setHandoffError(context.Background(), id, runAttempt, "handoff_outcome_uncertain")
			return HandoffStatus{}, ErrHandoffUnknown
		}
	}
	return r.resumeReceiveWithRun(ctx, id, token, runAttempt, bind)
}

func (r *Runtime) ensureTargetRun(ctx context.Context, id, token, runAttempt, digest string) error {
	return r.update(ctx, func(s *runtimeState) error {
		h := s.Handoffs[id]
		if !ticketMatches(h, token, r.now()) || h.RunAttempt != runAttempt || h.CredentialDigest != digest || h.Role != "target" || h.ReceiveRef == "" || h.Phase != "receiving" && h.Phase != "groups_pending" {
			return ErrHandoffUnknown
		}
		return nil
	})
}

// ResumeReceiveHandoff reconciles a saved target record after a crash or lost
// response; it accepts no credential body and performs no refresh.
func (r *Runtime) ResumeReceiveHandoff(ctx context.Context, id, token string, bind HandoffBindGroups) (HandoffStatus, error) {
	if err := r.start(); err != nil {
		return HandoffStatus{}, err
	}
	defer r.end()
	unlock, err := r.lockHandoffIO(ctx)
	if err != nil {
		return HandoffStatus{}, err
	}
	defer unlock()
	if bind == nil || !validHandoffID(id) || !validHandoffToken(token) {
		return HandoffStatus{}, ErrHandoffTicket
	}
	runAttempt, err := randomID("handoff_resume_")
	if err != nil {
		return HandoffStatus{}, err
	}
	err = r.update(ctx, func(s *runtimeState) error {
		h := s.Handoffs[id]
		if !ticketMatches(h, token, r.now()) || h.Role != "target" {
			return ErrHandoffTicket
		}
		if h.RewardLedgerVersion != 1 {
			return ErrHandoffUnknown
		}
		if h.Phase == "received_pending" || h.Phase == "complete" {
			return nil
		}
		if h.Phase != "receiving" && h.Phase != "groups_pending" || h.TargetAccountID == "" || h.ReceiveRef == "" {
			return ErrHandoffUnknown
		}
		if h.RunAttempt != "" && r.now().Before(h.RunDeadline) {
			return ErrBusy
		}
		h.RunAttempt = runAttempt
		h.RunDeadline = r.now().Add(handoffRunTTL)
		return nil
	})
	if err != nil {
		return HandoffStatus{}, err
	}
	if status, statusErr := r.GetHandoff(ctx, id); statusErr == nil && (status.Phase == "received_pending" || status.Phase == "complete") {
		return status, nil
	}
	defer r.releaseHandoffRun(id, runAttempt)
	return r.resumeReceiveWithRun(ctx, id, token, runAttempt, bind)
}

func (r *Runtime) resumeReceiveWithRun(ctx context.Context, id, token, runAttempt string, bind HandoffBindGroups) (HandoffStatus, error) {
	s, err := r.view(ctx)
	if err != nil {
		return HandoffStatus{}, err
	}
	h := s.Handoffs[id]
	if !ticketMatches(h, token, r.now()) || h.RunAttempt != runAttempt || h.Role != "target" || h.ReceiveRef == "" || h.CredentialDigest == "" || h.RewardLedgerVersion != 1 {
		return HandoffStatus{}, ErrHandoffUnknown
	}
	if h.Phase == "received_pending" || h.Phase == "complete" {
		return copyHandoff(h), nil
	}
	record, loadErr := r.opts.Secrets.Load(ctx, h.ReceiveRef)
	if loadErr != nil || record.Version != 1 || record.Generation != 1 || record.AttemptID != h.ReceiveAttempt {
		_ = r.setHandoffError(context.Background(), id, runAttempt, "handoff_outcome_uncertain")
		return HandoffStatus{}, ErrHandoffUnknown
	}
	credential, err := decodeCredential(record)
	if err != nil || validateHandoffCredential(credential, r.now()) != nil {
		_ = r.setHandoffError(context.Background(), id, runAttempt, "target_identity_unverified")
		return HandoffStatus{}, ErrCredential
	}
	digest, err := handoffCredentialDigest(credential)
	if err != nil || digest != h.CredentialDigest {
		_ = r.setHandoffError(context.Background(), id, runAttempt, "target_identity_unverified")
		return HandoffStatus{}, ErrCredential
	}
	protocol, err := r.protocol(ctx, h.TargetAccountID, "handoff-identity")
	if err != nil {
		return HandoffStatus{}, err
	}
	verified, err := protocol.VerifySubject(ctx, credential)
	if err != nil || !validVerifiedSubject(verified) || !equalSubject(verified, h.Subject) {
		_ = r.setHandoffError(context.Background(), id, runAttempt, "target_identity_unverified")
		return HandoffStatus{}, ErrCredential
	}
	if err := r.setHandoffPhase(ctx, id, runAttempt, "groups_pending", ""); err != nil {
		return HandoffStatus{}, err
	}
	if err := bind(ctx, h.TargetAccountID, append([]string{}, h.Groups...)); err != nil {
		_ = r.setHandoffError(context.Background(), id, runAttempt, "target_group_binding_failed")
		return HandoffStatus{}, errors.Join(ErrHandoffUnknown, err)
	}
	var status HandoffStatus
	err = r.update(ctx, func(state *runtimeState) error {
		current := state.Handoffs[id]
		a := state.Accounts[h.TargetAccountID]
		if !ticketMatches(current, token, r.now()) || current.RunAttempt != runAttempt || current.CredentialDigest != digest || current.Phase != "groups_pending" || a == nil || a.DeletedAt != nil || a.Handoff == nil || a.Handoff.ID != id || a.Handoff.Role != "target" || a.CredentialRef != h.ReceiveRef || a.Generation != 1 {
			return ErrHandoffUnknown
		}
		if a.CommittedAttempt != "" && a.CommittedAttempt != h.ReceiveAttempt {
			return ErrHandoffUnknown
		}
		if err := inheritDeletedEntitlements(state, a, r.now()); err != nil {
			return err
		}
		a.CommittedAttempt = h.ReceiveAttempt
		a.ExpiresAt = credential.ExpiresAt
		a.State = "handoff_pending"
		a.Enabled = false
		a.Handoff.Phase = "received_pending"
		current.Phase = "received_pending"
		current.State = "pending"
		current.TargetAccountID = a.ID
		current.AccountID = a.ID
		current.SourceRetired = false
		current.ErrorCode = ""
		current.UpdatedAt = r.now()
		status = copyHandoff(current)
		return nil
	})
	if err != nil {
		return HandoffStatus{}, err
	}
	return status, nil
}

func (r *Runtime) setHandoffError(ctx context.Context, id, runAttempt, code string) error {
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if !validHandoffErrorCode(code) {
		return ErrUnavailable
	}
	return r.update(bounded, func(s *runtimeState) error {
		h := s.Handoffs[id]
		if h == nil || h.RunAttempt != runAttempt {
			return ErrHandoffUnknown
		}
		h.ErrorCode = code
		h.UpdatedAt = r.now()
		return nil
	})
}

func (r *Runtime) setHandoffPhase(ctx context.Context, id, runAttempt, phase, errorCode string) error {
	if !validHandoffErrorCode(errorCode) {
		return ErrUnavailable
	}
	return r.update(ctx, func(s *runtimeState) error {
		h := s.Handoffs[id]
		if h == nil || h.RunAttempt != runAttempt {
			return ErrHandoffUnknown
		}
		h.Phase = phase
		h.State = "pending"
		h.ErrorCode = errorCode
		h.UpdatedAt = r.now()
		if a := s.Accounts[h.TargetAccountID]; a != nil && a.Handoff != nil && a.Handoff.ID == id {
			a.Handoff.Phase = phase
		}
		return nil
	})
}

// FinalizeReceiveHandoff activates only the metadata publication. The account
// remains disabled until a separate administrator Update explicitly enables it.
func (r *Runtime) FinalizeReceiveHandoff(ctx context.Context, id, token string, commit HandoffCommit, bind HandoffBindGroups) (HandoffStatus, error) {
	if err := r.start(); err != nil {
		return HandoffStatus{}, err
	}
	defer r.end()
	unlock, err := r.lockHandoffIO(ctx)
	if err != nil {
		return HandoffStatus{}, err
	}
	defer unlock()
	if bind == nil || !validHandoffID(id) || !validHandoffToken(token) || !validTokenHash(commit.OriginID) || commit.SourceGeneration == 0 || commit.SourceAccountID == "" || commit.TargetAccountID == "" || commit.RetirementID == "" || len(commit.RetirementID) > 100 {
		return HandoffStatus{}, ErrHandoffTicket
	}
	var output HandoffStatus
	err = r.update(ctx, func(s *runtimeState) error {
		h := s.Handoffs[id]
		if !ticketMatches(h, token, r.now()) || h.Role != "target" {
			return ErrHandoffTicket
		}
		if h.RewardLedgerVersion != 1 {
			return ErrHandoffUnknown
		}
		if h.Phase == "complete" {
			if h.OriginID == commit.OriginID && h.SourceAccountID == commit.SourceAccountID && h.SourceGeneration == commit.SourceGeneration && h.TargetAccountID == commit.TargetAccountID && h.RetirementID == commit.RetirementID && h.SourceRetired {
				output = copyHandoff(h)
				return nil
			}
			return ErrHandoffUnknown
		}
		if h.Phase != "received_pending" || h.OriginID != commit.OriginID || h.SourceAccountID != commit.SourceAccountID || h.SourceGeneration != commit.SourceGeneration || h.TargetAccountID != commit.TargetAccountID || h.RetirementID != "" && h.RetirementID != commit.RetirementID {
			return ErrHandoffUnknown
		}
		// Groups were durably bound before received_pending was published.
		// Finalize has no external group write: duplicate/delayed commits may
		// never overwrite an administrator's later groups or enable action.
		a := s.Accounts[h.TargetAccountID]
		if a == nil || a.DeletedAt != nil || a.Handoff == nil || a.Handoff.ID != id || a.CredentialRef != h.ReceiveRef || a.CommittedAttempt != h.ReceiveAttempt || a.Generation != 1 {
			return ErrHandoffUnknown
		}
		a.Enabled = false
		a.State = "ready"
		a.Handoff.Phase = "complete"
		h.RetirementID = commit.RetirementID
		h.SourceRetired = true
		h.Phase = "complete"
		h.State = "complete"
		h.ErrorCode = ""
		h.UpdatedAt = r.now()
		output = copyHandoff(h)
		return nil
	})
	if err != nil {
		return HandoffStatus{}, err
	}
	return output, nil
}
