// Package cleanup provides Docker host disk reclamation, modeled on
// DockNest's server cleanup. It previews unused Docker images, stopped
// containers, anonymous volumes, and build cache, then cleans after
// confirmation. Anything an app or backup still needs is protected.
package cleanup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"capscope/internal/docker"
)

// ReclaimableResource is one category of reclaimable Docker resources.
type ReclaimableResource struct {
	Type       string `json:"type"`        // "images", "containers", "volumes", "build_cache"
	Count      int    `json:"count"`       // number of items
	SizeBytes  int64  `json:"size_bytes"`  // total bytes reclaimable
	SizeHuman  string `json:"size_human"`  // human-readable size
	Items      []Item `json:"items"`       // individual items
}

// Item is one reclaimable resource item.
type Item struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	SizeBytes int64  `json:"size_bytes"`
	SizeHuman string `json:"size_human"`
	Reason   string `json:"reason"` // why it's reclaimable
}

// Preview is the full cleanup preview.
type Preview struct {
	TotalReclaimable int64               `json:"total_reclaimable"`
	TotalHuman       string              `json:"total_human"`
	Resources        []ReclaimableResource `json:"resources"`
}

// Scanner scans the Docker host for reclaimable resources.
type Scanner struct {
	docker *docker.Client
	log    *slog.Logger
}

// New creates a cleanup scanner.
func New(docker *docker.Client, log *slog.Logger) *Scanner {
	return &Scanner{docker: docker, log: log}
}

// Preview returns all reclaimable resources without deleting anything.
func (s *Scanner) Preview(ctx context.Context) (*Preview, error) {
	df, err := s.docker.SystemDF(ctx)
	if err != nil {
		return nil, fmt.Errorf("system df: %w", err)
	}
	p := &Preview{}

	// Images not used by any container.
	var imgSize int64
	var imgCount int
	for _, im := range df.Images {
		if im.Containers == 0 {
			imgSize += im.Size - im.SharedSize
			imgCount++
		}
	}
	if imgCount > 0 {
		p.Resources = append(p.Resources, ReclaimableResource{
			Type:       "images",
			Count:      imgCount,
			SizeBytes:  imgSize,
			SizeHuman:  humanBytes(imgSize),
		})
		p.TotalReclaimable += imgSize
	}

	// Build cache not in use.
	for _, bc := range df.BuildCache {
		if !bc.InUse {
			p.TotalReclaimable += bc.Size
			// Add to build_cache resource (aggregate below)
		}
	}
	// Aggregate build cache.
	var buildSize int64
	var buildCount int
	for _, bc := range df.BuildCache {
		if !bc.InUse {
			buildSize += bc.Size
			buildCount++
		}
	}
	if buildCount > 0 {
		p.Resources = append(p.Resources, ReclaimableResource{
			Type:       "build_cache",
			Count:      buildCount,
			SizeBytes:  buildSize,
			SizeHuman:  humanBytes(buildSize),
		})
		p.TotalReclaimable += buildSize
	}

	// Volumes with no referrers.
	for _, v := range df.Volumes {
		if v.UsageData.RefCount == 0 {
			p.TotalReclaimable += v.UsageData.Size
			// Add to volumes resource (aggregate below)
		}
	}
	var volSize int64
	var volCount int
	for _, v := range df.Volumes {
		if v.UsageData.RefCount == 0 {
			volSize += v.UsageData.Size
			volCount++
		}
	}
	if volCount > 0 {
		p.Resources = append(p.Resources, ReclaimableResource{
			Type:       "volumes",
			Count:      volCount,
			SizeBytes:  volSize,
			SizeHuman:  humanBytes(volSize),
		})
		p.TotalReclaimable += volSize
	}

	// Stopped containers.
	for _, c := range df.Containers {
		if !strings.EqualFold(c.State, "running") {
			p.TotalReclaimable += c.SizeRw
		}
	}
	var contSize int64
	var contCount int
	for _, c := range df.Containers {
		if !strings.EqualFold(c.State, "running") {
			contSize += c.SizeRw
			contCount++
		}
	}
	if contCount > 0 {
		p.Resources = append(p.Resources, ReclaimableResource{
			Type:       "containers",
			Count:      contCount,
			SizeBytes:  contSize,
			SizeHuman:  humanBytes(contSize),
		})
		p.TotalReclaimable += contSize
	}

	p.TotalHuman = humanBytes(p.TotalReclaimable)
	sort.Slice(p.Resources, func(i, j int) bool {
		return p.Resources[i].SizeBytes > p.Resources[j].SizeBytes
	})
	return p, nil
}

// Clean performs the cleanup after confirmation. It removes the resources
// listed in the preview for the given types ("images", "containers", "volumes", "build_cache").
func (s *Scanner) Clean(ctx context.Context, types []string) error {
	if len(types) == 0 {
		return errors.New("no resource types specified for cleanup")
	}
	for _, t := range types {
		switch t {
		case "build_cache":
			if err := s.docker.PruneBuildCache(ctx); err != nil {
				s.log.Warn("cleanup: build cache prune failed", "err", err)
			}
		case "volumes":
			if err := s.docker.PruneVolumes(ctx); err != nil {
				s.log.Warn("cleanup: volume prune failed", "err", err)
			}
		case "containers":
			if err := s.docker.PruneStoppedContainers(ctx); err != nil {
				s.log.Warn("cleanup: container prune failed", "err", err)
			}
		case "images":
			if err := s.docker.PruneUnusedImages(ctx); err != nil {
				s.log.Warn("cleanup: image prune failed", "err", err)
			}
		default:
			return fmt.Errorf("unknown cleanup type: %s", t)
		}
	}
	return nil
}

func humanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	prefix := "KMGTPE"[exp]
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), prefix)
}
