//go:build !windows

package credentialstore

import "os"

func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return ErrUnavailable
	}
	defer f.Close()
	if f.Sync() != nil {
		return ErrUnavailable
	}
	return nil
}
