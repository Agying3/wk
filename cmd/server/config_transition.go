package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	"workbuddy2api/internal/settings"
)

type transitionSettings interface {
	ConfigPersistenceError() error
	HasPendingConfig() bool
	FlushPendingConfig() error
}

type configTransition struct {
	settings transitionSettings
	overlap  *overlapRuntime
}

func (c configTransition) uncertain() bool {
	return c.settings.ConfigPersistenceError() != nil || c.overlap != nil && c.overlap.managementUncertain.Load()
}

func (c configTransition) check() error {
	if c.uncertain() || c.settings.HasPendingConfig() {
		return errConfigurationUnconfirmed
	}
	return nil
}

func (c configTransition) prepare() error {
	if c.uncertain() {
		return errConfigurationUnconfirmed
	}
	if err := c.settings.FlushPendingConfig(); err != nil {
		return err
	}
	return c.check()
}

func (c configTransition) resume() {
	if c.overlap != nil && !c.overlap.owner.Load() {
		return
	}
	if c.settings.HasPendingConfig() && c.prepare() != nil {
		log.Print("configuration update remains pending after resume; check again after standby exits")
	}
}

// reconcileOrphan is an explicit offline operation. It never rewrites the
// document, repeats an HTTP operation, or starts services. Live membership and
// the reserved marker are checked inside the same transaction as the update.
func (o *overlapRuntime) reconcileOrphan(ctx context.Context, startup *Config, verifiedPath string) error {
	return o.reconcileVerified(ctx, startup, verifiedPath, func(f *os.File) error { return f.Sync() })
}

func (o *overlapRuntime) reconcileVerified(ctx context.Context, startup *Config, verifiedPath string, syncFile func(*os.File) error) error {
	expected, err := overlapFingerprint(startup)
	if err != nil {
		return errConfigurationUnconfirmed
	}
	return o.updateMembers(ctx, func(raw json.RawMessage) (json.RawMessage, error) {
		s, err := o.members(raw)
		if err != nil || len(s.Members) != 0 || !strings.HasPrefix(s.Fingerprint, "pending/") {
			return nil, errors.New("requires an orphaned management reservation with no live members")
		}
		live, err := os.Stat(o.configPath)
		if err != nil || !live.Mode().IsRegular() {
			return nil, errConfigurationUnconfirmed
		}
		ref, err := os.Stat(verifiedPath)
		if err != nil || !ref.Mode().IsRegular() || os.SameFile(live, ref) {
			return nil, errors.New("requires an independent verified configuration copy")
		}
		verified, err := os.ReadFile(verifiedPath)
		if err != nil || len(verified) == 0 {
			return nil, errConfigurationUnconfirmed
		}
		// Reconfirm durability on the very inode that was read. Readable
		// bytes alone cannot resolve an earlier fsync or close failure.
		f, err := os.OpenFile(o.configPath, os.O_RDWR, 0)
		if err != nil {
			return nil, errConfigurationUnconfirmed
		}
		opened, statErr := f.Stat()
		current, readErr := io.ReadAll(f)
		if statErr != nil || !os.SameFile(live, opened) || readErr != nil || !bytes.Equal(current, verified) {
			_ = f.Close()
			return nil, errors.New("configuration differs from the verified copy")
		}
		syncErr := syncFile(f)
		if closeErr := f.Close(); syncErr != nil || closeErr != nil {
			return nil, errConfigurationUnconfirmed
		}
		if err := settings.SyncDirectory(filepath.Dir(o.configPath)); err != nil {
			return nil, errConfigurationUnconfirmed
		}
		cfg, err := Load(o.configPath)
		if err != nil {
			return nil, errConfigurationUnconfirmed
		}
		fp, err := overlapFingerprint(cfg)
		if err != nil || fp != expected {
			return nil, errConfigurationUnconfirmed
		}
		final, err := os.Stat(o.configPath)
		if err != nil || !os.SameFile(opened, final) {
			return nil, errConfigurationUnconfirmed
		}
		confirmed, err := os.ReadFile(o.configPath)
		if err != nil || !bytes.Equal(verified, confirmed) {
			return nil, errConfigurationUnconfirmed
		}
		s.Fingerprint = fp
		return json.Marshal(s)
	})
}
