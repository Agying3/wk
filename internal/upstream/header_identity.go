package upstream

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"workbuddy2api/internal/auth"
)

// injectClientIdentityHeaders applies only to the desktop header families.
// Browser and mini-program requests keep their own platform declarations.
func (c *Client) injectClientIdentityHeaders(req *http.Request, a *auth.Auth) {
	if c == nil || !c.desktopHeaders() || req == nil || a == nil {
		return
	}
	platform, product := "windows", "WorkBuddy"
	if a.Snapshot().DeviceProfile.IsMac() {
		platform = "macos"
	}
	if a.Region() == auth.RegionGlobal {
		product = "workbuddy-ai"
	}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set("X-Client-Version", c.clientVersion(a))
	req.Header.Set("X-Client-Platform", platform)
	req.Header.Set("X-Client-Product", product)
	// Reusing a request for another account must not retain the first token.
	removeDeviceTokenHeader(req.Header)
	if token := c.resolveDeviceToken(a); token != "" {
		req.Header.Set("X-Device-Token", token)
	}
}

func removeDeviceTokenHeader(header http.Header) {
	for name := range header {
		if strings.EqualFold(name, "X-Device-Token") {
			delete(header, name)
		}
	}
}

const maxDeviceTokenBytes = 8192

func validateDeviceTokenDirectory(dir string) error {
	if dir == "" {
		return nil
	}
	if len(dir) > 4096 || !filepath.IsAbs(dir) || strings.IndexFunc(dir, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		return fmt.Errorf("upstream.device_token_directory must be an absolute directory path without control characters")
	}
	return nil
}

// deviceTokenFilename hashes the region and UID as separate fields. A UID is
// never interpreted as a filesystem path; identical UIDs in two regions have
// different files. Callers may use this rule to install existing SDK tokens.
func deviceTokenFilename(region, uid string) string {
	if (region != auth.RegionCN && region != auth.RegionGlobal) || len(uid) == 0 || len(uid) > 256 {
		return ""
	}
	for i, r := range uid {
		alphaNum := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
		if !alphaNum && (i == 0 || !strings.ContainsRune("._@+-", r)) {
			return ""
		}
	}
	sum := sha256.Sum256([]byte(region + "\x00" + uid))
	return hex.EncodeToString(sum[:]) + ".token"
}

// resolveDeviceToken reads only an operator-supplied, per-account token. There
// is deliberately no shared fallback, token generation, persistence or logging.
// Missing/invalid files simply leave X-Device-Token absent.
func (c *Client) resolveDeviceToken(a *auth.Auth) string {
	if c == nil || a == nil || c.DeviceTokenDirectory == "" || validateDeviceTokenDirectory(c.DeviceTokenDirectory) != nil {
		return ""
	}
	name := deviceTokenFilename(a.Region(), a.Snapshot().UID)
	if name == "" {
		return ""
	}
	root, err := os.OpenRoot(c.DeviceTokenDirectory)
	if err != nil {
		return ""
	}
	defer root.Close()
	// Reject symlinks and special files before opening. OpenRoot also confines
	// path resolution to the configured directory if its contents are changed.
	before, err := root.Lstat(name)
	if err != nil || !before.Mode().IsRegular() || before.Size() > maxDeviceTokenBytes+2 {
		return ""
	}
	f, err := root.Open(name)
	if err != nil {
		return ""
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(before, after) {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxDeviceTokenBytes+3))
	if err != nil {
		return ""
	}
	return parseDeviceToken(raw)
}

// Token files contain one opaque ASCII line, optionally terminated with LF or
// CRLF. Do not infer or manufacture the SDK token format from its appearance.
func parseDeviceToken(raw []byte) string {
	value := string(raw)
	if strings.HasSuffix(value, "\n") {
		value = strings.TrimSuffix(strings.TrimSuffix(value, "\n"), "\r")
	}
	if len(value) == 0 || len(value) > maxDeviceTokenBytes {
		return ""
	}
	for _, b := range []byte(value) {
		if b < 33 || b > 126 {
			return ""
		}
	}
	return value
}
