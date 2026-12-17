// Package codearts implements the Huawei CodeArts wire protocol. It owns no
// account storage, refresh scheduling, retries, or background requests.
// Protocol details adapted from HITZY2002/codearts2api (MIT); see
// LICENSES/codearts2api-MIT.txt.
package codearts

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

const (
	DefaultClientID           = "codearts-agent"
	DefaultAuthorizeURL       = "https://codearts.huaweicloud.com/portal/authorize"
	DefaultTokenURL           = "https://sts.cn-north-4.myhuaweicloud.com/v1/oauth2/tokens"
	DefaultChatURL            = "https://snap-access.cn-north-4.myhuaweicloud.com/api/v2/chat/completions"
	DefaultIdentityURL        = "https://sts.cn-north-4.myhuaweicloud.com/v5/caller-identity"
	DefaultAgentListURL       = "https://snap-access.cn-north-4.myhuaweicloud.com/v1/agent-center/agents/useragents"
	DefaultAgentDetailURL     = "https://snap-access.cn-north-4.myhuaweicloud.com/v1/agent-center/agents/detail"
	DefaultBuiltinModelsURL   = "https://snap-access.cn-north-4.myhuaweicloud.com/v1/model/builtin"
	DefaultBenefitConfigURL   = "https://opengw.developer.huaweicloud.com/api/v1/gateway/config"
	DefaultStatisticsURL      = "https://snap-access.cn-north-4.myhuaweicloud.com/snap-manager/v1/statistics/plugin"
	DefaultActivitiesURL      = "https://snap-access.cn-north-4.myhuaweicloud.com/v1/ops/delivery"
	DefaultActivityClaimURL   = "https://snap-access.cn-north-4.myhuaweicloud.com/v1/ops/claim"
	DefaultActivityConfirmURL = "https://snap-access.cn-north-4.myhuaweicloud.com/v1/ops/confirm"
	DefaultBenefitClaimURL    = "https://opengw.developer.huaweicloud.com/api/v1/benefit/claim"
)

// PrivateJWK is a P-256 key in RFC 7517 representation. D is secret. The whole
// object belongs in the credential backend, never in account metadata or logs.
type PrivateJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	D   string `json:"d"`
}

func (PrivateJWK) String() string   { return "[redacted CodeArts DPoP key]" }
func (PrivateJWK) GoString() string { return "[redacted CodeArts DPoP key]" }

// Credential is one indivisible refresh generation. Callers must atomically
// store all fields and retain the previous PKCE verifier/client/key on refresh.
type Credential struct {
	AccessKey      string     `json:"access_key"`
	SecretKey      string     `json:"secret_key"`
	SecurityToken  string     `json:"security_token"`
	RefreshToken   string     `json:"refresh_token"`
	ExpiresAt      time.Time  `json:"expires_at"`
	ClientID       string     `json:"client_id"`
	PKCEVerifier   string     `json:"pkce_verifier"`
	DPoPPrivateJWK PrivateJWK `json:"dpop_private_jwk"`
	// Imported exports cannot prove that their refresh token belongs to the
	// verified STS identity. Preserve this requirement across refresh/handoff.
	VerifyRefreshIdentity bool `json:"verify_refresh_identity,omitempty"`
}

func (Credential) String() string   { return "[redacted CodeArts credential]" }
func (Credential) GoString() string { return "[redacted CodeArts credential]" }

