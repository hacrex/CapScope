package config

import (
	"strings"
	"testing"
)

func TestLocalAuthDeploymentDefaults(t *testing.T) {
	t.Setenv("AUTH_PROVIDER", "local")
	t.Setenv("ALLOW_NO_AUTH", "false")
	t.Setenv("LISTEN", ":8080")
	for _, pass := range []string{"", " ", "change-me", " CHANGEme "} {
		t.Setenv("AUTH_PASS", pass)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AUTH_PASS") {
			t.Errorf("accepted empty or example password")
		}
	}
	t.Setenv("AUTH_PASS", "")
	t.Setenv("ALLOW_NO_AUTH", "true")
	for _, addr := range []string{":8080", "0.0.0.0:8080", "[::]:8080", "192.0.2.1:8080", "bad-address"} {
		t.Setenv("LISTEN", addr)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Errorf("accepted unauthenticated bind %q: %v", addr, err)
		}
	}
	for _, addr := range []string{"127.0.0.1:8080", "[::1]:8080"} {
		t.Setenv("LISTEN", addr)
		if _, err := Load(); err != nil {
			t.Errorf("local development bind %q: %v", addr, err)
		}
	}
	t.Setenv("ALLOW_NO_AUTH", "false")
	t.Setenv("AUTH_PASS", "unique-test-passphrase")
	t.Setenv("LISTEN", ":8080")
	cfg, err := Load()
	if err != nil || cfg.AllowNoAuth || !cfg.Redact || !cfg.AnonIPS {
		t.Fatalf("unexpected local auth or privacy defaults: %v", err)
	}
}
