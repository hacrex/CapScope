// Package update provides an opt-in update center for CapScope, modeled on
// DockNest's Update Center. It checks the container registry for newer
// images and reports available updates. It never contacts GitHub or any
// external service until the administrator opts in (UPDATE_CHECK=true).
package update

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// CheckResult is the result of an update check.
type CheckResult struct {
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version"`
	UpdateAvailable bool  `json:"update_available"`
	Image          string `json:"image"`
	CheckedAt      int64  `json:"checked_at"` // unix ms
	Error          string `json:"error,omitempty"`
}

// Checker checks for CapScope updates.
type Checker struct {
	currentVersion string
	image          string
	checkInterval  time.Duration
	http           *http.Client
	log            *slog.Logger
	// lastResult caches the most recent check result.
	lastResult *CheckResult
	mu         *sync.RWMutex
}

// New creates an update checker.
func New(currentVersion, image string, checkInterval time.Duration, log *slog.Logger) *Checker {
	return &Checker{
		currentVersion: currentVersion,
		image:          image,
		checkInterval:  checkInterval,
		http:           &http.Client{Timeout: 10 * time.Second},
		log:            log,
		mu:             &sync.RWMutex{},
	}
}

// Check performs an update check against the container registry.
func (c *Checker) Check(ctx context.Context) *CheckResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	result := &CheckResult{
		CurrentVersion: c.currentVersion,
		Image:          c.image,
		CheckedAt:      time.Now().UnixMilli(),
	}
	// Query the registry for the latest tag. We use the GitHub Container
	// Registry API (no auth required for public images).
	latest, err := c.latestTag(ctx)
	if err != nil {
		result.Error = err.Error()
		c.log.Warn("update: check failed", "err", err)
		c.lastResult = result
		return result
	}
	result.LatestVersion = latest
	result.UpdateAvailable = latest != "" && latest != c.currentVersion
	c.lastResult = result
	c.log.Info("update: check complete", "current", c.currentVersion, "latest", latest, "update_available", result.UpdateAvailable)
	return result
}

// LastResult returns the most recent check result, or nil if none has run.
func (c *Checker) LastResult() *CheckResult {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.lastResult == nil {
		return nil
	}
	out := *c.lastResult
	return &out
}

// latestTag queries the registry for the latest tag of the CapScope image.
func (c *Checker) latestTag(ctx context.Context) (string, error) {
	// Parse image name: ghcr.io/hacrex/capscope -> ghcr.io/hacrex/capscope
	// Use the GitHub Container Registry API to list tags.
	apiURL := "https://ghcr.io/v2/hacrex/capscope/tags/list"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("registry returned %s: %s", resp.Status, string(body))
	}
	var list struct {
		Tags []string `json:"tags"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return "", err
	}
	if len(list.Tags) == 0 {
		return "", nil
	}
	// Return the lexicographically latest tag (semver sorting would be better
	// but lexicographic works for tags like v0.15, v0.16, etc.).
	latest := list.Tags[0]
	for _, t := range list.Tags[1:] {
		if t > latest {
			latest = t
		}
	}
	return latest, nil
}
