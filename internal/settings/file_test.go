package settings

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var errInjected = errors.New("injected filesystem failure")

type faultFile struct {
	*os.File
	fault string
}

func (f *faultFile) Chmod(mode os.FileMode) error {
	if f.fault == "chmod" {
		return errInjected
	}
	return f.File.Chmod(mode)
}
func (f *faultFile) Write(data []byte) (int, error) {
	if f.fault == "write" || f.fault == "short" {
		n, err := f.File.Write(data[:len(data)/2])
		if err != nil {
			return n, err
		}
		if f.fault == "short" {
			return n, nil
		}
		return n, errInjected
	}
	return f.File.Write(data)
}
func (f *faultFile) Sync() error {
	if f.fault == "sync" {
		return errInjected
	}
	return f.File.Sync()
}
func (f *faultFile) Close() error {
	err := f.File.Close()
	if f.fault == "close" {
		return errInjected
	}
	return err
}

func faultFileOps(stage string) FileOps {
	ops := DefaultFileOps()
	if strings.HasPrefix(stage, "temporary_") {
		ops.CreateTemp = func(dir, pattern string) (File, error) {
			if stage == "temporary_open" {
				return nil, errInjected
			}
			f, err := os.CreateTemp(dir, pattern)
			if err != nil {
				return nil, err
			}
			return &faultFile{f, strings.TrimPrefix(stage, "temporary_")}, nil
		}
	}
	if strings.HasPrefix(stage, "mounted_") {
		ops.Rename = func(string, string) error { return errInjected }
		ops.OpenFile = func(path string, flags int, mode os.FileMode) (File, error) {
			if stage == "mounted_open" {
				return nil, errInjected
			}
			f, err := os.OpenFile(path, flags, mode)
			if err != nil {
				return nil, err
			}
			return &faultFile{f, strings.TrimPrefix(stage, "mounted_")}, nil
		}
	}
	if stage == "directory_sync" {
		ops.SyncDirectory = func(string) error { return errInjected }
	}
	if stage == "verify_read" {
		ops.ReadFile = func(string) ([]byte, error) { return nil, errInjected }
	}
	if stage == "verify_mismatch" {
		ops.ReadFile = func(string) ([]byte, error) { return []byte(`{"other":true}`), nil }
	}
	return ops
}

func TestCommitFailureBoundary(t *testing.T) {
	for _, tc := range []struct {
		stage string
		state CommitState
	}{
		{"temporary_open", NotCommitted}, {"temporary_chmod", NotCommitted}, {"temporary_write", NotCommitted}, {"temporary_short", NotCommitted}, {"temporary_sync", NotCommitted}, {"temporary_close", NotCommitted},
		{"mounted_open", NotCommitted}, {"mounted_chmod", Uncertain}, {"mounted_write", Uncertain}, {"mounted_short", Uncertain}, {"mounted_sync", Uncertain}, {"mounted_close", Uncertain},
		{"directory_sync", Uncertain}, {"verify_read", Uncertain}, {"verify_mismatch", Uncertain},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			const before = `{"limit":4}`
			const after = `{"limit":16,"unknown":9007199254740993}`
			if err := os.WriteFile(path, []byte(before), 0600); err != nil {
				t.Fatal(err)
			}
			var store Store
			store.SetFileOps(faultFileOps(tc.stage))
			err := store.Commit(path, []byte(after), 0600)
			var commit *CommitError
			if !errors.As(err, &commit) || commit.State != tc.state {
				t.Fatalf("failure state=%v, want %s", err, tc.state)
			}
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.state == NotCommitted && string(raw) != before {
				t.Fatal("uncommitted failure changed destination")
			}
			if tc.stage == "mounted_write" || tc.stage == "mounted_short" {
				if string(raw) == before || string(raw) == after {
					t.Fatal("test did not interrupt a truncating write")
				}
			}
			if tc.stage == "mounted_sync" || tc.stage == "mounted_close" || tc.stage == "directory_sync" {
				if string(raw) != after {
					t.Fatal("test must prove readable complete bytes do not resolve durability uncertainty")
				}
			}
			if tc.stage == "temporary_short" || tc.stage == "mounted_short" {
				if !errors.Is(err, io.ErrShortWrite) {
					t.Fatal("short write was not detected")
				}
			}
			store.SetFileOps(DefaultFileOps())
			err = store.Commit(path, []byte(before), 0600)
			if tc.state == Uncertain {
				if !IsUncertain(err) || store.PersistenceError() == nil {
					t.Fatal("uncertain file was overwritten by a later transaction")
				}
				now, _ := os.ReadFile(path)
				if string(now) != string(raw) {
					t.Fatal("sticky fence did not protect disk")
				}
			} else if err != nil || store.PersistenceError() != nil {
				t.Fatal("pre-commit failure unnecessarily fenced later writes")
			}
			matches, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".wb2api-config-*.tmp"))
			if len(matches) != 0 {
				t.Fatal("temporary file leaked")
			}
		})
	}
}

func TestDocumentPreservesUnknownNumbersAndRejectsInvalidRoot(t *testing.T) {
	doc, err := Parse([]byte(`{"unknown":{"precise":9007199254740993},"sms":{"token":"fixture"}}`))
	if err != nil {
		t.Fatal(err)
	}
	doc.Section("schedule")["checkin_enabled"] = false
	raw, err := doc.Bytes()
	if err != nil || !strings.Contains(string(raw), "9007199254740993") || !strings.Contains(string(raw), "fixture") {
		t.Fatal("partial save lost unknown field precision or credentials")
	}
	for _, invalid := range []string{"null", "[]", `{} {}`, `{"x":`} {
		if _, err := Parse([]byte(invalid)); err == nil {
			t.Fatalf("accepted invalid document %q", invalid)
		}
	}
}

func TestMountedFallbackSuccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	ops := DefaultFileOps()
	ops.Rename = func(string, string) error { return errInjected }
	var store Store
	store.SetFileOps(ops)
	if err := store.Commit(path, []byte(`{"new":true}`), 0600); err != nil || store.PersistenceError() != nil {
		t.Fatal(err)
	}
}
