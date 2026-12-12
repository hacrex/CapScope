// Package reports provides problem report generation, modeled on DockNest's
// problem reports. It creates pre-filled GitHub issue links with typed
// values only — no names, addresses, paths, or error text are leaked.
// The user reviews what will be shared before submission.
package reports

import (
	"fmt"
	"net/url"
	"strings"
)

// ProblemReport is a typed problem report ready for submission.
type ProblemReport struct {
	// Category is the type of problem: "backup", "restore", "login", "ui", "other".
	Category string `json:"category"`
	// Description is the user's description (typed values only).
	Description string `json:"description"`
	// Steps are the steps to reproduce (typed values only).
	Steps []string `json:"steps"`
	// Expected is what the user expected to happen.
	Expected string `json:"expected"`
	// Actual is what actually happened.
	Actual string `json:"actual"`
	// Version is the CapScope version.
	Version string `json:"version"`
	// IncludeLogs determines whether to include anonymized log snippets.
	IncludeLogs bool `json:"include_logs"`
}

// GitHubURL returns a pre-filled GitHub issue URL for the report.
// Only typed values are included — no server names, IPs, or paths.
func (r *ProblemReport) GitHubURL(repo string) string {
	base := "https://github.com/" + repo + "/issues/new"
	params := url.Values{}
	params.Set("title", fmt.Sprintf("[%s] %s", r.Category, truncate(r.Description, 60)))
	body := r.buildBody()
	params.Set("body", body)
	return base + "?" + params.Encode()
}

// buildBody constructs the issue body from typed fields only.
func (r *ProblemReport) buildBody() string {
	var b strings.Builder
	b.WriteString("## Problem Report\n\n")
	b.WriteString("- **Category:** " + r.Category + "\n")
	b.WriteString("- **Version:** " + r.Version + "\n")
	b.WriteString("- **Description:** " + r.Description + "\n")
	if len(r.Steps) > 0 {
		b.WriteString("\n### Steps to Reproduce\n")
		for i, step := range r.Steps {
			b.WriteString(fmt.Sprintf("%d. %s\n", i+1, step))
		}
	}
	if r.Expected != "" {
		b.WriteString("\n### Expected\n" + r.Expected + "\n")
	}
	if r.Actual != "" {
		b.WriteString("\n### Actual\n" + r.Actual + "\n")
	}
	b.WriteString("\n---\n*Submitted via CapScope problem report*")
	return b.String()
}

// truncate truncates a string to n characters, adding "…" if truncated.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// String returns the formatted report body.
func (r *ProblemReport) String() string {
	return r.buildBody()
}

// Validate checks that the report has required fields.
func (r *ProblemReport) Validate() error {
	if r.Category == "" {
		return fmt.Errorf("category is required")
	}
	if r.Description == "" {
		return fmt.Errorf("description is required")
	}
	return nil
}
