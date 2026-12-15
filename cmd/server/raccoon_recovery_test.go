package main

import "testing"

func TestRaccoonRecoveryConfig(t *testing.T) {
	c := RaccoonConfig{Enabled: true, CredentialBackend: "pass", BackendIdentity: "test", PassDirectory: t.TempDir()}
	for _, s := range []string{"", "off", "30m", "1m", "24h"} {
		c.RecoveryInterval = s
		c.RenewBefore = s
		if err := c.validate(); err != nil {
			t.Fatal(s, err)
		}
	}
	for _, s := range []string{"-1m", "30", "59s", "25h", "bad"} {
		c.RecoveryInterval = s
		c.RenewBefore = s
		if err := c.validate(); err == nil {
			t.Fatal(s)
		}
		c.RenewBefore = ""
		if c.validate() == nil {
			t.Fatal(s)
		}
	}
}
