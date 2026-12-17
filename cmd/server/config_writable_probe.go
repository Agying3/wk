package main

import (
	"fmt"
	"os"
	"path/filepath"
)

// This is a best-effort warning, never a test commit. Replacing even identical
// bytes can undo another writer's work. A bind mount can reject rename, so the
// real save path remains responsible for reporting any persistence failure.
func probeConfigWritable(cfgPath string) error {
	if cfgPath == "" {
		return nil
	}
	info, err := os.Stat(cfgPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat config for writable probe: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("configuration is not a regular file")
	}
	// Neither truncate nor create the target, even for a single-file mount.
	f, openErr := os.OpenFile(cfgPath, os.O_WRONLY, 0)
	if openErr == nil {
		return f.Close()
	}
	// A read-only file may still be replaceable in a writable directory.
	tmp, err := os.CreateTemp(filepath.Dir(cfgPath), ".wb2api-config-probe-*.tmp")
	if err != nil {
		return fmt.Errorf("config file may not be writable: %w (check bind mount and file owner)", openErr)
	}
	closeErr := tmp.Close()
	if err := os.Remove(tmp.Name()); err != nil {
		return err
	}
	return closeErr
}
