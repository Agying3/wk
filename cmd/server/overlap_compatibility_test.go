//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func compatibilityConfig(t *testing.T, upstreamJSON string) *Config {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"auths", "data"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(map[string]any{
		"auth_dir": filepath.Join(dir, "auths"), "state_file": filepath.Join(dir, "data", "state.json"),
		"upstream": json.RawMessage(upstreamJSON),
	})
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestOverlapUpstreamPreservesProtocolOneBytes(t *testing.T) {
	c := compatibilityConfig(t, `{"timeout_seconds":600,"stream_timeout_seconds":600,"stream_idle_seconds":120}`)
	raw, _ := json.Marshal(c.Upstream)
	got, err := overlapUpstreamJSON(c, raw)
	if err != nil {
		t.Fatal(err)
	}
	// Exact declaration order and historical implicit defaults from the
	// deployed protocol-1 struct, rather than a map with sorted keys.
	want := `{"header_profile":"desktop","client_version_cn":"5.9.3","client_version_global":"5.9.4","cli_version":"2.165.0","model_optimization":false,"refresh_identity_check":"best_effort","web_auth_mode":"auto","reasoning_summary_auto":true`
	if !bytes.HasPrefix(got, []byte(want)) {
		t.Fatalf("legacy upstream bytes differ: %s", got)
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(got, &values); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"conn_pool_per_credential", "conn_pool_max_identities", "conn_pool_idle_seconds", "restriction_hold_seconds"} {
		if _, ok := values[key]; ok {
			t.Fatalf("release default changed protocol-1 bytes: %s", key)
		}
	}
	if c.Upstream.ClientVersionCN != "5.11.3" || !c.Upstream.ConnPoolPerCredential || c.Upstream.RestrictionHoldSeconds != 1800 {
		t.Fatal("compatibility projection changed runtime settings")
	}
}

func TestOverlapExplicitRiskOverridesRemainFenced(t *testing.T) {
	for _, input := range []string{
		`{"client_version_cn":"5.11.3"}`, `{"client_version_global":"5.11.7"}`, `{"cli_version":"2.176.0"}`,
		`{"conn_pool_per_credential":false}`, `{"conn_pool_max_identities":1024}`,
		`{"conn_pool_idle_seconds":301}`, `{"restriction_hold_seconds":0}`,
	} {
		t.Run(input, func(t *testing.T) {
			c := compatibilityConfig(t, input)
			implicit := Default()
			implicit.AuthDir, implicit.StateFile = c.AuthDir, c.StateFile
			a, err := overlapFingerprint(implicit)
			if err != nil {
				t.Fatal(err)
			}
			b, err := overlapFingerprint(c)
			if err != nil || a == b {
				t.Fatal("explicit override failed to change fingerprint", err)
			}
		})
	}
}

func TestOverlapEnvironmentVersionOverrideRemainsFenced(t *testing.T) {
	t.Setenv("WB2A_CLIENT_VERSION_CN", "5.11.3")
	c := compatibilityConfig(t, `{}`)
	raw, _ := json.Marshal(c.Upstream)
	got, err := overlapUpstreamJSON(c, raw)
	if err != nil || !bytes.Contains(got, []byte(`"client_version_cn":"5.11.3"`)) {
		t.Fatal("environment override was projected to an implicit version", err)
	}
}
