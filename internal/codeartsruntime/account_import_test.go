package codeartsruntime

import (
	"context"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"workbuddy2api/internal/providers/codearts"
)

func runtimeImportJSON(t *testing.T, now time.Time) []byte {
	t.Helper()
	x, y := elliptic.P256().ScalarBaseMult([]byte{1})
	enc := base64.RawURLEncoding.EncodeToString
	d := make([]byte, 32)
	d[31] = 1
	verifier := strings.Repeat("a", 43)
	digest := sha256.Sum256([]byte(verifier))
	raw, err := json.Marshal(map[string]any{
		"format": "agent2api-account", "provider": "codearts", "id": "untrusted-source-id", "name": "imported synthetic", "login_type": "WEB",
		"access_key_id": "SYNTHETIC_AK", "secret_access_key": "SYNTHETIC_SK", "security_token": "SYNTHETIC_STS", "refresh_token": "SYNTHETIC_REFRESH",
		"expiration": now.Add(time.Hour).Format(time.RFC3339), "enabled": true, "models": []string{"untrusted-model"},
		"oauth_context": map[string]any{"dpop_key_pair": map[string]any{"private_key_jwk": codearts.PrivateJWK{Kty: "EC", Crv: "P-256", X: enc(x.FillBytes(make([]byte, 32))), Y: enc(y.FillBytes(make([]byte, 32))), D: enc(d)}},
			"pkce_pair": map[string]string{"code_verifier": verifier, "code_challenge": enc(digest[:]), "code_challenge_method": "SHA-256"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestAccountFileImportVerifiedDisabledAndIdempotent(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	raw := runtimeImportJSON(t, p.now)
	account, err := r.ImportAccount(context.Background(), raw)
	if err != nil || account.Enabled || account.State != "ready" || account.ID == "untrusted-source-id" || account.Subject != p.subject.Subject || len(account.ManualModels) != 0 || p.refreshes.Load() != 0 || p.chats.Load() != 0 {
		t.Fatalf("import state invalid: %v", err)
	}
	for _, secret := range []string{"SYNTHETIC_AK", "SYNTHETIC_SK", "SYNTHETIC_STS", "SYNTHETIC_REFRESH"} {
		if strings.Contains(string(a.raw), secret) {
			t.Fatal("authority contains a secret")
		}
	}
	again, err := r.ImportAccount(context.Background(), raw)
	if err != nil || again.ID != account.ID || len(s.values) != 1 {
		t.Fatalf("identical retry: %v", err)
	}
	if err := r.SetEnabled(context.Background(), account.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ImportAccount(context.Background(), raw); !errors.Is(err, ErrDuplicate) {
		t.Fatal("import replaced an enabled account")
	}
}

func TestAccountFileImportRejectsIdentityFailureAndExistingOAuth(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	p.verifyError = errors.New("synthetic verification failure")
	if _, err := r.ImportAccount(context.Background(), runtimeImportJSON(t, p.now)); !errors.Is(err, ErrLogin) || len(s.values) != 0 {
		t.Fatal("unverified credential was installed")
	}
	if accounts, err := r.List(context.Background()); err != nil || len(accounts) != 0 {
		t.Fatal("unverified identity entered the authority")
	}
	p.verifyError = nil
	seedAccount(t, r, p, "ca_oauth_existing", false)
	if err := r.update(context.Background(), func(s *runtimeState) error {
		s.Accounts["ca_oauth_existing"].Subject, s.Accounts["ca_oauth_existing"].Scope = p.subject.Subject, p.subject.Scope
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ImportAccount(context.Background(), runtimeImportJSON(t, p.now)); !errors.Is(err, ErrDuplicate) {
		t.Fatal("file import overwrote OAuth credentials")
	}
}

func TestAccountFileImportRecoversAmbiguousSecureSave(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	s.saveAfterError = true
	account, err := r.ImportAccount(context.Background(), runtimeImportJSON(t, p.now))
	if !errors.Is(err, ErrCredential) || account.ID == "" || account.Enabled {
		t.Fatalf("save uncertainty was claimed successful: %v", err)
	}
	again, err := r.ImportAccount(context.Background(), runtimeImportJSON(t, p.now))
	if err != nil || again.ID != account.ID || again.State != "ready" || again.Enabled || len(s.values) != 1 {
		t.Fatalf("ambiguous save not reconciled: %v", err)
	}
}

func TestAccountFileImportRecoversAuthorityCommitFailure(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	failed := false
	a.failCommit = func(raw json.RawMessage) bool {
		if !failed && strings.Contains(string(raw), `"committed_attempt":"import_`) {
			failed = true
			return true
		}
		return false
	}
	account, err := r.ImportAccount(context.Background(), runtimeImportJSON(t, p.now))
	if err == nil || account.ID == "" || len(s.values) != 1 {
		t.Fatal("commit failure lost recoverable identity")
	}
	again, err := r.ImportAccount(context.Background(), runtimeImportJSON(t, p.now))
	if err != nil || again.ID != account.ID || again.Enabled || again.State != "ready" {
		t.Fatalf("commit retry failed: %v", err)
	}
}

func TestAccountFileImportConcurrentIdentityUniqueness(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	raw := runtimeImportJSON(t, p.now)
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = r.ImportAccount(context.Background(), raw) }()
	}
	wg.Wait()
	accounts, err := r.List(context.Background())
	if err != nil || len(accounts) != 1 || accounts[0].Enabled || len(s.values) != 1 {
		t.Fatal("concurrent imports created duplicate identities")
	}
}

func TestAccountFileImportRefreshRetainsIdentityRequirement(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	account, err := r.ImportAccount(context.Background(), runtimeImportJSON(t, p.now))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.SetEnabled(context.Background(), account.ID, true); err != nil {
		t.Fatal(err)
	}
	p.refresh = func(context.Context, codearts.Credential) (codearts.Credential, error) {
		// A fresh protocol result must not drop the persisted import restriction.
		return p.credential, nil
	}
	for generation := uint64(1); generation <= 2; generation++ {
		if err := r.update(context.Background(), func(s *runtimeState) error {
			s.Accounts[account.ID].RefreshRequired = s.Accounts[account.ID].Generation
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := r.refresh(context.Background(), account.ID); err != nil {
			t.Fatal(err)
		}
		state, _ := r.view(context.Background())
		current := state.Accounts[account.ID]
		record, _ := s.Load(context.Background(), current.CredentialRef)
		c, err := decodeCredential(record)
		if err != nil || !c.VerifyRefreshIdentity || current.Generation != generation+1 || current.Subject != p.subject.Subject {
			t.Fatal("refresh lost imported identity requirement")
		}
	}
}

func TestAccountFileImportRefreshRejectsMixedIdentityIncludingRecovery(t *testing.T) {
	for _, field := range []string{"subject", "tenant", "scope", "verification-unavailable", "ambiguous-save"} {
		t.Run(field, func(t *testing.T) {
			a, s, p := fixtures()
			r := testRuntime(t, a, s, p)
			account, err := r.ImportAccount(context.Background(), runtimeImportJSON(t, p.now))
			if err != nil {
				t.Fatal(err)
			}
			if err := r.SetEnabled(context.Background(), account.ID, true); err != nil {
				t.Fatal(err)
			}
			if err := r.update(context.Background(), func(s *runtimeState) error {
				s.Accounts[account.ID].RefreshRequired = s.Accounts[account.ID].Generation
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			original := p.subject
			switch field {
			case "tenant":
				p.subject.Tenant = "another-tenant"
			case "scope":
				p.subject.Scope = "another-scope"
			case "verification-unavailable":
				p.verifyError = errors.New("synthetic lookup unavailable")
			default:
				p.subject.Subject = "another-principal"
			}
			if field == "ambiguous-save" {
				s.saveAfterError = true
			}
			if err := r.refresh(context.Background(), account.ID); !errors.Is(err, ErrRefreshUncertain) {
				t.Fatalf("mixed identity published: %v", err)
			}
			for range 2 {
				if err := r.refresh(context.Background(), account.ID); !errors.Is(err, ErrRefreshUncertain) {
					t.Fatal("recovery published an unverified target")
				}
			}
			state, _ := r.view(context.Background())
			current := state.Accounts[account.ID]
			if current.Generation != 1 || current.Subject != original.Subject || current.Refresh == nil || current.State != "refresh_uncertain" || p.refreshes.Load() != 1 || len(s.values) != 2 {
				t.Fatal("identity failure lost the fenced target or replayed refresh")
			}
			// Recovery can publish the durable target once STS confirms the same
			// identity, without consuming the original refresh token a second time.
			p.subject, p.verifyError = original, nil
			if err := r.refresh(context.Background(), account.ID); err != nil {
				t.Fatal(err)
			}
			state, _ = r.view(context.Background())
			if state.Accounts[account.ID].Generation != 2 || state.Accounts[account.ID].Refresh != nil || p.refreshes.Load() != 1 {
				t.Fatal("verified target recovery repeated a one-use exchange")
			}
		})
	}
}
