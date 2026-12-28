package config

import (
	"strings"
	"testing"
)

func TestOTLPListenerConfig(t *testing.T) {
	t.Setenv("ALLOW_NO_AUTH", "true")
	t.Setenv("LISTEN", "127.0.0.1:8080")
	t.Setenv("OTEL_LISTEN", "")
	t.Setenv("OTEL_INGEST_TOKEN", "")
	cfg, err := Load()
	if err != nil || cfg.OTELListen != "" {
		t.Fatalf("disabled by default: %v", err)
	}
	t.Setenv("OTEL_LISTEN", "127.0.0.1:4318")
	for _, bad := range []string{"", "short", strings.Repeat(" ", 40)} {
		t.Setenv("OTEL_INGEST_TOKEN", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "OTEL_INGEST_TOKEN") {
			t.Fatal("listener must require a dedicated token")
		}
	}
	t.Setenv("OTEL_INGEST_TOKEN", strings.Repeat("a", 64))
	for _, path := range []string{"v1", "/", "/test/{id}", "/../v1", "/v1//logs", "/a?b"} {
		t.Setenv("OTEL_PATH", path)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "OTEL_PATH") {
			t.Errorf("accepted invalid prefix %q", path)
		}
	}
	t.Setenv("OTEL_PATH", "/custom/otel-v1/")
	cfg, err = Load()
	if err != nil || cfg.OTELPath != "/custom/otel-v1" {
		t.Fatalf("custom path: %q, %v", cfg.OTELPath, err)
	}
}
