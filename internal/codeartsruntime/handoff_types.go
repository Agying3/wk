package codeartsruntime

import (
	"context"
	"fmt"
	"time"

	"workbuddy2api/internal/providers/codearts"
)

type HandoffStatus struct {
	HandoffID           string    `json:"handoff_id"`
	Role                string    `json:"role"`
	State               string    `json:"state"`
	Phase               string    `json:"phase"`
	AccountID           string    `json:"account_id,omitempty"`
	SourceAccountID     string    `json:"source_account_id,omitempty"`
	OriginID            string    `json:"origin_id,omitempty"`
	SourceGeneration    uint64    `json:"source_generation,omitempty"`
	RetirementID        string    `json:"retirement_id,omitempty"`
	TargetAccountID     string    `json:"target_account_id,omitempty"`
	DestinationURL      string    `json:"destination_url,omitempty"`
	Groups              []string  `json:"groups"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
	ExpiresAt           time.Time `json:"expires_at"`
	SourceRetired       bool      `json:"source_retired"`
	CanAbort            bool      `json:"can_abort"`
	CanReclaim          bool      `json:"can_reclaim"`
	CredentialDigest    string    `json:"credential_digest,omitempty"`
	Revoked             bool      `json:"revoked,omitempty"`
	ErrorCode           string    `json:"error_code,omitempty"`
	RewardLedgerVersion int       `json:"reward_ledger_version,omitempty"`
}

// Token is a short-lived scoped capability returned once. It must stay in
// transient memory and never enter logs, URLs, metadata, exports or local files.
type ReceiveTicket struct {
	HandoffID string    `json:"handoff_id"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	State     string    `json:"state"`
}

func (ReceiveTicket) String() string   { return "[redacted CodeArts receive ticket]" }
func (ReceiveTicket) GoString() string { return "[redacted CodeArts receive ticket]" }

type HandoffDestination struct {
	URL       string `json:"destination_url"`
	HandoffID string `json:"handoff_id"`
	Token     string `json:"token"`
}

func (HandoffDestination) String() string   { return "[redacted CodeArts handoff destination]" }
func (HandoffDestination) GoString() string { return "[redacted CodeArts handoff destination]" }

// HandoffBundle is SECRET and may be encoded only into the protected peer POST
// body. It is never persisted in authority metadata or returned from any GET.
// It contains the COMPLETE bound STS/OAuth bundle, not just temporary AK/SK.
type HandoffBundle struct {
	OriginID            string                   `json:"origin_id"`
	SourceAccountID     string                   `json:"source_account_id"`
	SourceGeneration    uint64                   `json:"source_generation"`
	Subject             codearts.VerifiedSubject `json:"subject"`
	Label               string                   `json:"label"`
	ManualModels        []string                 `json:"manual_models"`
	RewardLedger        *HandoffRewardLedger     `json:"reward_ledger"`
	RewardLedgerVersion int                      `json:"reward_ledger_version"`
	Credential          codearts.Credential      `json:"credential"`
}

// HandoffRewardTask contains only the fields needed to prevent reward replay.
// Raw upstream text, old attempt identifiers, balances and automation settings
// are deliberately excluded from authority metadata imported by a peer.
type HandoffRewardTask struct {
	Kind                 string    `json:"kind"`
	CampaignID           int64     `json:"campaign_id,omitempty"`
	Status               string    `json:"status"`
	UpdatedAt            time.Time `json:"updated_at"`
	NextClaimNotBefore   time.Time `json:"next_claim_not_before,omitempty"`
	RequiresConfirmation *bool     `json:"requires_confirmation,omitempty"`
}

type HandoffRewardLedger struct {
	Tasks    map[string]HandoffRewardTask `json:"tasks,omitempty"`
	LastTask *HandoffRewardTask           `json:"last_task,omitempty"`
}

func handoffRewardTask(task RewardTask) HandoffRewardTask {
	out := HandoffRewardTask{Kind: task.Kind, CampaignID: task.CampaignID, Status: task.Status, UpdatedAt: task.UpdatedAt, NextClaimNotBefore: task.NextClaimNotBefore}
	if task.Claim != nil && task.Claim.RequiresConfirmation != nil {
		required := *task.Claim.RequiresConfirmation
		out.RequiresConfirmation = &required
	}
	return out
}

