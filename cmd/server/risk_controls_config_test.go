package main

import (
	"encoding/json"
	"testing"
)

func TestRiskControlsConfigExplicitOptOut(t *testing.T) {
	c := Default()
	if !c.Upstream.ConnPoolPerCredential || c.Upstream.RestrictionHoldSeconds != 1800 {
		t.Fatal("missing isolation or restriction hold defaults")
	}
	if err := json.Unmarshal([]byte(`{"upstream":{"conn_pool_per_credential":false,"restriction_hold_seconds":0,"client_version_cn":"5.9.3"}}`), c); err != nil {
		t.Fatal(err)
	}
	if err := c.normalize(); err != nil {
		t.Fatal(err)
	}
	if c.Upstream.ConnPoolPerCredential || c.Upstream.RestrictionHoldSeconds != 0 || c.Upstream.ClientVersionCN != "5.9.3" {
		t.Fatal("explicit rollback or version override lost")
	}
}

func TestRiskControlsConfigRejectsInvalidLimits(t *testing.T) {
	for _, apply := range []func(*Config){
		func(c *Config) { c.Upstream.ConnPoolMaxIdentities = -1 },
		func(c *Config) { c.Upstream.ConnPoolMaxIdentities = 32769 },
		func(c *Config) { c.Upstream.ConnPoolIdleSeconds = -1 },
		func(c *Config) { c.Upstream.RestrictionHoldSeconds = -1 },
		func(c *Config) { c.Upstream.RestrictionHoldSeconds = 86401 },
	} {
		c := Default()
		apply(c)
		if err := c.normalize(); err == nil {
			t.Fatal("invalid risk-control limit accepted")
		}
	}
}
