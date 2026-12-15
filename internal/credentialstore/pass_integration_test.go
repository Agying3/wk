//go:build !windows

package credentialstore

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Opt-in only: creates a disposable GPG identity in t.TempDir. It never uses the
// user's keyring, password store, GPG agent or application configuration.
func TestPassEncryptedBackendIntegration(t *testing.T) {
	pass := os.Getenv("WB2API_TEST_PASS_EXECUTABLE")
	if pass == "" {
		t.Skip("isolated pass executable not supplied")
	}
	gpg, e := exec.LookPath("gpg")
	if e != nil {
		t.Fatal("gpg required for explicit integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	// GPG adds Unix socket names to its home. Keep this fixture path short.
	root, e := os.MkdirTemp("", "wb-gpg-")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	gnupg := filepath.Join(root, "gnupg")
	store := filepath.Join(root, "store")
	for _, p := range []string{gnupg, store} {
		if e = os.Mkdir(p, 0700); e != nil {
			t.Fatal(e)
		}
	}
	t.Cleanup(func() { c := exec.Command("gpgconf", "--homedir", gnupg, "--kill", "gpg-agent"); _ = c.Run() })
	env := []string{}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GNUPGHOME=") && !strings.HasPrefix(entry, "PASSWORD_STORE_DIR=") {
			env = append(env, entry)
		}
	}
	env = append(env, "GNUPGHOME="+gnupg, "PASSWORD_STORE_DIR="+store)
	cmd := exec.CommandContext(ctx, gpg, "--batch", "--pinentry-mode", "loopback", "--passphrase", "", "--quick-generate-key", "WB2API isolated fixture <wb2api-test@example.invalid>", "rsa2048", "encr", "1d")
	cmd.Env = env
	var diagnostic bytes.Buffer
	cmd.Stderr = &diagnostic
	if e = cmd.Run(); e != nil {
		t.Fatalf("generate isolated GPG fixture: %v: %s", e, strings.ReplaceAll(diagnostic.String(), root, "[isolated-test-directory]"))
	}
	cmd = exec.CommandContext(ctx, gpg, "--batch", "--with-colons", "--list-keys")
	cmd.Env = env
	raw, e := cmd.Output()
	if e != nil {
		t.Fatal("list isolated GPG fixture")
	}
	var recipient string
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) > 9 && fields[0] == "fpr" {
			recipient = fields[9]
			break
		}
	}
	if recipient == "" {
		t.Fatal("missing isolated encryption recipient")
	}
	if e = os.WriteFile(filepath.Join(store, ".gpg-id"), []byte(recipient+"\n"), 0600); e != nil {
		t.Fatal(e)
	}
	s, e := NewPass(PassOptions{Identity: "isolated-gpg-test", Directory: store, GNUPGHome: gnupg, Executable: pass})
	if e != nil {
		t.Fatal(e)
	}
	ref := "codearts/accounts/ca_test/attempt1"
	record := Record{Version: 1, Generation: 1, AttemptID: "attempt1", Payload: json.RawMessage(`{"secret":"SYNTHETIC_PASS_PAYLOAD"}`)}
	if e = s.Save(ctx, ref, record); e != nil {
		t.Fatal("save encrypted synthetic fixture:", e)
	}
	encrypted, e := os.ReadFile(filepath.Join(store, filepath.FromSlash(ref)+".gpg"))
	if e != nil {
		t.Fatal(e)
	}
	if bytes.Contains(encrypted, []byte("SYNTHETIC_PASS_PAYLOAD")) || json.Valid(encrypted) {
		t.Fatal("password store contains plaintext")
	}
	got, e := s.Load(ctx, ref)
	if e != nil || got.Generation != 1 || got.AttemptID != "attempt1" || !bytes.Equal(got.Payload, record.Payload) {
		t.Fatal("encrypted whole record did not round-trip")
	}
	if e = s.Delete(ctx, ref); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Load(ctx, ref); e != ErrNotFound {
		t.Fatal("deleted secret still readable")
	}
	if e = os.Symlink(root, filepath.Join(store, "escape")); e != nil {
		t.Fatal(e)
	}
	if e = s.Save(ctx, "escape/secret", record); e == nil {
		t.Fatal("symlink allowed outside-store write")
	}
}
