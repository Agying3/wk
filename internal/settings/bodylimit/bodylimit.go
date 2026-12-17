// Package bodylimit defines the shared request body limit rules.
// Values use decimal megabytes, including values supplied under legacy MiB keys.
package bodylimit

import "fmt"

const (
	DefaultMB  = 8
	MinMB      = 1
	MaxMB      = 128
	BytesPerMB = 1_000_000
)

// ConfigMB normalizes a file or environment value. Zero means use the default;
// negative values and values above MaxMB retain the existing configuration error.
func ConfigMB(value int) (int, error) {
	if value == 0 {
		return DefaultMB, nil
	}
	if !ValidMB(value) {
		return 0, fmt.Errorf("max_request_body_mb must be 1-128, got %d", value)
	}
	return value, nil
}

// Select preserves presence semantics: the current key takes precedence even
// when it explicitly contains zero. Neither pointer nor value is changed.
func Select(mb, legacyMiB *int) *int {
	if mb != nil {
		return mb
	}
	return legacyMiB
}

// ValidMB validates an explicit patch value. Unlike ConfigMB, zero is invalid.
func ValidMB(mb int) bool {
	return mb >= MinMB && mb <= MaxMB
}

// Set updates an existing configuration document without replacing other fields.
// The caller must provide a non-nil document and validate mb with ValidMB first.
func Set(doc map[string]any, mb int) {
	doc["max_request_body_mb"] = mb
	delete(doc, "max_request_body_mib")
}

// Bytes converts a validated MB value to decimal bytes. Legacy MiB values use
// this same conversion; no binary-unit conversion is performed.
func Bytes(mb int) int {
	return mb * BytesPerMB
}