// OAuthSession is intentionally ephemeral. Expose only ID, AuthorizeURL and
// ExpiresAt to an administrator; the other fields are protocol secrets.
type OAuthSession struct {
	ID             string     `json:"id"`
	AuthorizeURL   string     `json:"authorize_url"`
	RedirectURI    string     `json:"-"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	ClientID       string     `json:"-"`
	PKCEVerifier   string     `json:"-"`
	DPoPPrivateJWK PrivateJWK `json:"-"`
	TicketID       string     `json:"-"`
	mu             sync.Mutex
	used           bool
	portalSecret   string
}

func (*OAuthSession) String() string   { return "[redacted CodeArts OAuth session]" }
func (*OAuthSession) GoString() string { return "[redacted CodeArts OAuth session]" }

// CallbackContinuationError is an expected first step in the portal flow.
// AuthorizeURL has been restricted to the configured portal origin and ticket.
// It must be returned only to the administrator who owns this OAuth session.
type CallbackContinuationError struct{ AuthorizeURL string }

func (*CallbackContinuationError) Error() string {
	return "codearts: OAuth portal continuation required"
}

// VerifiedSubject is obtained only from an authenticated STS caller-identity
// response. Tenant and Scope are required components of the deduplication key.
type VerifiedSubject struct {
	Subject string `json:"subject"`
	Tenant  string `json:"tenant"`
	Scope   string `json:"scope"`
}

// Endpoints may override production endpoints only with loopback URLs for
// offline tests. Empty fields select the fixed production URL for that field.
type Endpoints struct {
	AuthorizeURL       string
	TokenURL           string
	ChatURL            string
	IdentityURL        string
	AgentListURL       string
	AgentDetailURL     string
	BuiltinModelsURL   string
	BenefitConfigURL   string
	StatisticsURL      string
	ActivitiesURL      string
	ActivityClaimURL   string
	ActivityConfirmURL string
	BenefitClaimURL    string
}

const (
	SourceAgentCenter = "agent-center"
	SourceBuiltin     = "builtin"
	SourceBenefit     = "benefit"
)

// ModelInfo is account-specific discovery metadata, not a claim that a model
// was probed. Benefit selects the signed benefit route for this account only.
type ModelInfo struct {
	ID                 string            `json:"id"`
	Name               string            `json:"name"`
	ContextWindow      int64             `json:"context_window,omitempty"`
	MaxTokens          int64             `json:"max_tokens,omitempty"`
	Benefit            bool              `json:"benefit,omitempty"`
	Capabilities       ModelCapabilities `json:"capabilities"`
	Pricing            *ModelPricing     `json:"pricing,omitempty"`
	MetadataObservedAt time.Time         `json:"metadata_observed_at,omitempty"`
}

// A successful empty Models slice is authoritative. Failed sources have nil
// Models and a safe ErrorCode; consumers must retain their previous snapshot.
type ModelSourceResult struct {
	Source    string      `json:"source"`
	Models    []ModelInfo `json:"models"`
	Success   bool        `json:"success"`
	ErrorCode string      `json:"error_code,omitempty"`
}

type ModelCatalog struct {
	Sources []ModelSourceResult `json:"sources"`
}

type Config struct {
	HTTPClient *http.Client
	Endpoints  Endpoints
	// BeforeModelRequest runs once before signing each individual catalog
	// request, including pagination and agent detail reads.
	BeforeModelRequest func(context.Context) error
	// PreflightLimit caps all buffered SSE bytes, including role-only events.
	PreflightLimit   int
	PreflightTimeout time.Duration
	// Now is optional and exists for deterministic signature/expiry tests.
	Now func() time.Time
}

type Client struct {
	http               *http.Client
	endpoints          Endpoints
	now                func() time.Time
	preflightLimit     int
	preflightTimeout   time.Duration
	beforeModelRequest func(context.Context) error
}

// ChatRequest contains a complete OpenAI-style history and native tools. Model
// must be a configured upstream model ID, without the public provider prefix.
// Options accepts only max_tokens, temperature, top_p, reasoning_effort,
// parallel_tool_calls, stop, seed, presence_penalty and frequency_penalty.
// All JSON is marshalled exactly once, then those final bytes are signed/sent.
type ChatRequest struct {
	Model      string
	Messages   json.RawMessage
	Tools      json.RawMessage
	ToolChoice json.RawMessage
	Options    map[string]json.RawMessage
	ChatID     string
	SessionID  string
	TraceID    string
	Benefit    bool
}

// PreparedChat is the request signed over its final body bytes. Do not mutate
// Request headers, URL or body after preparation. There is no transport retry.
type PreparedChat struct {
	Request *http.Request
}
