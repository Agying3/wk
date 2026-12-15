//go:build windows

package credentialstore

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	advapi        = syscall.NewLazyDLL("advapi32.dll")
	credRead      = advapi.NewProc("CredReadW")
	credWrite     = advapi.NewProc("CredWriteW")
	credDelete    = advapi.NewProc("CredDeleteW")
	credFree      = advapi.NewProc("CredFree")
	credEnumerate = advapi.NewProc("CredEnumerateW")
)

type windowsCredential struct {
	Flags, Type             uint32
	TargetName, Comment     *uint16
	LastWritten             syscall.Filetime
	CredentialBlobSize      uint32
	CredentialBlob          *byte
	Persist, AttributeCount uint32
	Attributes              unsafe.Pointer
	TargetAlias, UserName   *uint16
}

type windowsStore struct{ identity string }

func NewWindows(identity string) (Store, error) {
	if strings.TrimSpace(identity) == "" {
		return nil, ErrUnavailable
	}
	if err := advapi.Load(); err != nil {
		return nil, ErrUnavailable
	}
	return &windowsStore{identity: identity}, nil
}
func (s *windowsStore) Kind() string     { return "windows-credential-manager" }
func (s *windowsStore) Identity() string { return s.identity }
func (s *windowsStore) loadBlob(ctx context.Context, ref string) ([]byte, error) {
	if !ValidReference(ref) {
		return nil, ErrInvalidReference
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	name, _ := syscall.UTF16PtrFromString(ref)
	var c *windowsCredential
	ok, _, err := credRead.Call(uintptr(unsafe.Pointer(name)), 1, 0, uintptr(unsafe.Pointer(&c)))
	if ok == 0 {
		if errors.Is(err, syscall.Errno(1168)) {
			return nil, ErrNotFound
		}
		return nil, ErrUnavailable
	}
	defer credFree.Call(uintptr(unsafe.Pointer(c)))
	if c.CredentialBlobSize == 0 || c.CredentialBlobSize > 2560 {
		return nil, ErrCorrupt
	}
	return append([]byte(nil), unsafe.Slice(c.CredentialBlob, int(c.CredentialBlobSize))...), nil
}
func (s *windowsStore) saveBlob(ctx context.Context, ref string, raw []byte) error {
	if !ValidReference(ref) {
		return ErrInvalidReference
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Windows generic credential blobs have a documented 2560-byte limit.
	if len(raw) > 2560 {
		return ErrUnavailable
	}
	name, _ := syscall.UTF16PtrFromString(ref)
	c := windowsCredential{Type: 1, TargetName: name, CredentialBlobSize: uint32(len(raw)), CredentialBlob: &raw[0], Persist: 2}
	ok, _, _ := credWrite.Call(uintptr(unsafe.Pointer(&c)), 0)
	if ok == 0 {
		return ErrUnavailable
	}
	return nil
}

// Each generation uses immutable encrypted OS entries, published by one atomic
// manifest replacement. This supports STS tokens larger than a generic entry's
// 2560-byte blob limit without exposing a partially written secret generation.
type windowsManifest struct {
	Format string `json:"format"`
	Stage  string `json:"stage"`
	Chunks int    `json:"chunks"`
	Size   int    `json:"size"`
	SHA256 string `json:"sha256"`
}

func manifest(raw []byte) (windowsManifest, bool) {
	var m windowsManifest
	if json.Unmarshal(raw, &m) != nil || m.Format != "wb2a-codearts-secret-v1" || len(m.Stage) != 32 || m.Chunks < 1 || m.Chunks > 64 || m.Size < 1 || m.Size > 64<<10 || len(m.SHA256) != 64 {
		return m, false
	}
	for _, c := range m.Stage {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return m, false
		}
	}
	return m, true
}
func chunkRef(ref, stage string, index int) string {
	return ref + "/g-" + stage + "-" + hex.EncodeToString([]byte{byte(index)})
}
func (s *windowsStore) Load(ctx context.Context, ref string) (Record, error) {
	raw, e := s.loadBlob(ctx, ref)
	if e != nil {
		return Record{}, e
	}
	m, ok := manifest(raw)
	if !ok {
		return Record{}, ErrCorrupt
	}
	joined := make([]byte, 0, m.Size)
	defer func() {
		for i := range joined {
			joined[i] = 0
		}
	}()
	for i := 0; i < m.Chunks; i++ {
		part, e := s.loadBlob(ctx, chunkRef(ref, m.Stage, i))
		if e != nil {
			return Record{}, ErrCorrupt
		}
		joined = append(joined, part...)
		if len(joined) > m.Size {
			return Record{}, ErrCorrupt
		}
	}
	hash := sha256.Sum256(joined)
	if len(joined) != m.Size || hex.EncodeToString(hash[:]) != m.SHA256 {
		return Record{}, ErrCorrupt
	}
	return decode(joined)
}
func (s *windowsStore) Save(ctx context.Context, ref string, record Record) error {
	if !ValidReference(ref) || len(ref) > 180 {
		return ErrInvalidReference
	}
	raw, e := encode(record)
	if e != nil {
		return e
	}
	defer func() {
		for i := range raw {
			raw[i] = 0
		}
	}()
	var random [16]byte
	if _, e = rand.Read(random[:]); e != nil {
		return ErrUnavailable
	}
	stage := hex.EncodeToString(random[:])
	count := (len(raw) + 1999) / 2000
	published := false
	defer func() {
		if !published {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for i := 0; i < count; i++ {
				_ = s.deleteBlob(cleanup, chunkRef(ref, stage, i))
			}
		}
	}()
	if _, err := s.loadBlob(ctx, ref); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	for i := 0; i < count; i++ {
		end := (i + 1) * 2000
		if end > len(raw) {
			end = len(raw)
		}
		if e = s.saveBlob(ctx, chunkRef(ref, stage, i), raw[i*2000:end]); e != nil {
			return e
		}
	}
	hash := sha256.Sum256(raw)
	meta, _ := json.Marshal(windowsManifest{Format: "wb2a-codearts-secret-v1", Stage: stage, Chunks: count, Size: len(raw), SHA256: hex.EncodeToString(hash[:])})
	if e = s.saveBlob(ctx, ref, meta); e != nil {
		return e
	}
	published = true
	// Retain older encrypted generations until deletion: a concurrent reader
	// may already have read their manifest. They are never selected by metadata.
	return nil
}
func (s *windowsStore) deleteBlob(ctx context.Context, ref string) error {
	if !ValidReference(ref) {
		return ErrInvalidReference
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	name, _ := syscall.UTF16PtrFromString(ref)
	ok, _, err := credDelete.Call(uintptr(unsafe.Pointer(name)), 1, 0)
	if ok == 0 && !errors.Is(err, syscall.Errno(1168)) {
		return ErrUnavailable
	}
	return nil
}
func (s *windowsStore) Delete(ctx context.Context, ref string) error {
	if !ValidReference(ref) || len(ref) > 180 {
		return ErrInvalidReference
	}
	if e := s.deleteBlob(ctx, ref); e != nil {
		return e
	}
	filter, _ := syscall.UTF16PtrFromString(ref + "/g-*")
	var count uint32
	var entries **windowsCredential
	ok, _, err := credEnumerate.Call(uintptr(unsafe.Pointer(filter)), 0, uintptr(unsafe.Pointer(&count)), uintptr(unsafe.Pointer(&entries)))
	if ok == 0 {
		if errors.Is(err, syscall.Errno(1168)) {
			return nil
		}
		return ErrUnavailable
	}
	defer credFree.Call(uintptr(unsafe.Pointer(entries)))
	if count > 100000 {
		return ErrUnavailable
	}
	for _, entry := range unsafe.Slice(entries, int(count)) {
		if entry == nil || entry.TargetName == nil {
			return ErrCorrupt
		}
		name := utf16Name(entry.TargetName)
		if !strings.HasPrefix(name, ref+"/g-") || !ValidReference(name) {
			return ErrCorrupt
		}
		if e := s.deleteBlob(ctx, name); e != nil {
			return e
		}
	}
	return nil
}
func utf16Name(p *uint16) string {
	if p == nil {
		return ""
	}
	raw := make([]uint16, 0, 256)
	for i := 0; i < 32768; i++ {
		c := *(*uint16)(unsafe.Add(unsafe.Pointer(p), uintptr(i)*2))
		if c == 0 {
			return syscall.UTF16ToString(raw)
		}
		raw = append(raw, c)
	}
	return ""
}
func syncDirectory(string) error { return nil }
