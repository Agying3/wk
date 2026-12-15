// Package credentialstore stores whole credential bundles in an operating
// system secret backend. It never offers a plaintext or memory production backend.
package credentialstore

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

var (
	ErrNotFound         = errors.New("credential reference is not bound")
	ErrUnavailable      = errors.New("secure credential backend unavailable")
	ErrInvalidReference = errors.New("invalid credential reference")
	ErrCorrupt          = errors.New("invalid secure credential record")
)

// Record is secret, including Payload; it must never be marshalled into account
// metadata, returned by an administrative endpoint, or logged.
type Record struct {
	Version    int             `json:"version"`
	Generation uint64          `json:"generation"`
	AttemptID  string          `json:"attempt_id"`
	Payload    json.RawMessage `json:"payload"`
}

func (Record) String() string   { return "[redacted secure credential record]" }
func (Record) GoString() string { return "[redacted secure credential record]" }

type Store interface {
	Kind() string
	Identity() string
	Load(context.Context, string) (Record, error)
	Save(context.Context, string, Record) error
	Delete(context.Context, string) error
}

// ValidReference intentionally accepts only the portable subset shared by pass
// names, Credential Manager targets, and the runtime's generated references.
func ValidReference(ref string) bool {
	if len(ref) == 0 || len(ref) > 240 || strings.TrimSpace(ref) != ref {
		return false
	}
	for _, part := range strings.Split(ref, "/") {
		if part == "" || part == "." || part == ".." || strings.HasPrefix(part, "-") {
			return false
		}
		for _, c := range part {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
				return false
			}
		}
	}
	return true
}

func encode(r Record) ([]byte, error) {
	if r.Version != 1 || r.Generation == 0 || r.AttemptID == "" || len(r.AttemptID) > 100 || len(r.Payload) == 0 || !json.Valid(r.Payload) {
		return nil, ErrCorrupt
	}
	b, err := json.Marshal(r)
	if err != nil || len(b) > 64<<10 {
		return nil, ErrCorrupt
	}
	return b, nil
}

func decode(raw []byte) (Record, error) {
	var r Record
	if len(raw) > 64<<10 || json.Unmarshal(raw, &r) != nil {
		return r, ErrCorrupt
	}
	if _, err := encode(r); err != nil {
		return Record{}, err
	}
	return r, nil
}
