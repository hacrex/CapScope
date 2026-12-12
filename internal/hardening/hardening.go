// Package hardening provides a Docker host/container hardening scorecard,
// modeled on DockNest's hardening score. It grades each container A–F with
// plain-text remediation steps for each finding. Read-only: never changes
// the container.
package hardening

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"capscope/internal/docker"
)

// Finding is a single security finding on a container.
type Finding struct {
	ID       string `json:"id"`        // e.g. "docker-socket-mounted"
	Title    string `json:"title"`     // human-readable title
	Severity string `json:"severity"`  // "critical", "high", "medium", "low"
	Detail   string `json:"detail"`    // plain-text explanation
	Fix      string `json:"fix"`       // plain-text remediation step
}

// Report is the hardening report for one container.
type Report struct {
	ContainerID string     `json:"container_id"`
	Container   string     `json:"container"`
	Image       string     `json:"image"`
	Grade       string     `json:"grade"`     // "A" through "F"
	Score       int        `json:"score"`     // 0-100
	Findings    []Finding  `json:"findings"`
	CheckedAt   int64      `json:"checked_at"` // unix ms
}

// Scanner inspects containers and produces hardening reports.
type Scanner struct {
	docker *docker.Client
	log    *slog.Logger
}

// New creates a hardening scanner.
func New(docker *docker.Client, log *slog.Logger) *Scanner {
	return &Scanner{docker: docker, log: log}
}

// Scan scans one container and returns a hardening report.
func (s *Scanner) Scan(ctx context.Context, id string) (*Report, error) {
	insp, err := s.docker.Inspect(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("inspect: %w", err)
	}
	r := &Report{
		ContainerID: id,
		Container:   strings.TrimPrefix(insp.Name, "/"),
		Image:       insp.Config.Image,
		CheckedAt:   time.Now().UnixMilli(),
	}
	findings := s.checkContainer(insp)
	r.Findings = findings
	r.Score, r.Grade = score(findings)
	sort.Slice(r.Findings, func(i, j int) bool {
		return severityRank(r.Findings[i].Severity) < severityRank(r.Findings[j].Severity)
	})
	return r, nil
}

// checkContainer examines the container's inspect data for security issues.
func (s *Scanner) checkContainer(insp docker.Inspect) []Finding {
	var findings []Finding

	// Check 1: Docker socket mounted.
	if socketMounted(insp.HostConfig.Binds) {
		findings = append(findings, Finding{
			ID:       "docker-socket-mounted",
			Title:    "Docker socket mounted in container",
			Severity: "critical",
			Detail:   "The container has access to the Docker socket (/var/run/docker.sock), giving it full control over the Docker daemon.",
			Fix:      "Remove the /var/run/docker.sock bind mount. If the container needs Docker access, use a read-only socket proxy instead.",
		})
	}

	// Check 2: Privileged mode.
	if insp.HostConfig.Privileged {
		findings = append(findings, Finding{
			ID:       "privileged-container",
			Title:    "Container runs in privileged mode",
			Severity: "critical",
			Detail:   "The container runs with --privileged, bypassing most security restrictions and giving it access to all host devices.",
			Fix:      "Remove --privileged. Use specific capabilities (--cap-add) instead of full privileges.",
		})
	}

	// Check 3: Root user.
	if insp.Config.User == "" || insp.Config.User == "root" {
		findings = append(findings, Finding{
			ID:       "root-user",
			Title:    "Container runs as root",
			Severity: "high",
			Detail:   "The container runs as the root user. A container escape would give the attacker root on the host.",
			Fix:      "Add a non-root user to the image and run with --user or USER directive in Dockerfile.",
		})
	}

	// Check 4: No memory limit.
	if insp.HostConfig.Memory == 0 {
		findings = append(findings, Finding{
			ID:       "no-memory-limit",
			Title:    "No memory limit set",
			Severity: "medium",
			Detail:   "The container has no memory limit. A memory leak could exhaust host memory.",
			Fix:      "Set a memory limit with --memory or the memory key in Compose.",
		})
	}

	// Check 5: Ports exposed to 0.0.0.0.
	if portsExposedPublicly(insp.HostConfig.PortBindings) {
		findings = append(findings, Finding{
			ID:       "public-ports",
			Title:    "Ports exposed to all interfaces",
			Severity: "medium",
			Detail:   "The container publishes ports on 0.0.0.0 (all network interfaces), making them accessible from outside the host.",
			Fix:      "Bind ports to 127.0.0.1 (localhost) only, or use a reverse proxy for external access.",
		})
	}

	// Check 6: Read-only root filesystem not set.
	if !insp.HostConfig.ReadonlyRootfs {
		findings = append(findings, Finding{
			ID:       "writable-rootfs",
			Title:    "Writable root filesystem",
			Severity: "low",
			Detail:   "The container's root filesystem is writable. An attacker who gains code execution can modify the container's filesystem.",
			Fix:      "Run with --read-only and mount temporary volumes with --tmpfs where needed.",
		})
	}

	// Check 7: No new-privileges security opt.
	if !noNewPrivileges(insp.HostConfig.SecurityOpt) {
		findings = append(findings, Finding{
			ID:       "no-new-privileges-missing",
			Title:    "No new privileges not set",
			Severity: "low",
			Detail:   "The container does not set --security-opt=no-new-privileges, allowing processes to gain more privileges than they started with.",
			Fix:      "Add --security-opt=no-new-privileges to prevent privilege escalation.",
		})
	}

	return findings
}

func socketMounted(binds []string) bool {
	for _, b := range binds {
		if strings.Contains(b, "/var/run/docker.sock") {
			return true
		}
	}
	return false
}

func portsExposedPublicly(bindings map[string][]struct {
	HostIP   string `json:"HostIp,omitempty"`
	HostPort string `json:"HostPort,omitempty"`
}) bool {
	for _, bindings := range bindings {
		for _, b := range bindings {
			if b.HostIP == "" || b.HostIP == "0.0.0.0" {
				return true
			}
		}
	}
	return false
}

func noNewPrivileges(securityOpts []string) bool {
	for _, opt := range securityOpts {
		if opt == "no-new-privileges" {
			return true
		}
	}
	return false
}

func severityRank(s string) int {
	switch s {
	case "critical":
		return 0
	case "high":
		return 1
	case "medium":
		return 2
	case "low":
		return 3
	}
	return 4
}

func score(findings []Finding) (int, string) {
	score := 100
	for _, f := range findings {
		switch f.Severity {
		case "critical":
			score -= 25
		case "high":
			score -= 15
		case "medium":
			score -= 10
		case "low":
			score -= 5
		}
	}
	if score < 0 {
		score = 0
	}
	var grade string
	switch {
	case score >= 90:
		grade = "A"
	case score >= 80:
		grade = "B"
	case score >= 70:
		grade = "C"
	case score >= 60:
		grade = "D"
	default:
		grade = "F"
	}
	return score, grade
}

// ScanAll scans all running containers and returns reports.
func (s *Scanner) ScanAll(ctx context.Context) ([]*Report, error) {
	containers, err := s.docker.ListContainers(ctx, false)
	if err != nil {
		return nil, err
	}
	var reports []*Report
	for _, c := range containers {
		r, err := s.Scan(ctx, c.ID)
		if err != nil {
			s.log.Warn("hardening: scan failed", "container", c.ID, "err", err)
			continue
		}
		reports = append(reports, r)
	}
	return reports, nil
}