func handoffRewardLedger(state EntitlementState) HandoffRewardLedger {
	out := HandoffRewardLedger{Tasks: make(map[string]HandoffRewardTask, len(state.Tasks))}
	for key, task := range state.Tasks {
		out.Tasks[key] = handoffRewardTask(task)
	}
	if state.LastTask != nil {
		task := handoffRewardTask(*state.LastTask)
		out.LastTask = &task
	}
	return out
}

func receiveRewardTask(task HandoffRewardTask) (RewardTask, error) {
	if task.Kind != "claim" && task.Kind != "confirm" && task.Kind != "benefit" || task.Kind == "benefit" && task.CampaignID != 0 || task.Kind != "benefit" && task.CampaignID <= 0 {
		return RewardTask{}, ErrEntitlements
	}
	switch task.Status {
	case "claimed", "awaiting_confirmation", "verification_required", "unknown", "failed":
	default:
		return RewardTask{}, ErrEntitlements
	}
	if task.Kind == "benefit" && task.RequiresConfirmation != nil || task.Status == "awaiting_confirmation" && (task.RequiresConfirmation == nil || !*task.RequiresConfirmation) {
		return RewardTask{}, ErrEntitlements
	}
	out := RewardTask{Kind: task.Kind, CampaignID: task.CampaignID, Status: task.Status, AttemptID: "handoff", UpdatedAt: task.UpdatedAt, NextClaimNotBefore: task.NextClaimNotBefore}
	if task.RequiresConfirmation != nil {
		required := *task.RequiresConfirmation
		out.Claim = &codearts.ActivityClaim{CampaignID: task.CampaignID, RequiresConfirmation: &required}
	}
	if task.Status == "unknown" {
		out.ErrorCode = "outcome_uncertain"
	} else if task.Status == "failed" {
		out.ErrorCode = "operation_failed"
	}
	return out, nil
}

func receiveRewardLedger(ledger HandoffRewardLedger) (EntitlementState, error) {
	if len(ledger.Tasks) > 1000 {
		return EntitlementState{}, ErrEntitlements
	}
	state := EntitlementState{Status: "unknown", Settings: EntitlementSettings{IntervalSeconds: 3600}, Tasks: make(map[string]RewardTask, len(ledger.Tasks))}
	for key, task := range ledger.Tasks {
		if key != rewardKey(task.Kind, task.CampaignID) {
			return EntitlementState{}, ErrEntitlements
		}
		converted, err := receiveRewardTask(task)
		if err != nil {
			return EntitlementState{}, err
		}
		state.Tasks[key] = converted
	}
	if ledger.LastTask != nil {
		converted, err := receiveRewardTask(*ledger.LastTask)
		if err != nil {
			return EntitlementState{}, err
		}
		state.LastTask = &converted
		key := rewardKey(converted.Kind, converted.CampaignID)
		if _, exists := state.Tasks[key]; !exists {
			if len(state.Tasks) >= 1000 {
				return EntitlementState{}, ErrEntitlements
			}
			state.Tasks[key] = converted
		}
	}
	return state, nil
}

func (HandoffBundle) String() string   { return "[redacted CodeArts credential handoff bundle]" }
func (HandoffBundle) GoString() string { return "[redacted CodeArts credential handoff bundle]" }

type HandoffCommit struct {
	OriginID         string `json:"origin_id"`
	SourceAccountID  string `json:"source_account_id"`
	SourceGeneration uint64 `json:"source_generation"`
	TargetAccountID  string `json:"target_account_id"`
	RetirementID     string `json:"retirement_id"`
}

// HandoffRevocation identifies the exact frozen publication being discarded.
// It contains no credential material and is matched by the cleanup receipt.
type HandoffRevocation struct {
	OriginID         string `json:"origin_id"`
	SourceAccountID  string `json:"source_account_id"`
	SourceGeneration uint64 `json:"source_generation"`
	CredentialDigest string `json:"credential_digest"`
}

// BindGroups runs outside the runtime authority lock. An error prevents a
// prepared receipt and therefore prevents the source from retiring its account.
type HandoffBindGroups func(context.Context, string, []string) error

type HandoffPeer interface {
	Status(context.Context, string, string) (HandoffStatus, error)
	Receive(context.Context, string, string, HandoffBundle) (HandoffStatus, error)
	Resume(context.Context, string, string) (HandoffStatus, error)
	Finalize(context.Context, string, string, HandoffCommit) (HandoffStatus, error)
	Revoke(context.Context, string, string, HandoffRevocation) (HandoffStatus, error)
}

