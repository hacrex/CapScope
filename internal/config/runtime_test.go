package config

import (
	"strings"
	"testing"
)

func TestRuntimeSelection(t *testing.T) {
	t.Setenv("AUTH_PASS", "test-only")
	t.Setenv("DOCKER_HOST", "tcp://example.invalid:2375")
	t.Setenv("CONTAINER_RUNTIME", "")
	if c, err := Load(); err != nil || c.Runtime != "docker" || c.DockerHost != "tcp://example.invalid:2375" {
		t.Fatalf("unexpected Docker defaults: %v", err)
	}
	t.Setenv("CONTAINER_RUNTIME", "podman")
	for _, bad := range []string{"", "podman.sock", "tcp://host:2375", "/tmp/../run/a", "/tmp/a?x"} {
		t.Setenv("PODMAN_SOCKET", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PODMAN_SOCKET") {
			t.Errorf("accepted %q", bad)
		}
	}
	t.Setenv("PODMAN_SOCKET", "/run/user/1000/podman/podman.sock")
	if c, err := Load(); err != nil || c.DockerHost != "unix:///run/user/1000/podman/podman.sock" {
		t.Fatalf("unexpected Podman host %q: %v", c.DockerHost, err)
	}
	t.Setenv("CONTAINER_RUNTIME", "unknown")
	if _, err := Load(); err == nil {
		t.Fatal("unsupported engine fell back to Docker")
	}
}
