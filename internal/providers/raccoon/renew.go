package raccoon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const RefreshPath = "/api/web/auth/v1/refresh"

func validRefreshToken(s string) bool {
	return len(s) <= 24576 && strings.IndexFunc(s, func(r rune) bool { return r < 33 || r > 126 }) < 0
}

// Renew exchanges the refresh token once. Never send the access token in its
// place. A lost response cannot safely be retried with a single-use token.
func (c Client) Renew(ctx context.Context, id string) (Credential, error) {
	old := c.Credential
	if old.RefreshToken == "" || !validRefreshToken(old.RefreshToken) || old.AccessToken == old.RefreshToken {
		return Credential{}, Fail(409, "refresh_unavailable")
	}
	body, _ := json.Marshal(map[string]string{"refresh_token": old.RefreshToken})
	var reply struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	if err := c.readBody(ctx, RefreshPath, body, &reply); err != nil {
		return Credential{}, err
	}
	next := old
	next.AccessToken = strings.TrimPrefix(reply.Access, "Bearer ")
	// An omitted or echoed token is not proof that it can be spent again.
	next.RefreshToken = strings.TrimPrefix(reply.Refresh, "Bearer ")
	if next.RefreshToken == old.RefreshToken {
		next.RefreshToken = ""
	}
	// A refresh-only rotation cannot restore access, even when the old
	// access JWT has already expired. Persist its successor for reconciliation.
	if reply.Access == "" && next.RefreshToken != "" {
		next.AccessToken = old.AccessToken
	}
	subject, _, err := next.Identity(time.Now())
	unchangedExpired := next.AccessToken == old.AccessToken && errors.Is(err, ErrExpired)
	if err != nil && !unchangedExpired || subject != id || next.AccessToken == next.RefreshToken || next.AccessToken == old.RefreshToken || next.RefreshToken == old.AccessToken {
		return Credential{}, Fail(502, "invalid_refresh_identity")
	}
	if next.AccessToken == old.AccessToken && next.RefreshToken == "" {
		return Credential{}, Fail(409, "refresh_unchanged")
	}
	return next, nil
}
