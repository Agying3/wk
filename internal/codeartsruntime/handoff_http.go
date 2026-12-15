package codeartsruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// MaxHandoffReceiveBytes bounds the complete credential bundle and the at most
// 1000 whitelisted reward guards. Other peer RPCs retain their smaller limits.
const MaxHandoffReceiveBytes = 512 << 10

// HTTPHandoffPeer is the production adapter for a separate WorkBuddy instance.
// The token travels only in Authorization; credentials travel only in the
// authenticated TLS POST body. Redirects and response bodies are never exposed.
type HTTPHandoffPeer struct {
	base   string
	client *http.Client
}

func NewHTTPHandoffPeer(base string, client *http.Client) (*HTTPHandoffPeer, error) {
	canonical, err := validateHandoffURL(base)
	if err != nil {
		return nil, ErrHandoffTicket
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	} else {
		copy := *client
		if copy.Timeout == 0 || copy.Timeout > 2*time.Minute {
			copy.Timeout = 30 * time.Second
		}
		client = &copy
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &HTTPHandoffPeer{base: canonical, client: client}, nil
}

func (p *HTTPHandoffPeer) endpoint(id, suffix string) (string, error) {
	if p == nil || !validHandoffID(id) {
		return "", ErrHandoffTicket
	}
	base, err := url.Parse(p.base)
	if err != nil {
		return "", ErrHandoffTicket
	}
	base.Path = "/admin/providers/codearts/handoffs/" + id + "/" + suffix
	base.RawPath = ""
	base.RawQuery = ""
	base.ForceQuery = false
	base.Fragment = ""
	return base.String(), nil
}

func (p *HTTPHandoffPeer) do(ctx context.Context, method, id, suffix, token string, payload any) (HandoffStatus, error) {
	endpoint, err := p.endpoint(id, suffix)
	if err != nil || !validHandoffToken(token) {
		return HandoffStatus{}, ErrHandoffTicket
	}
	var body io.Reader
	if payload != nil {
		encoded, marshalErr := json.Marshal(payload)
		limit := 128 << 10
		if suffix == "receive" {
			limit = MaxHandoffReceiveBytes
		}
		if marshalErr != nil || len(encoded) > limit {
			return HandoffStatus{}, ErrHandoff
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return HandoffStatus{}, ErrHandoffTicket
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-store")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.client.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return HandoffStatus{}, ErrHandoffUnknown
		}
		return HandoffStatus{}, ErrHandoffUnknown
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return HandoffStatus{}, ErrHandoffTicket
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			return HandoffStatus{}, ErrBusy
		}
		return HandoffStatus{}, ErrHandoffUnknown
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, (128<<10)+1))
	if readErr != nil || len(raw) > 128<<10 {
		return HandoffStatus{}, ErrHandoffUnknown
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var status HandoffStatus
	if err := decoder.Decode(&status); err != nil {
		return HandoffStatus{}, ErrHandoffUnknown
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return HandoffStatus{}, ErrHandoffUnknown
	}
	if status.HandoffID != id || status.Role != "target" || !validHandoffID(status.HandoffID) || len(status.Groups) == 0 || len(status.Groups) > 64 || status.State == "" || status.Phase == "" {
		return HandoffStatus{}, ErrHandoffUnknown
	}
	return status, nil
}

func (p *HTTPHandoffPeer) Status(ctx context.Context, id, token string) (HandoffStatus, error) {
	return p.do(ctx, http.MethodGet, id, "peer-status", token, nil)
}

func (p *HTTPHandoffPeer) Receive(ctx context.Context, id, token string, bundle HandoffBundle) (HandoffStatus, error) {
	return p.do(ctx, http.MethodPost, id, "receive", token, bundle)
}

func (p *HTTPHandoffPeer) Resume(ctx context.Context, id, token string) (HandoffStatus, error) {
	return p.do(ctx, http.MethodPost, id, "resume", token, map[string]any{})
}

func (p *HTTPHandoffPeer) Finalize(ctx context.Context, id, token string, commit HandoffCommit) (HandoffStatus, error) {
	return p.do(ctx, http.MethodPost, id, "finalize", token, commit)
}

func (p *HTTPHandoffPeer) Revoke(ctx context.Context, id, token string, revocation HandoffRevocation) (HandoffStatus, error) {
	return p.do(ctx, http.MethodPost, id, "revoke", token, revocation)
}

func bearerTicket(header string) (string, bool) {
	if !strings.HasPrefix(header, "Bearer ") {
		return "", false
	}
	token := strings.TrimPrefix(header, "Bearer ")
	return token, validHandoffToken(token)
}
