package codeartsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

// Authority is implemented by coordination.Store in the existing coordination
// domain. Shared mode never substitutes a local authority when it is unavailable.
type Authority interface {
	Update(context.Context, string, func(json.RawMessage) (json.RawMessage, error)) error
	View(context.Context, string) (json.RawMessage, error)
}

// FileAuthority is for an explicitly single-process serial server only. The
// lifetime operating-system lock rejects concurrent owners, including after a
// restart; a crashed process releases the kernel lock without deleting state.
type FileAuthority struct {
	mu     sync.Mutex
	path   string
	lock   *os.File
	closed bool
	key    string
}

func NewFileAuthority(path string) (*FileAuthority, error) {
	return NewNamedFileAuthority(path, stateKey)
}

// NewNamedFileAuthority keeps a single isolated key per locked metadata file.
func NewNamedFileAuthority(path, key string) (*FileAuthority, error) {
	if key == "" || !filepath.IsAbs(path) {
		return nil, errors.New("CodeArts serial authority requires an absolute path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, ErrAuthority
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, ErrAuthority
	}
	if err := lockAuthorityFile(f); err != nil {
		f.Close()
		return nil, ErrAuthority
	}
	return &FileAuthority{path: path, lock: f, key: key}, nil
}

func (a *FileAuthority) View(ctx context.Context, key string) (json.RawMessage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.read(ctx, key)
}
func (a *FileAuthority) read(ctx context.Context, key string) (json.RawMessage, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if a.closed || key != a.key {
		return nil, ErrAuthority
	}
	raw, err := os.ReadFile(a.path)
	if os.IsNotExist(err) {
		if info, e := a.lock.Stat(); e != nil || info.Size() > 0 {
			return nil, ErrAuthority
		}
		return json.RawMessage("null"), nil
	}
	if err != nil || len(raw) > 8<<20 || !json.Valid(raw) {
		return nil, ErrAuthority
	}
	return raw, nil
}
func (a *FileAuthority) Update(ctx context.Context, key string, fn func(json.RawMessage) (json.RawMessage, error)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	raw, err := a.read(ctx, key)
	if err != nil {
		return err
	}
	next, err := fn(raw)
	if err != nil {
		return err
	}
	if len(next) > 8<<20 || !json.Valid(next) {
		return ErrAuthority
	}
	f, err := os.CreateTemp(filepath.Dir(a.path), ".codearts-meta-*")
	if err != nil {
		return ErrAuthority
	}
	name := f.Name()
	defer os.Remove(name)
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return ErrAuthority
	}
	if _, err := f.Write(next); err != nil {
		f.Close()
		return ErrAuthority
	}
	if f.Sync() != nil {
		f.Close()
		return ErrAuthority
	}
	if f.Close() != nil {
		return ErrAuthority
	}
	if err := replaceAuthorityFile(name, a.path); err != nil {
		return ErrAuthority
	}
	if err := syncAuthorityDirectory(filepath.Dir(a.path)); err != nil {
		return err
	}
	if _, err := a.lock.WriteAt([]byte("codearts-authority-v1"), 0); err != nil {
		return ErrAuthority
	}
	if a.lock.Sync() != nil {
		return ErrAuthority
	}
	return nil
}
func (a *FileAuthority) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	a.closed = true
	return a.lock.Close()
}
