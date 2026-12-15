package credentialstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type PassOptions struct {
	// Identity is an operator supplied stable non-secret backend identity. All
	// overlapping processes must resolve it to the same password store.
	Identity   string
	Directory  string
	Executable string
	GNUPGHome  string
}

type passStore struct{ opts PassOptions }

func NewPass(opts PassOptions) (Store, error) {
	if strings.TrimSpace(opts.Identity) == "" || !filepath.IsAbs(opts.Directory) {
		return nil, ErrUnavailable
	}
	st, err := os.Stat(opts.Directory)
	if err != nil || !st.IsDir() {
		return nil, ErrUnavailable
	}
	if recipient, err := os.Stat(filepath.Join(opts.Directory, ".gpg-id")); err != nil || !recipient.Mode().IsRegular() || recipient.Size() == 0 || recipient.Size() > 4096 {
		return nil, ErrUnavailable
	}
	if opts.GNUPGHome != "" && !filepath.IsAbs(opts.GNUPGHome) {
		return nil, ErrUnavailable
	}
	if opts.Executable == "" {
		opts.Executable = "pass"
	}
	if _, err := exec.LookPath(opts.Executable); err != nil {
		return nil, ErrUnavailable
	}
	return &passStore{opts: opts}, nil
}

func (s *passStore) Kind() string     { return "pass" }
func (s *passStore) Identity() string { return s.opts.Identity }
func (s *passStore) path(ref string) (string, error) {
	if !ValidReference(ref) {
		return "", ErrInvalidReference
	}
	p := filepath.Join(s.opts.Directory, filepath.FromSlash(ref)+".gpg")
	rel, err := filepath.Rel(s.opts.Directory, p)
	if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", ErrInvalidReference
	}
	// Refuse symlinks below the configured root, including a preexisting target.
	current := s.opts.Directory
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", ErrUnavailable
		}
		if err != nil && !os.IsNotExist(err) {
			return "", ErrUnavailable
		}
	}
	return p, nil
}

func (s *passStore) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, s.opts.Executable, args...)
	env := os.Environ()
	for _, name := range []string{"PASSWORD_STORE_DIR", "PASSWORD_STORE_ENABLE_EXTENSIONS", "GNUPGHOME"} {
		out := env[:0]
		for _, e := range env {
			if !strings.HasPrefix(e, name+"=") {
				out = append(out, e)
			}
		}
		env = out
	}
	cmd.Env = append(env, "PASSWORD_STORE_DIR="+s.opts.Directory, "PASSWORD_STORE_ENABLE_EXTENSIONS=false")
	if s.opts.GNUPGHome != "" {
		cmd.Env = append(cmd.Env, "GNUPGHOME="+s.opts.GNUPGHome)
	}
	return cmd
}

func (s *passStore) Load(ctx context.Context, ref string) (Record, error) {
	p, err := s.path(ref)
	if err != nil {
		return Record{}, err
	}
	if _, err = os.Stat(p); os.IsNotExist(err) {
		return Record{}, ErrNotFound
	} else if err != nil {
		return Record{}, ErrUnavailable
	}
	cmd := s.command(ctx, "show", ref)
	var output limitedBuffer
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil {
		return Record{}, ErrUnavailable
	}
	return decode(bytes.TrimSpace(output.Bytes()))
}

// Save asks pass to create an encrypted staging entry, then atomically replaces
// the encrypted target. No unencrypted temporary file is ever created. Staging
// entries left by a process crash contain only GPG ciphertext and are never read.
func (s *passStore) Save(ctx context.Context, ref string, r Record) error {
	p, err := s.path(ref)
	if err != nil {
		return err
	}
	raw, err := encode(r)
	if err != nil {
		return err
	}
	defer func() {
		for i := range raw {
			raw[i] = 0
		}
	}()
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return ErrUnavailable
	}
	stage := ref + "-wb2a-write-" + hex.EncodeToString(nonce[:])
	staging, err := s.path(stage)
	if err != nil {
		return err
	}
	defer os.Remove(staging)
	cmd := s.command(ctx, "insert", "--multiline", "--force", stage)
	cmd.Stdin = bytes.NewReader(raw)
	if err := cmd.Run(); err != nil {
		return ErrUnavailable
	}
	if ctx.Err() != nil {
		return ErrUnavailable
	}
	file, err := os.Open(staging)
	if err != nil {
		return ErrUnavailable
	}
	err = file.Sync()
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		return ErrUnavailable
	}
	if err := os.Rename(staging, p); err != nil {
		return ErrUnavailable
	}
	if err := syncDirectory(filepath.Dir(p)); err != nil {
		return ErrUnavailable
	}
	return nil
}

func (s *passStore) Delete(ctx context.Context, ref string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	p, err := s.path(ref)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil {
		if os.IsNotExist(err) {
			if _, statErr := os.Stat(filepath.Dir(p)); os.IsNotExist(statErr) {
				return nil
			}
		} else {
			return ErrUnavailable
		}
	}
	return syncDirectory(filepath.Dir(p))
}

type limitedBuffer struct{ bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > 64<<10 {
		return 0, errors.New("secure credential record exceeds limit")
	}
	return b.Buffer.Write(p)
}
