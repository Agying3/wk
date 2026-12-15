package auth

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// File incarnations survive removal and recreation of a path in this process.
// Only disk operations hold this lock, never upstream requests.
type credentialFileLifetime struct {
	mu         sync.Mutex
	generation atomic.Uint64
}

var credentialFileLifetimes sync.Map

func fileLifetime(path string) *credentialFileLifetime {
	key, err := filepath.Abs(path)
	if err != nil {
		key = filepath.Clean(path)
	}
	value, _ := credentialFileLifetimes.LoadOrStore(key, new(credentialFileLifetime))
	return value.(*credentialFileLifetime)
}

// BindPersistence captures the incarnation before publishing an account.
// An old account is never rebound after its file has been deleted.
func (a *Auth) BindPersistence() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.FilePath != "" && a.fileLifetime == nil {
		a.fileLifetime = fileLifetime(a.FilePath)
		a.fileGeneration = a.fileLifetime.generation.Load()
	}
}

// RemoveCredentialFile fences late saves before allowing a new login to reuse
// the path. Call within WithCredentialWrite when shared authority is enabled.
func RemoveCredentialFile(path string) error {
	lifetime := fileLifetime(path)
	lifetime.mu.Lock()
	defer lifetime.mu.Unlock()
	unlock := lockDeviceFile(path)
	defer unlock()
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	lifetime.generation.Add(1)
	return nil
}

func (a *Auth) saveLocalAtomic() error {
	a.BindPersistence()
	a.mu.RLock()
	lifetime, generation := a.fileLifetime, a.fileGeneration
	a.mu.RUnlock()
	if lifetime == nil {
		return a.saveAtomicSnapshot(a.Snapshot())
	}
	lifetime.mu.Lock()
	defer lifetime.mu.Unlock()
	if lifetime.generation.Load() != generation {
		return ErrStaleCredentials
	}
	return a.saveAtomicSnapshot(a.Snapshot())
}

func loadCredentialFile(path string) (*Auth, error) {
	lifetime := fileLifetime(path)
	lifetime.mu.Lock()
	defer lifetime.mu.Unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	a, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	a.FilePath = path
	a.BindPersistence()
	return a, nil
}

// SamePersistence compares both credentials and file incarnation, so deleting
// and importing identical credentials still invalidates old dispatch objects.
func (a *Auth) SamePersistence(other *Auth) bool {
	if a.Snapshot() != other.Snapshot() {
		return false
	}
	a.mu.RLock()
	lifetime, generation := a.fileLifetime, a.fileGeneration
	a.mu.RUnlock()
	other.mu.RLock()
	defer other.mu.RUnlock()
	return lifetime == other.fileLifetime && generation == other.fileGeneration
}
