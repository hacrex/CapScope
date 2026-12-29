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

func TestKubernetesConfiguration(t *testing.T) {
	t.Setenv("AUTH_PASS", "test-only")
	t.Setenv("CONTAINER_RUNTIME", "kubernetes")
	t.Setenv("DOCKER_HOST", "unix:///unused")
	t.Setenv("K8S_NAMESPACE", "")
	if _, err := Load(); err == nil {
		t.Fatal("namespace was optional")
	}
	t.Setenv("K8S_NAMESPACE", "ops")
	c, err := Load()
	if err != nil || c.DockerHost != "" || c.KubeMetrics || c.KubeBackOff || c.Kube.Namespace != "ops" {
		t.Fatalf("unexpected Kubernetes settings: %v", err)
	}
	t.Setenv("K8S_BACKOFF_EVENTS", "true")
	if c, err := Load(); err != nil || !c.KubeBackOff {
		t.Fatalf("could not opt into restart warnings: %v", err)
	}
	t.Setenv("K8S_POLL_INTERVAL", "100ms")
	if _, err := Load(); err == nil {
		t.Fatal("accepted excessive polling rate")
	}
}
