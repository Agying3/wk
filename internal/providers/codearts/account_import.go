package codearts

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"workbuddy2api/internal/credentialstore"
)

const AccountImportMaxBytes = 1024 * 1024

// ErrAccountImport deliberately contains no parser input or secret fragments.
var ErrAccountImport = errors.New("CodeArts account import file is invalid, incomplete, conflicting or expired")

// AccountImport contains an unverified credential, not an authenticated subject.
// Callers must verify it with STS before installing any local account identity.
// File IDs, enabled state, group membership and cached permissions are untrusted.
type AccountImport struct {
	Credential Credential `json:"-"`
	Label      string     `json:"label"`
	SourceID   string     `json:"source_id"`
}

func (AccountImport) String() string   { return "[redacted CodeArts account import]" }
func (AccountImport) GoString() string { return "[redacted CodeArts account import]" }

// ParseAccountImport reads Agent2API's single-account export entirely offline.
// Every occurrence of a supported secret field must agree, including aliases
// and duplicates in pluginSecret; pluginPublic/pluginState never grant rights.
func ParseAccountImport(raw []byte, now time.Time) (AccountImport, error) {
	invalid := func() (AccountImport, error) { return AccountImport{}, ErrAccountImport }
	if len(raw) == 0 || len(raw) > AccountImportMaxBytes || !utf8.Valid(raw) || now.IsZero() {
		return invalid()
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	value, err := importJSONValue(d, 0)
	if err != nil {
		return invalid()
	}
	if _, err = d.Token(); err != io.EOF {
		return invalid()
	}
	root, ok := value.(map[string]any)
	if !ok || root["format"] != "agent2api-account" || root["provider"] != "codearts" {
		return invalid()
	}
	parents := []map[string]any{root}
	if child, present := root["pluginSecret"]; present {
		secret, ok := child.(map[string]any)
		if !ok {
			return invalid()
		}
		parents = append(parents, secret)
	}
	login, ok := importString(parents, []string{"login_type"}, 32, true)
	if !ok || login != "WEB" {
		return invalid()
	}
	client, ok := importString(parents, []string{"client_id"}, 128, false)
	if !ok || client != "" && client != DefaultClientID {
		return invalid()
	}
	credential := Credential{ClientID: DefaultClientID, VerifyRefreshIdentity: true}
	for _, field := range []struct {
		target *string
		keys   []string
		limit  int
	}{
		{&credential.AccessKey, []string{"access_key_id"}, 1024},
		{&credential.SecretKey, []string{"secret_access_key"}, 4096},
		{&credential.SecurityToken, []string{"security_token"}, 32768},
		{&credential.RefreshToken, []string{"refresh_token", "refreshToken"}, 32768},
	} {
		*field.target, ok = importString(parents, field.keys, field.limit, true)
		if !ok {
			return invalid()
		}
	}
	credential.ExpiresAt, ok = importExpiry(parents, now)
	if !ok {
		return invalid()
	}
	contextFound := false
	for _, parent := range parents {
		v, present := parent["oauth_context"]
		if !present {
			continue
		}
		key, verifier, ok := importOAuthContext(v)
		if !ok || contextFound && (key != credential.DPoPPrivateJWK || verifier != credential.PKCEVerifier) {
			return invalid()
		}
		credential.DPoPPrivateJWK, credential.PKCEVerifier = key, verifier
		contextFound = true
	}
	if !contextFound {
		return invalid()
	}
	// The OS backend limits the entire encoded record, not each field. Reserve
	// its longest supported attempt ID so preview cannot accept a generation
	// that is guaranteed to fail after identity verification and reservation.
	payload, err := json.Marshal(credential)
	if err != nil {
		return invalid()
	}
	record, err := json.Marshal(credentialstore.Record{Version: 1, Generation: 1, AttemptID: strings.Repeat("x", 100), Payload: payload})
	if err != nil || len(record) > 64<<10 {
		return invalid()
	}
	label, ok := importMetadataString(root, "name", 200)
	if !ok {
		return invalid()
	}
	source, ok := importMetadataString(root, "id", 200)
	if !ok {
		return invalid()
	}
	return AccountImport{Credential: credential, Label: label, SourceID: source}, nil
}

// Use Token rather than decoding into a struct/map directly: the latter silently
// accepts duplicate members, allowing browser and server interpretations to vary.
func importJSONValue(d *json.Decoder, depth int) (any, error) {
	if depth > 64 {
		return nil, ErrAccountImport
	}
	token, err := d.Token()
	if err != nil {
		return nil, ErrAccountImport
	}
	switch token {
	case json.Delim('{'):
		object := map[string]any{}
		for d.More() {
			keyToken, err := d.Token()
			key, ok := keyToken.(string)
			if err != nil || !ok {
				return nil, ErrAccountImport
			}
			if _, duplicate := object[key]; duplicate {
				return nil, ErrAccountImport
			}
			value, err := importJSONValue(d, depth+1)
			if err != nil {
				return nil, ErrAccountImport
			}
			object[key] = value
		}
		end, err := d.Token()
		if err != nil || end != json.Delim('}') {
			return nil, ErrAccountImport
		}
		return object, nil
	case json.Delim('['):
		var array []any
		for d.More() {
			value, err := importJSONValue(d, depth+1)
			if err != nil {
				return nil, ErrAccountImport
			}
			array = append(array, value)
		}
		end, err := d.Token()
		if err != nil || end != json.Delim(']') {
			return nil, ErrAccountImport
		}
		return array, nil
	case json.Delim('}'), json.Delim(']'):
		return nil, ErrAccountImport
	default:
		return token, nil
	}
}

func importString(parents []map[string]any, keys []string, limit int, required bool) (string, bool) {
	value, found := "", false
	for _, parent := range parents {
		for _, key := range keys {
			v, exists := parent[key]
			if !exists {
				continue
			}
			s, ok := v.(string)
			if !ok || s == "" || len(s) > limit || strings.IndexFunc(s, func(r rune) bool { return r < 0x21 || r > 0x7e }) >= 0 || found && s != value {
				return "", false
			}
			value, found = s, true
		}
	}
	return value, found || !required
}

func importMetadataString(parent map[string]any, key string, limit int) (string, bool) {
	v, present := parent[key]
	if !present {
		return "", true
	}
	s, ok := v.(string)
	return s, ok && len(s) <= limit && strings.IndexFunc(s, unicode.IsControl) < 0
}

func importExpiry(parents []map[string]any, now time.Time) (time.Time, bool) {
	var selected time.Time
	for _, parent := range parents {
		for _, key := range []string{"expiration", "expires_at", "expiresAt"} {
			v, exists := parent[key]
			if !exists {
				continue
			}
			var expiry time.Time
			if key == "expiresAt" {
				number, ok := v.(json.Number)
				if !ok {
					return time.Time{}, false
				}
				n, err := strconv.ParseInt(string(number), 10, 64)
				if err != nil || n <= 0 {
					return time.Time{}, false
				}
				if n >= 100000000000 {
					expiry = time.UnixMilli(n)
				} else {
					expiry = time.Unix(n, 0)
				}
			} else {
				s, ok := v.(string)
				if !ok || len(s) > 64 {
					return time.Time{}, false
				}
				var err error
				expiry, err = time.Parse(time.RFC3339Nano, s)
				if err != nil {
					return time.Time{}, false
				}
			}
			if !expiry.After(now) || expiry.Year() > 9999 || !selected.IsZero() && expiry.Unix() != selected.Unix() {
				return time.Time{}, false
			}
			// Integer export timestamps may lose subsecond precision. Keep the
			// earliest agreeing timestamp; never extend validity by rounding.
			if selected.IsZero() || expiry.Before(selected) {
				selected = expiry.UTC()
			}
		}
	}
	return selected, !selected.IsZero()
}

func importOAuthContext(value any) (PrivateJWK, string, bool) {
	context, ok := value.(map[string]any)
	if !ok {
		return PrivateJWK{}, "", false
	}
	pair, keyOK := context["dpop_key_pair"].(map[string]any)
	pkce, pkceOK := context["pkce_pair"].(map[string]any)
	if !keyOK || !pkceOK {
		return PrivateJWK{}, "", false
	}
	private, ok := pair["private_key_jwk"].(map[string]any)
	if !ok {
		return PrivateJWK{}, "", false
	}
	fields := make([]string, 5)
	for i, name := range []string{"kty", "crv", "x", "y", "d"} {
		fields[i], ok = importString([]map[string]any{private}, []string{name}, 128, true)
		if !ok {
			return PrivateJWK{}, "", false
		}
	}
	jwk := PrivateJWK{Kty: fields[0], Crv: fields[1], X: fields[2], Y: fields[3], D: fields[4]}
	if _, err := privateKey(jwk); err != nil {
		return PrivateJWK{}, "", false
	}
	if publicValue, present := pair["public_key_jwk"]; present {
		public, ok := publicValue.(map[string]any)
		if !ok {
			return PrivateJWK{}, "", false
		}
		for i, name := range []string{"kty", "crv", "x", "y"} {
			s, ok := public[name].(string)
			if !ok || s != fields[i] {
				return PrivateJWK{}, "", false
			}
		}
		if _, containsPrivate := public["d"]; containsPrivate {
			return PrivateJWK{}, "", false
		}
	}
	verifier, ok := importString([]map[string]any{pkce}, []string{"code_verifier"}, 128, true)
	if !ok || len(verifier) < 43 || strings.IndexFunc(verifier, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-._~", r))
	}) >= 0 {
		return PrivateJWK{}, "", false
	}
	challenge, ok := importString([]map[string]any{pkce}, []string{"code_challenge"}, 64, true)
	method, methodOK := pkce["code_challenge_method"].(string)
	if !ok || !methodOK || method != "S256" && method != "SHA-256" {
		return PrivateJWK{}, "", false
	}
	digest := sha256.Sum256([]byte(verifier))
	if challenge != base64.RawURLEncoding.EncodeToString(digest[:]) {
		return PrivateJWK{}, "", false
	}
	return jwk, verifier, true
}
