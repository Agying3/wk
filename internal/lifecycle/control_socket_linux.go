//go:build linux

package lifecycle

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

type ownedControlListener struct {
	net.Listener
	guard *os.File
	once  sync.Once
	err   error
}

func (l *ownedControlListener) Close() error {
	l.once.Do(func() {
		// UnixListener removes its own pathname before the ownership lock goes.
		l.err = l.Listener.Close()
		l.err = errors.Join(l.err, l.guard.Close())
	})
	return l.err
}

func listenControlSocket(path string) (net.Listener, error) {
	directory, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	owner, identified := directory.Sys().(*syscall.Stat_t)
	if !directory.IsDir() || !identified || owner.Uid != uint32(os.Geteuid()) || directory.Mode().Perm()&0022 != 0 {
		return nil, errors.New("control directory must be owned by the service user and not writable by group or others")
	}
	guard, err := lockFile(path+".listener.lock", syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return nil, fmt.Errorf("control listener ownership unavailable: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = guard.Close()
		}
	}()
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("existing control path is not a socket")
		}
		conn, probeErr := net.DialTimeout("unix", path, 250*time.Millisecond)
		if probeErr == nil {
			_ = conn.Close()
			return nil, errors.New("control socket still has a live listener")
		}
		// Only ECONNREFUSED proves this socket has no listener. Permission,
		// timeout and other errors do not authorize removal.
		if !errors.Is(probeErr, syscall.ECONNREFUSED) {
			return nil, errors.New("cannot prove control socket owner exited")
		}
		current, statErr := os.Lstat(path)
		if statErr != nil || !os.SameFile(info, current) || current.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("control socket changed during recovery")
		}
		if err = os.Remove(path); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	ok = true
	return &ownedControlListener{Listener: l, guard: guard}, nil
}
