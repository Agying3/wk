package codeartsruntime

import (
	"context"
	"errors"
	"testing"
)

func TestCodeArtsMetadataAuthorizationBindsOnlyVerifiedSubject(t *testing.T) {
	a, s, p := fixtures()
	r := testRuntime(t, a, s, p)
	ctx := context.Background()
	staged, e := r.StageMetadata(ctx, "portable label", []string{"manual"}, "ca_source")
	if e != nil {
		t.Fatal(e)
	}
	login, e := r.BeginMetadataLogin(ctx, staged.ID, "http://127.0.0.1:32123/callback")
	if e != nil {
		t.Fatal(e)
	}
	result, e := r.CompleteLogin(ctx, login.SessionID, "fixture-code", "", nil)
	if e != nil {
		t.Fatal(e)
	}
	account, e := r.Get(ctx, result.AccountID)
	if e != nil {
		t.Fatal(e)
	}
	if account.ID != staged.ID || account.Subject != p.subject.Subject || account.SourceRef != "ca_source" || account.Enabled || account.Label != "portable label" || len(account.ManualModels) != 1 || account.ManualModels[0] != "manual" {
		t.Fatal("metadata lost or trusted as credential identity")
	}
	// An existing valid grant cannot be overwritten by another imported stub.
	another, e := r.StageMetadata(ctx, "second", nil, "ca_source_two")
	if e != nil {
		t.Fatal(e)
	}
	next, e := r.BeginMetadataLogin(ctx, another.ID, "http://127.0.0.1:32123/callback")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = r.CompleteLogin(ctx, next.SessionID, "new-fixture-code", "", nil); !errors.Is(e, ErrDuplicate) {
		t.Fatalf("valid grant overwritten: %v", e)
	}
	after, _ := r.Get(ctx, staged.ID)
	if after.Generation != account.Generation || after.CredentialRef != account.CredentialRef {
		t.Fatal("duplicate changed the current grant")
	}
}
