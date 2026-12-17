package codearts

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const responseLimit = 1 << 20

func New(cfg Config) (*Client, error) {
	e := Endpoints{
		AuthorizeURL: DefaultAuthorizeURL, TokenURL: DefaultTokenURL, ChatURL: DefaultChatURL, IdentityURL: DefaultIdentityURL,
		AgentListURL: DefaultAgentListURL, AgentDetailURL: DefaultAgentDetailURL,
		BuiltinModelsURL: DefaultBuiltinModelsURL, BenefitConfigURL: DefaultBenefitConfigURL,
		StatisticsURL: DefaultStatisticsURL, ActivitiesURL: DefaultActivitiesURL,
		ActivityClaimURL: DefaultActivityClaimURL, ActivityConfirmURL: DefaultActivityConfirmURL, BenefitClaimURL: DefaultBenefitClaimURL,
	}
	for _, item := range []struct {
		override string
		target   *string
	}{
		{cfg.Endpoints.AuthorizeURL, &e.AuthorizeURL}, {cfg.Endpoints.TokenURL, &e.TokenURL},
		{cfg.Endpoints.ChatURL, &e.ChatURL}, {cfg.Endpoints.IdentityURL, &e.IdentityURL},
		{cfg.Endpoints.AgentListURL, &e.AgentListURL}, {cfg.Endpoints.AgentDetailURL, &e.AgentDetailURL},
		{cfg.Endpoints.BuiltinModelsURL, &e.BuiltinModelsURL}, {cfg.Endpoints.BenefitConfigURL, &e.BenefitConfigURL},
		{cfg.Endpoints.StatisticsURL, &e.StatisticsURL}, {cfg.Endpoints.ActivitiesURL, &e.ActivitiesURL},
		{cfg.Endpoints.ActivityClaimURL, &e.ActivityClaimURL}, {cfg.Endpoints.ActivityConfirmURL, &e.ActivityConfirmURL},
		{cfg.Endpoints.BenefitClaimURL, &e.BenefitClaimURL},
	} {
		if item.override == "" {
			continue
		}
		u, err := url.Parse(item.override)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
			u.Fragment != "" || u.RawQuery != "" || !isLoopback(u.Hostname()) {
			return nil, localError(KindInvalidRequest)
		}
		*item.target = u.String()
	}
	transport := cfg.HTTPClient
	if transport == nil {
		transport = &http.Client{Timeout: 0}
	}
	clone := *transport
	// A proxy/transport may be shared with another provider, but its cookie
	// jar is not part of CodeArts authentication and must not cross this boundary.
	clone.Jar = nil
	// A redirect must never forward AK/SK signatures, STS tokens or a refresh
	// form to another host. This applies even to a caller-supplied client.
	clone.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	limit := cfg.PreflightLimit
	if limit == 0 {
		limit = 256 << 10
	}
	if limit < 1024 || limit > 2<<20 {
		return nil, localError(KindInvalidRequest)
	}
	timeout := cfg.PreflightTimeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	if timeout < 0 {
		return nil, localError(KindInvalidRequest)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Client{http: &clone, endpoints: e, now: now, preflightLimit: limit, preflightTimeout: timeout, beforeModelRequest: cfg.BeforeModelRequest}, nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (c *Client) do(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		// net/url errors contain request URLs and can contain credentials.
		return nil, &Error{Kind: KindTransport, Action: ActionUnknown, Scope: ScopeRequest, UnknownResult: true}
	}
	return resp, nil
}

func readBounded(body io.Reader, limit int) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, int64(limit)+1))
	if err != nil {
		return nil, localError(KindProtocol)
	}
	if len(data) > limit {
		return nil, localError(KindProtocol)
	}
	return data, nil
}

// readResponseBounded limits both bytes and time for non-stream response
// prefixes. Closing an http.Response body interrupts the pending network read.
func (c *Client) readResponseBounded(ctx context.Context, body io.ReadCloser, limit int) ([]byte, error) {
	type result struct {
		data []byte
		err  error
	}
	finished := make(chan result, 1)
	go func() { data, err := readBounded(body, limit); finished <- result{data, err} }()
	timer := time.NewTimer(c.preflightTimeout)
	defer timer.Stop()
	select {
	case got := <-finished:
		return got.data, got.err
	case <-ctx.Done():
		_ = body.Close()
		return nil, localError(KindCanceled)
	case <-timer.C:
		_ = body.Close()
		return nil, &Error{Kind: KindTimeout, Action: ActionWait, Scope: ScopeRequest}
	}
}

func (c *Client) VerifySubject(ctx context.Context, cred Credential) (VerifiedSubject, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoints.IdentityURL, nil)
	if err != nil {
		return VerifiedSubject{}, localError(KindInvalidRequest)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Auth-Token", cred.SecurityToken)
	if err := signRequest(req, nil, cred, c.now()); err != nil {
		return VerifiedSubject{}, err
	}
	resp, err := c.do(req)
	if err != nil {
		return VerifiedSubject{}, err
	}
	defer resp.Body.Close()
	body, err := readBounded(resp.Body, responseLimit)
	if err != nil {
		return VerifiedSubject{}, err
	}
	if failure := responseError(resp.StatusCode, body); failure != nil {
		return VerifiedSubject{}, failure
	}
	var identity struct {
		AccountID   string `json:"account_id"`
		PrincipalID string `json:"principal_id"`
	}
	if json.Unmarshal(body, &identity) != nil || identity.AccountID == "" || identity.PrincipalID == "" {
		return VerifiedSubject{}, localError(KindIdentityUnverified)
	}
	// Scope is the fixed regional STS authority, not an unverified token claim.
	return VerifiedSubject{Subject: identity.PrincipalID, Tenant: identity.AccountID, Scope: "sts.cn-north-4.myhuaweicloud.com"}, nil
}