type accountHandoff struct {
	ID    string `json:"id"`
	Role  string `json:"role"`
	Phase string `json:"phase"`
}

type handoffRecord struct {
	HandoffStatus
	TokenHash              string                   `json:"token_hash"`
	SourceCredentialRef    string                   `json:"source_credential_ref,omitempty"`
	SourceCommittedAttempt string                   `json:"source_committed_attempt,omitempty"`
	Subject                codearts.VerifiedSubject `json:"verified_subject"`
	ReceiveAttempt         string                   `json:"receive_attempt,omitempty"`
	ReceiveRef             string                   `json:"receive_ref,omitempty"`
	ResumeEnabled          bool                     `json:"resume_enabled,omitempty"`
	ResumeState            string                   `json:"resume_state,omitempty"`
	RunAttempt             string                   `json:"run_attempt,omitempty"`
	RunDeadline            time.Time                `json:"run_deadline,omitempty"`
	Reclaiming             bool                     `json:"reclaiming,omitempty"`
}

func handoffBlocks(a *accountRecord) bool {
	return a != nil && a.Handoff != nil && (a.Handoff.Role == "source" || a.Handoff.Phase != "complete")
}

func validateHandoffState(s runtimeState) error {
	if len(s.Handoffs) > maxRuntimeHandoffs {
		return ErrAuthority
	}
	for id, h := range s.Handoffs {
		if h == nil || h.HandoffID != id || !validHandoffID(id) || h.Role != "source" && h.Role != "target" || !validTokenHash(h.TokenHash) || !validHandoffPhase(h.Role, h.Phase) || !validHandoffErrorCode(h.ErrorCode) || h.RewardLedgerVersion != 0 && h.RewardLedgerVersion != 1 {
			return ErrAuthority
		}
		if h.OriginID != "" && !validTokenHash(h.OriginID) || h.SourceAccountID != "" && !validCodeArtsAccountID(h.SourceAccountID) || h.TargetAccountID != "" && !validCodeArtsAccountID(h.TargetAccountID) {
			return ErrAuthority
		}
		if h.Role == "source" && !validCodeArtsAccountID(h.SourceAccountID) || h.Role == "target" && h.TargetAccountID != "" && h.TargetAccountID == h.SourceAccountID {
			return ErrAuthority
		}
		if h.Role == "target" && h.TargetAccountID != "" && (h.ReceiveRef != credentialRef(h.TargetAccountID, h.ReceiveAttempt) || h.ReceiveAttempt == "") {
			return ErrAuthority
		}
	}
	for _, a := range s.Accounts {
		if a == nil || a.Handoff == nil {
			continue
		}
		h := s.Handoffs[a.Handoff.ID]
		if h == nil || h.Role != a.Handoff.Role || h.Role == "source" && h.SourceAccountID != a.ID || h.Role == "target" && h.TargetAccountID != a.ID {
			return ErrAuthority
		}
	}
	return nil
}

func validHandoffPhase(role, phase string) bool {
	if role == "source" {
		switch phase {
		case "pausing", "waiting_for_work", "sending", "source_retired", "complete", "aborted":
			return true
		}
	}
	if role == "target" {
		switch phase {
		case "waiting", "receiving", "groups_pending", "received_pending", "revoking", "complete", "aborted":
			return true
		}
	}
	return false
}

func copyHandoff(h *handoffRecord) HandoffStatus {
	out := h.HandoffStatus
	out.Groups = append([]string{}, h.Groups...)
	out.CanAbort = h.Role == "source" && (h.Phase == "pausing" || h.Phase == "waiting_for_work") && !h.SourceRetired
	out.CanReclaim = h.Role == "source" && h.Phase == "sending" && !h.SourceRetired
	if h.ErrorCode != "" {
		out.State = "unknown"
	} else if h.Phase == "complete" {
		out.State = "complete"
	} else if h.Phase == "waiting" {
		out.State = "waiting"
	} else if h.Phase == "aborted" {
		out.State = "aborted"
	} else {
		out.State = "pending"
	}
	return out
}

func (h *handoffRecord) String() string {
	return fmt.Sprintf("CodeArts handoff %s (%s)", h.HandoffID, h.Phase)
}
func (h *handoffRecord) GoString() string { return h.String() }
