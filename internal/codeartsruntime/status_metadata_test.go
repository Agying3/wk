package codeartsruntime

import (
	"context"
	"errors"
	"testing"
)

func TestStageMetadataIdempotentOnlyForMatchingUnverifiedStub(t *testing.T) {
	a, secrets, p := fixtures()
	r := testRuntime(t, a, secrets, p)
	first, err := r.StageMetadata(context.Background(), "metadata", []string{"manual"}, "ca_source")
	if err != nil {
		t.Fatal(err)
	}
	again, err := r.StageMetadata(context.Background(), "metadata", []string{"manual"}, "ca_source")
	if err != nil || first.ID != again.ID {
		t.Fatalf("retry=%#v %v", again, err)
	}
	if first.Enabled || first.Subject != "" || first.ID == "ca_source" || first.State != "pending_credential" {
		t.Fatalf("untrusted metadata became identity: %#v", first)
	}
	if _, err := r.StageMetadata(context.Background(), "changed", []string{"manual"}, "ca_source"); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("conflicting metadata=%v", err)
	}
	secrets.mu.Lock()
	n := len(secrets.values)
	secrets.mu.Unlock()
	if n != 0 || p.refreshes.Load() != 0 {
		t.Fatal("metadata staging touched secrets/provider")
	}
	if err := r.Delete(context.Background(), first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.StageMetadata(context.Background(), "metadata", []string{"manual"}, "ca_source"); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("deleted source resurrected: %v", err)
	}
}

func TestPreviewMetadataSharesStagingConflictsWithoutMutation(t *testing.T) {
	a, secrets, p := fixtures()
	r := testRuntime(t, a, secrets, p)
	ctx := context.Background()
	before, err := a.View(ctx, stateKey)
	if err != nil {
		t.Fatal(err)
	}
	if preview, err := r.PreviewMetadata(ctx, "metadata", []string{"manual"}, "ca_origin"); err != nil || preview.ID != "" {
		t.Fatalf("new metadata preview=%#v err=%v", preview, err)
	}
	after, err := a.View(ctx, stateKey)
	if err != nil || string(before) != string(after) {
		t.Fatal("new metadata preview mutated authority")
	}
	stub, err := r.StageMetadata(ctx, "metadata", []string{"manual"}, "ca_origin")
	if err != nil {
		t.Fatal(err)
	}
	if preview, err := r.PreviewMetadata(ctx, "metadata", []string{"manual"}, "ca_origin"); err != nil || preview.ID != stub.ID {
		t.Fatal("matching staged identity was not recognized")
	}
	if _, err := r.PreviewMetadata(ctx, "changed", []string{"manual"}, "ca_origin"); !errors.Is(err, ErrDuplicate) {
		t.Fatal("preview missed a metadata conflict")
	}
	if err := r.Delete(ctx, stub.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.PreviewMetadata(ctx, "metadata", []string{"manual"}, "ca_origin"); !errors.Is(err, ErrDuplicate) {
		t.Fatal("preview ignored tombstoned source provenance")
	}
}
