//go:build linux

package lifecycle

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
)

// Lock must live on a local filesystem shared by all release containers.
func Lock(path string) (func(), error) {
	unlock, err := LockChecked(path)
	if err != nil {
		return nil, err
	}
	return func() { _ = unlock() }, nil
}

// LockChecked retains the original locking protocol and reports close errors.
func LockChecked(path string) (func() error, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(fmt.Errorf("another instance owns state: %w", err), f.Close())
	}
	var once sync.Once
	var closeErr error
	return func() error { once.Do(func() { closeErr = f.Close() }); return closeErr }, nil
}
