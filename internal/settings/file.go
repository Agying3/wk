package settings

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

type CommitState string

const (
	NotCommitted CommitState = "not_committed"
	Uncertain    CommitState = "uncertain"
)

// CommitError distinguishes a failed preparation from a file that may already
// have changed. Uncertain errors must fence further writes and version takeover.
type CommitError struct {
	State     CommitState
	Operation string
	Err       error
}

func (e *CommitError) Error() string {
	return fmt.Sprintf("config %s (%s): %v", e.Operation, e.State, e.Err)
}
func (e *CommitError) Unwrap() error { return e.Err }
func IsUncertain(err error) bool {
	var e *CommitError
	return errors.As(err, &e) && e.State == Uncertain
}
func commitError(state CommitState, op string, err error) error { return &CommitError{state, op, err} }

// File and FileOps allow failures after a successful truncating open to be
// injected without relying on filesystem permissions or a real Docker mount.
type File interface {
	io.Writer
	Name() string
	Chmod(os.FileMode) error
	Sync() error
	Close() error
}
type FileOps struct {
	CreateTemp    func(string, string) (File, error)
	OpenFile      func(string, int, os.FileMode) (File, error)
	Rename        func(string, string) error
	Remove        func(string) error
	ReadFile      func(string) ([]byte, error)
	SyncDirectory func(string) error
}

func DefaultFileOps() FileOps {
	return FileOps{
		CreateTemp: func(dir, pattern string) (File, error) { return os.CreateTemp(dir, pattern) },
		OpenFile:   func(path string, flags int, mode os.FileMode) (File, error) { return os.OpenFile(path, flags, mode) },
		Rename:     os.Rename, Remove: os.Remove, ReadFile: os.ReadFile,
		SyncDirectory: SyncDirectory,
	}
}

// SyncDirectory persists the directory entry after a successful rename.
// Windows directory handles do not support os.File.Sync.
func SyncDirectory(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	syncErr := dir.Sync()
	return errors.Join(syncErr, dir.Close())
}

// WriteAtomic preserves the legacy bind-mount fallback. Before rename or a
// successful O_TRUNC open, a failure cannot have modified the destination.
// Afterwards a write, sync or close failure is always uncertain, even when a
// read currently happens to return the complete bytes.
func WriteAtomic(path string, data []byte, mode os.FileMode, ops FileOps) error {
	tmp, err := ops.CreateTemp(filepath.Dir(path), ".wb2api-config-*.tmp")
	if err != nil {
		return commitError(NotCommitted, "prepare", err)
	}
	defer ops.Remove(tmp.Name())
	if err = tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return commitError(NotCommitted, "temporary chmod", err)
	}
	if err = writeAll(tmp, data); err != nil {
		_ = tmp.Close()
		return commitError(NotCommitted, "temporary write", err)
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return commitError(NotCommitted, "temporary sync", err)
	}
	if err = tmp.Close(); err != nil {
		return commitError(NotCommitted, "temporary close", err)
	}
	if err = ops.Rename(tmp.Name(), path); err == nil {
		if err := ops.SyncDirectory(filepath.Dir(path)); err != nil {
			return commitError(Uncertain, "directory sync", err)
		}
		return nil
	}
	renameErr := err
	f, err := ops.OpenFile(path, os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return commitError(NotCommitted, "replace/open", fmt.Errorf("%v; %w", renameErr, err))
	}
	// Opening with O_TRUNC is already a mutation. Never call this uncommitted.
	if err = f.Chmod(mode); err != nil {
		_ = f.Close()
		return commitError(Uncertain, "mounted chmod", err)
	}
	if err = writeAll(f, data); err != nil {
		_ = f.Close()
		return commitError(Uncertain, "mounted write", err)
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return commitError(Uncertain, "mounted sync", err)
	}
	if err = f.Close(); err != nil {
		return commitError(Uncertain, "mounted close", err)
	}
	return nil
}
func writeAll(f io.Writer, data []byte) error {
	n, err := f.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return err
}

// Store owns the common read/merge/prepare/commit/publish serialization lock.
// Its file methods require Lock; PersistenceError can be read without that
// lock, including from overlap readiness and uncertainty callbacks.
// There is deliberately no in-process reset: recovery must validate disk,
// effective settings and the authoritative overlap fingerprint first.
type Store struct {
	sync.Mutex
	stateMu   sync.RWMutex
	uncertain error
	ops       *FileOps // optional isolated test adapter, configured before use
}

func (s *Store) PersistenceError() error {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.uncertain
}
func (s *Store) SetFileOps(ops FileOps) { s.ops = &ops }
func (s *Store) fileOps() FileOps {
	if s.ops != nil {
		return *s.ops
	}
	return DefaultFileOps()
}
func (s *Store) Read(path string) ([]byte, Document, error) {
	if err := s.PersistenceError(); err != nil {
		return nil, nil, err
	}
	raw, err := s.fileOps().ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	doc, err := Parse(raw)
	return raw, doc, err
}
func (s *Store) Commit(path string, data []byte, mode os.FileMode) error {
	if err := s.PersistenceError(); err != nil {
		return err
	}
	ops := s.fileOps()
	err := WriteAtomic(path, data, mode, ops)
	if err == nil {
		actual, readErr := ops.ReadFile(path)
		if readErr != nil {
			err = commitError(Uncertain, "verify read", readErr)
		} else if !bytes.Equal(actual, data) {
			err = commitError(Uncertain, "verify content", errors.New("saved bytes do not match prepared configuration"))
		}
	}
	if IsUncertain(err) {
		s.stateMu.Lock()
		if s.uncertain == nil {
			s.uncertain = err
		}
		s.stateMu.Unlock()
	}
	return err
}
