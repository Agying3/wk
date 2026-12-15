//go:build !windows

package credentialstore

func NewWindows(string) (Store, error) { return nil, ErrUnavailable }
