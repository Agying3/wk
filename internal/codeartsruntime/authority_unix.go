//go:build !windows

package codeartsruntime

import (
	"os"
	"syscall"
)

func lockAuthorityFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}
func replaceAuthorityFile(from, to string) error { return os.Rename(from, to) }
func syncAuthorityDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return ErrAuthority
	}
	defer f.Close()
	if f.Sync() != nil {
		return ErrAuthority
	}
	return nil
}
