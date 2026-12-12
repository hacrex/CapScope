// Package k8s provides a Kubernetes collector stub for future P1.3 support.
// It defines the interfaces and types needed to collect logs and metrics
// from Kubernetes pods/containers. Actual k8s client integration requires
// the k8s.io/client-go dependency and is not yet implemented.
package k8s

import (
	"context"
	"fmt"
	"log/slog"
)

// PodInfo is basic information about a Kubernetes pod.
type PodInfo struct {
	Name      string            `json:"name"`
	Namespace string            `json:"namespace"`
	UID       string            `json:"uid"`
	Labels    map[string]string `json:"labels"`
	Status    string            `json:"status"`
	Containers []ContainerInfo  `json:"containers"`
}

// ContainerInfo is basic information about a container within a pod.
type ContainerInfo struct {
	Name    string `json:"name"`
	Image   string `json:"image"`
	ID      string `json:"id"`
	State   string `json:"state"`
	Restart int    `json:"restart"`
}

// Collector collects logs and metrics from Kubernetes.
type Collector struct {
	log *slog.Logger
}

// New creates a Kubernetes collector stub.
func New(log *slog.Logger) *Collector {
	return &Collector{log: log}
}

// ListPods returns pods matching the given label selector. Not yet implemented.
func (c *Collector) ListPods(ctx context.Context, namespace, labelSelector string) ([]PodInfo, error) {
	return nil, fmt.Errorf("kubernetes collector not yet implemented — requires k8s.io/client-go dependency")
}

// CollectLogs collects logs from a pod container. Not yet implemented.
func (c *Collector) CollectLogs(ctx context.Context, pod, namespace, container string, follow bool) error {
	return fmt.Errorf("kubernetes collector not yet implemented")
}

// CollectMetrics collects metrics from a pod container. Not yet implemented.
func (c *Collector) CollectMetrics(ctx context.Context, pod, namespace, container string) error {
	return fmt.Errorf("kubernetes collector not yet implemented")
}

// WatchEvents watches Kubernetes events. Not yet implemented.
func (c *Collector) WatchEvents(ctx context.Context, namespace string) error {
	return fmt.Errorf("kubernetes collector not yet implemented")
}
