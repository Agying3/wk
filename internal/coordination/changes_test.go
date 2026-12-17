package coordination

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"
)

func changeTestStores(t *testing.T) (*Store, *Store) {
	t.Helper()
	dsn := os.Getenv("WB2API_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("WB2API_TEST_POSTGRES_DSN is required")
	}
	domain := fmt.Sprintf("changes/%s/%d", t.Name(), time.Now().UnixNano())
	a, err := OpenPostgres(t.Context(), dsn, domain)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	b, err := OpenPostgres(t.Context(), dsn, domain)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return a, b
}

func writeAndNotify(ctx context.Context, s *Store, raw json.RawMessage) error {
	tx, err := s.Begin(ctx, "pool/runtime")
	if err != nil {
		return err
	}
	defer tx.Rollback()
	tx.NotifyOnCommit()
	return tx.Commit(raw)
}

func TestChangesCommitBoundaryBroadcastAndConnectionBound(t *testing.T) {
	a, b := changeTestStores(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	channels := make([]<-chan struct{}, 64)
	for i := range channels {
		ch, err := a.Changes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		channels[i] = ch
	}
	if got := a.db.Stats().InUse; got != 1 {
		t.Fatalf("64 subscribers used %d listener connections", got)
	}
	tx, err := b.Begin(ctx, "pool/runtime")
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	tx.NotifyOnCommit()
	if err := tx.Write(json.RawMessage(`{"n":1}`)); err != nil {
		t.Fatal(err)
	}
	for _, ch := range channels {
		select {
		case <-ch:
			t.Fatal("uncommitted mutation emitted a notification")
		default:
		}
	}
	if err := tx.CommitCurrent(); err != nil {
		t.Fatal(err)
	}
	for _, ch := range channels {
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatal("committed mutation did not broadcast")
		}
	}
	// Commit entirely in the recheck-to-wait window: a generation close must
	// remain observable even when the subscriber starts waiting afterwards.
	ch, err := a.Changes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.View(ctx, "pool/runtime"); err != nil {
		t.Fatal(err)
	}
	if err := writeAndNotify(ctx, b, json.RawMessage(`{"n":2}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch:
	case <-ctx.Done():
		t.Fatal("commit between recheck and wait was lost")
	}
}

func TestChangesDisconnectReconnectAndClose(t *testing.T) {
	a, b := changeTestStores(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ch, err := a.Changes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a.watchMu.Lock()
	old := a.watcher
	old.cancel() // emulate a lost listener connection independently of writes
	a.watchMu.Unlock()
	select {
	case <-ch:
	case <-ctx.Done():
		t.Fatal("disconnect did not wake subscribers")
	}
	select {
	case <-old.done:
	case <-ctx.Done():
		t.Fatal("disconnected listener did not release its connection")
	}
	ch, err = a.Changes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if a.watcher == old {
		t.Fatal("listener was not reestablished")
	}
	if got := a.db.Stats().InUse; got != 1 {
		t.Fatalf("reconnect retained %d listener connections", got)
	}
	if err := writeAndNotify(ctx, b, json.RawMessage(`1`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch:
	case <-ctx.Done():
		t.Fatal("reconnected listener missed a commit")
	}
	ch, err = a.Changes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch:
	default:
		t.Fatal("Close did not wake pending waiters")
	}
	if got := a.db.Stats().InUse; got != 0 {
		t.Fatal("Close retained a dedicated listener connection")
	}
	if ch, err := a.Changes(ctx); ch != nil || err == nil {
		t.Fatal("closed store returned a live or closed success channel")
	}
}

func TestChangesFailedSetupReturnsNoReadyChannel(t *testing.T) {
	a, _ := changeTestStores(t)
	if err := a.db.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		ch, err := a.Changes(ctx)
		cancel()
		if err == nil || ch != nil {
			t.Fatal("failed listener setup returned a ready channel")
		}
	}
}
