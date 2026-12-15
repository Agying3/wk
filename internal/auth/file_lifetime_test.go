package auth

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestDeletedCredentialFencesLateSaveAfterPathReuse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workbuddy-account.json")
	old := &Auth{UID: "account", AccessToken: "old", FilePath: path}
	if err := old.SaveAtomic(); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadDir(filepath.Dir(path), RegionAll)
	if err != nil || len(loaded) != 1 {
		t.Fatalf("load: %v, count %d", err, len(loaded))
	}
	if err := RemoveCredentialFile(path); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []*Auth{old, loaded[0]} {
		stale.ApplyRefresh("late", "", "", 0)
		if err := stale.SaveAtomic(); !errors.Is(err, ErrStaleCredentials) {
			t.Fatalf("late save: %v", err)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file resurrected: %v", err)
	}
	replacement := &Auth{UID: "account", AccessToken: "new", FilePath: path}
	if err := replacement.SaveAtomic(); err != nil {
		t.Fatal(err)
	}
	if err := old.SaveAtomic(); !errors.Is(err, ErrStaleCredentials) {
		t.Fatalf("path reuse admitted stale save: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	current, err := Parse(raw)
	if err != nil || current.Snapshot().AccessToken != "new" {
		t.Fatal("replacement overwritten", err)
	}
}

func TestConcurrentDeleteAndSaveNeverResurrectsCredential(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 32; i++ {
		path := filepath.Join(dir, fmt.Sprintf("workbuddy-%d.json", i))
		a := &Auth{UID: "account", AccessToken: "old", FilePath: path}
		if err := a.SaveAtomic(); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		saved := make(chan error, 1)
		deleted := make(chan error, 1)
		go func() { <-start; saved <- a.SaveAtomic() }()
		go func() { <-start; deleted <- RemoveCredentialFile(path) }()
		close(start)
		if err := <-saved; err != nil && !errors.Is(err, ErrStaleCredentials) {
			t.Fatal(err)
		}
		if err := <-deleted; err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("file resurrected: %v", err)
		}
	}
}
