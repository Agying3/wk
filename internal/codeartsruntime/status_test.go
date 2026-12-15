package codeartsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/providers/codearts"
)

func TestStateViewProjectsAuthoritativeLeasesAndSafeDiagnostics(t *testing.T) {
	a, secrets, p := fixtures()
	r := testRuntime(t, a, secrets, p)
	seedAccount(t, r, p, "ca_status", false)
	err := r.update(context.Background(), func(s *runtimeState) error {
		account := s.Accounts["ca_status"]
		account.NextAllowed = p.now.Add(time.Minute)
		account.LastFailure = &codearts.Error{Kind: codearts.KindRateLimit, HTTPStatus: 429, Code: "opaque-private-response", Scope: codearts.ScopeAccount, Action: codearts.ActionWait}
		account.RefreshFailure = &codearts.Error{Kind: codearts.KindAuthExpired, HTTPStatus: 401, Code: "another-private-response", Scope: codearts.ScopeAccount, Action: codearts.ActionRefresh}
		account.RefreshRequired = account.Generation
		account.ModelBlocked = map[string]bool{"blocked-model": true, "not-blocked": false}
		s.Leases["live"] = leaseRecord{ID: "live", AccountID: "ca_status", ExpiresAt: p.now.Add(time.Minute)}
		s.Leases["expired"] = leaseRecord{ID: "expired", AccountID: "ca_status", ExpiresAt: p.now.Add(-time.Minute)}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := r.StateView(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("view: %v %#v", err, rows)
	}
	v := rows[0]
	if v.InFlight != 1 || v.Availability != "cooldown" || v.CredentialStatus != "ready" || v.RefreshStatus != "required" || len(v.BlockedModels) != 1 || v.BlockedModels[0] != "blocked-model" {
		t.Fatalf("projection: %#v", v)
	}
	raw, _ := json.Marshal([]*StatusError{v.LastError, v.RefreshError})
	if strings.Contains(string(raw), "private") || strings.Contains(string(raw), "response") || !strings.Contains(string(raw), "auth_expired") {
		t.Fatalf("unsafe diagnostics: %s", raw)
	}
	if p.refreshes.Load() != 0 || p.chats.Load() != 0 {
		t.Fatal("read-only projection called provider")
	}
}

func TestClearCooldownPreservesCredentialQuotaAndModelFacts(t *testing.T) {
	for _, kind := range []codearts.ErrorKind{codearts.KindQueue, codearts.KindRateLimit, codearts.KindFunds, codearts.KindDailyQuota, codearts.KindAuthExpired} {
		t.Run(string(kind), func(t *testing.T) {
			a, secrets, p := fixtures()
			r := testRuntime(t, a, secrets, p)
			seedAccount(t, r, p, "ca_cooldown", false)
			if err := r.update(context.Background(), func(s *runtimeState) error {
				record := s.Accounts["ca_cooldown"]
				record.Enabled = false
				record.State = "refresh_uncertain"
				record.NextAllowed = p.now.Add(time.Hour)
				record.LastFailure = &codearts.Error{Kind: kind}
				record.ModelBlocked = map[string]bool{"shared-model": true}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := r.ClearCooldown(context.Background(), "ca_cooldown"); err != nil {
				t.Fatal(err)
			}
			state, err := r.view(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			record := state.Accounts["ca_cooldown"]
			cleared := kind == codearts.KindQueue || kind == codearts.KindRateLimit
			if record.NextAllowed.IsZero() != cleared || record.Enabled || record.State != "refresh_uncertain" || !record.ModelBlocked["shared-model"] || record.LastFailure.Kind != kind {
				t.Fatalf("facts changed: %#v", record)
			}
		})
	}
}

func TestDeleteRefusesActiveAuthoritativeLease(t *testing.T) {
	a, secrets, p := fixtures()
	r := testRuntime(t, a, secrets, p)
	seedAccount(t, r, p, "ca_delete_live", false)
	if err := r.update(context.Background(), func(s *runtimeState) error {
		s.Leases["live"] = leaseRecord{ID: "live", AccountID: "ca_delete_live", ExpiresAt: p.now.Add(time.Minute)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(context.Background(), "ca_delete_live"); !errors.Is(err, ErrBusy) {
		t.Fatalf("delete=%v", err)
	}
	account, err := r.Get(context.Background(), "ca_delete_live")
	if err != nil || !account.Enabled {
		t.Fatalf("busy deletion modified account: %#v %v", account, err)
	}
	if err := r.update(context.Background(), func(s *runtimeState) error { delete(s.Leases, "live"); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(context.Background(), "ca_delete_live"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Get(context.Background(), "ca_delete_live"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted account remains: %v", err)
	}
}
