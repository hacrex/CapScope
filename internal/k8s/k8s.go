// Package k8s reads one namespace using the Kubernetes HTTPS API. Only the
// status fields needed by the collector are decoded. Pod specs, annotations,
// environment variables and termination messages never enter a snapshot.
package k8s

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Options struct {
	Endpoint, Namespace, Selector string
	TokenFile, CAFile            string
}

type Client struct {
	opts Options
	http *http.Client
}

var (
	label = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	uid   = regexp.MustCompile(`^[A-Za-z0-9-]{1,128}$`)
)

func validName(name string) bool {
	if len(name) > 253 {
		return false
	}
	for _, part := range strings.Split(name, ".") {
		if len(part) > 63 || !label.MatchString(part) {
			return false
		}
	}
	return true
}

func (opts Options) Validate() error {
	if !label.MatchString(opts.Namespace) || len(opts.Namespace) > 63 {
		return errors.New("K8S_NAMESPACE must name one namespace")
	}
	u, err := url.Parse(opts.Endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return errors.New("K8S_API_URL must be an HTTPS origin")
	}
	return nil
}

func New(opts Options) (*Client, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	opts.Endpoint = strings.TrimSuffix(opts.Endpoint, "/")
	pem, err := os.ReadFile(opts.CAFile)
	if err != nil {
		return nil, fmt.Errorf("read Kubernetes CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("invalid Kubernetes CA")
	}
	if _, err := token(opts.TokenFile); err != nil {
		return nil, err
	}
	return &Client{opts: opts, http: &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			IdleConnTimeout: 30 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func token(path string) (string, error) {
	b, err := os.ReadFile(path)
	s := strings.TrimSpace(string(b))
	if err != nil || s == "" || len(s) > 65536 || strings.ContainsAny(s, " \t\r\n") {
		return "", errors.New("missing or invalid Kubernetes token file")
	}
	return s, nil
}

type StatusError int

func (s StatusError) Error() string { return fmt.Sprintf("Kubernetes API status %d", int(s)) }

func (c *Client) get(ctx context.Context, path string, q url.Values, limit int64) ([]byte, error) {
	// Projected service account tokens rotate while a process is running.
	value, err := token(c.opts.TokenFile)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.opts.Endpoint+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+value)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request to Kubernetes API: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, StatusError(resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, errors.New("incomplete or oversized Kubernetes response")
	}
	return b, nil
}

type Metadata struct {
	Name, Namespace, UID string
}

type Pod struct {
	Metadata Metadata
	Status   struct {
		ContainerStatuses     []Container
		InitContainerStatuses []Container
	}
}

type Container struct {
	Name, Image, ContainerID string
	RestartCount             int
	State, LastState         State
}

type State struct {
	Running    *struct{ StartedAt time.Time }
	Waiting    *struct{ Reason string }
	Terminated *Termination
}

type Termination struct {
	ContainerID, Reason   string
	ExitCode              *int
	Signal                int
	StartedAt, FinishedAt time.Time
}

func (p Pod) Containers() []Container {
	out := make([]Container, 0, len(p.Status.InitContainerStatuses)+len(p.Status.ContainerStatuses))
	out = append(out, p.Status.InitContainerStatuses...)
	return append(out, p.Status.ContainerStatuses...)
}

func (c *Client) podPath() string {
	return "/api/v1/namespaces/" + c.opts.Namespace + "/pods"
}

func (c *Client) validPod(p Pod) bool {
	if p.Metadata.Namespace != c.opts.Namespace || !validName(p.Metadata.Name) || !uid.MatchString(p.Metadata.UID) {
		return false
	}
	for _, s := range p.Containers() {
		if !label.MatchString(s.Name) || len(s.Name) > 63 {
			return false
		}
	}
	return true
}

// ListPods completes the entire paginated list before callers reconcile
// removals. An interrupted list must never be mistaken for an empty namespace.
func (c *Client) ListPods(ctx context.Context) ([]Pod, error) {
	q := url.Values{"limit": {"100"}}
	if c.opts.Selector != "" {
		q.Set("labelSelector", c.opts.Selector)
	}
	var pods []Pod
	for range 100 {
		b, err := c.get(ctx, c.podPath(), q, 16<<20)
		if err != nil {
			return nil, err
		}
		var page struct {
			Metadata struct{ Continue string }
			Items    []Pod
		}
		if json.Unmarshal(b, &page) != nil || page.Items == nil {
			return nil, errors.New("invalid Kubernetes pod list")
		}
		for _, p := range page.Items {
			if !c.validPod(p) {
				return nil, errors.New("invalid pod identity")
			}
			pods = append(pods, p)
		}
		if page.Metadata.Continue == "" {
			return pods, nil
		}
		q.Set("continue", page.Metadata.Continue)
	}
	return nil, errors.New("the Kubernetes pod list exceeded 100 pages")
}

type Line struct {
	Time time.Time
	Text string
}

var ErrChanged = errors.New("pod or container changed during log collection")

// Logs reads a bounded, timestamped tail. Kubernetes addresses logs by name,
// so check the UID and selected execution again before attributing a byte.
func (c *Client) Logs(ctx context.Context, p Pod, ctr Container, previous bool, tail, budget int) ([]Line, error) {
	if !c.validPod(p) || !label.MatchString(ctr.Name) || tail < 1 || budget < 1 {
		return nil, errors.New("invalid pod log request")
	}
	path := c.podPath() + "/" + p.Metadata.Name
	q := url.Values{
		"timestamps": {"true"}, "container": {ctr.Name},
		"tailLines": {strconv.Itoa(tail)}, "limitBytes": {strconv.Itoa(budget)},
		"previous": {strconv.FormatBool(previous)},
	}
	b, err := c.get(ctx, path+"/log", q, int64(budget))
	if err != nil || len(b) == 0 {
		return nil, err
	}
	identity, err := c.get(ctx, path, nil, 4<<20)
	if err != nil {
		return nil, err
	}
	var current Pod
	if json.Unmarshal(identity, &current) != nil || current.Metadata != p.Metadata {
		return nil, ErrChanged
	}
	for _, s := range current.Containers() {
		if s.Name == ctr.Name && s.RestartCount == ctr.RestartCount && sameExecution(ctr, s, previous) {
			var lines []Line
			for raw := range bytes.SplitSeq(b, []byte{'\n'}) {
				ts, msg, ok := bytes.Cut(raw, []byte{' '})
				if !ok {
					continue
				}
				t, err := time.Parse(time.RFC3339Nano, string(ts))
				if err == nil && t.UnixNano() > 0 {
					lines = append(lines, Line{Time: t, Text: string(bytes.TrimSuffix(msg, []byte{'\r'}))})
				}
			}
			return lines, nil
		}
	}
	return nil, ErrChanged
}

func sameExecution(a, b Container, previous bool) bool {
	x, y := a.State, b.State
	if previous {
		x, y = a.LastState, b.LastState
	} else if a.ContainerID != b.ContainerID {
		return false
	}
	if x.Terminated != nil && y.Terminated != nil {
		return x.Terminated.ContainerID == y.Terminated.ContainerID && x.Terminated.FinishedAt.Equal(y.Terminated.FinishedAt)
	}
	return x.Running != nil && y.Running != nil && x.Running.StartedAt.Equal(y.Running.StartedAt)
}
