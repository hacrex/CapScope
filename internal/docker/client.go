// Package docker is a minimal Docker Engine API client built on net/http.
// It supports unix:// and tcp:// hosts (the latter for docker-socket-proxy).
package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Client struct {
	podman bool
	base   string
	short  *http.Client // bounded calls
	stream *http.Client // long-lived streams, no overall timeout
}

func New(host string) (*Client, error) {
	return NewForRuntime(host, "docker")
}

// NewForRuntime selects the compatibility API explicitly. A Podman client
// never falls back to Docker or follows redirects off the selected socket.
func NewForRuntime(host, runtime string) (*Client, error) {
	switch runtime {
	case "docker", "":
	case "podman":
		if !strings.HasPrefix(host, "unix:///") {
			return nil, fmt.Errorf("podman requires a local Unix socket")
		}
	default:
		return nil, fmt.Errorf("unsupported engine %q", runtime)
	}
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	u, err := url.Parse(host)
	if err != nil {
		return nil, err
	}
	c := &Client{podman: runtime == "podman"}
	var tr *http.Transport
	switch u.Scheme {
	case "unix":
		sock := u.Path
		tr = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}}
		c.base = "http://docker"
	case "tcp", "http":
		tr = &http.Transport{}
		c.base = "http://" + u.Host
	default:
		return nil, fmt.Errorf("unsupported DOCKER_HOST scheme %q", u.Scheme)
	}
	var transport http.RoundTripper = tr
	var redirect func(*http.Request, []*http.Request) error
	if c.podman {
		transport = readOnlyTransport{tr}
		redirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	c.short = &http.Client{Transport: transport, Timeout: 15 * time.Second, CheckRedirect: redirect}
	c.stream = &http.Client{Transport: transport, CheckRedirect: redirect}
	return c, nil
}

// ---- types ----

type Container struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	Image  string            `json:"Image"`
	State  string            `json:"State"`
	Labels map[string]string `json:"Labels"`
}

type Inspect struct {
	ID           string `json:"Id"`
	Name         string `json:"Name"`
	RestartCount int    `json:"RestartCount"`
	Config       struct {
		Image        string            `json:"Image"`
		Tty          bool              `json:"Tty"`
		Labels       map[string]string `json:"Labels"`
		Env          []string          `json:"Env"`
		User         string            `json:"User"`
		WorkingDir   string            `json:"WorkingDir"`
	} `json:"Config"`
	State struct {
		Status     string `json:"Status"`
		Running    bool   `json:"Running"`
		OOMKilled  bool   `json:"OOMKilled"`
		ExitCode   int    `json:"ExitCode"`
		Error      string `json:"Error"`
		StartedAt  string `json:"StartedAt"`
		FinishedAt string `json:"FinishedAt"`
		Health     struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	HostConfig struct {
		Memory        int64 `json:"Memory"`
		NanoCpus      int64 `json:"NanoCpus"`
		Binds         []string `json:"Binds"`
		Privileged    bool     `json:"Privileged"`
		ReadonlyRootfs bool    `json:"ReadonlyRootfs"`
		PortBindings  map[string][]struct {
			HostIP   string `json:"HostIp,omitempty"`
			HostPort string `json:"HostPort,omitempty"`
		} `json:"PortBindings,omitempty"`
		SecurityOpt  []string `json:"SecurityOpt"`
		RestartPolicy struct {
			Name              string `json:"Name"`
			MaximumRetryCount int    `json:"MaximumRetryCount"`
		} `json:"RestartPolicy"`
	} `json:"HostConfig"`
}

// Info is the subset of GET /info the overview endpoint needs. "Name" is the
// daemon host's machine hostname.
type Info struct {
	Name          string `json:"Name"`
	NCPU          int    `json:"NCPU"`
	MemTotal      int64  `json:"MemTotal"`
	DockerRootDir string `json:"DockerRootDir"`
	ServerVersion string `json:"ServerVersion"`
}

// SystemDF is the subset of GET /system/df used to estimate reclaimable
// storage (the RECLAIMABLE column of `docker system df`).
type SystemDF struct {
	Images []struct {
		Size       int64 `json:"Size"`
		SharedSize int64 `json:"SharedSize"`
		Containers int   `json:"Containers"` // containers currently using the image
	} `json:"Images"`
	Containers []struct {
		SizeRw int64  `json:"SizeRw"`
		State  string `json:"State"`
	} `json:"Containers"`
	Volumes []struct {
		UsageData struct {
			Size     int64 `json:"Size"`
			RefCount int   `json:"RefCount"`
		} `json:"UsageData"`
	} `json:"Volumes"`
	BuildCache []struct {
		Size  int64 `json:"Size"`
		InUse bool  `json:"InUse"`
	} `json:"BuildCache"`
}

type Event struct {
	Type   string `json:"Type"`
	Action string `json:"Action"`
	Actor  struct {
		ID         string            `json:"ID"`
		Attributes map[string]string `json:"Attributes"`
	} `json:"Actor"`
	TimeNano int64 `json:"timeNano"`
}

// ImageInfo is the subset of GET /images/{name}/json the update checker
// needs; both fields are also present on the container inspect call.
type ImageInfo struct {
	ID          string   `json:"Id"`
	RepoDigests []string `json:"RepoDigests"` // "repo@sha256:..." entries
}

// ImageInspect reads an image's metadata. Read-only, like every call here.
func (c *Client) ImageInspect(ctx context.Context, image string) (ImageInfo, error) {
	var ii ImageInfo
	return ii, c.getJSON(ctx, "/images/"+image+"/json", &ii)
}

type LogLine struct {
	TS     time.Time // zero when the daemon gave no timestamp
	Stream string    // "stdout" | "stderr"
	Text   string
}

type cpuStats struct {
	CPUUsage struct {
		TotalUsage  uint64   `json:"total_usage"`
		PercpuUsage []uint64 `json:"percpu_usage"`
	} `json:"cpu_usage"`
	SystemCPUUsage uint64 `json:"system_cpu_usage"`
	OnlineCPUs     uint32 `json:"online_cpus"`
}

type Stats struct {
	CPUStats    cpuStats `json:"cpu_stats"`
	PreCPUStats cpuStats `json:"precpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	Networks map[string]struct {
		RxBytes uint64 `json:"rx_bytes"`
		TxBytes uint64 `json:"tx_bytes"`
	} `json:"networks"`
	BlkioStats struct {
		IoServiceBytesRecursive []struct {
			Op    string `json:"op"`
			Value uint64 `json:"value"`
		} `json:"io_service_bytes_recursive"`
	} `json:"blkio_stats"`
	PidsStats struct {
		Current uint64 `json:"current"`
	} `json:"pids_stats"`
}

type Sample struct {
	CPUPct                                  float64
	Mem, MemLimit, NetRx, NetTx, BlkR, BlkW uint64
	Pids                                    uint64
}

// Sample derives the numbers the UI cares about, using the same formulas as `docker stats`.
func (s Stats) Sample() Sample {
	var sm Sample
	cpuDelta := float64(s.CPUStats.CPUUsage.TotalUsage) - float64(s.PreCPUStats.CPUUsage.TotalUsage)
	sysDelta := float64(s.CPUStats.SystemCPUUsage) - float64(s.PreCPUStats.SystemCPUUsage)
	n := float64(s.CPUStats.OnlineCPUs)
	if n == 0 {
		n = float64(len(s.CPUStats.CPUUsage.PercpuUsage))
	}
	if n == 0 {
		n = 1
	}
	if sysDelta > 0 && cpuDelta >= 0 {
		sm.CPUPct = cpuDelta / sysDelta * n * 100
	}
	mem := s.MemoryStats.Usage
	for _, k := range []string{"inactive_file", "total_inactive_file"} {
		if v, ok := s.MemoryStats.Stats[k]; ok {
			if v < mem {
				mem -= v
			}
			break
		}
	}
	sm.Mem, sm.MemLimit = mem, s.MemoryStats.Limit
	for _, nw := range s.Networks {
		sm.NetRx += nw.RxBytes
		sm.NetTx += nw.TxBytes
	}
	for _, e := range s.BlkioStats.IoServiceBytesRecursive {
		switch strings.ToLower(e.Op) {
		case "read":
			sm.BlkR += e.Value
		case "write":
			sm.BlkW += e.Value
		}
	}
	sm.Pids = s.PidsStats.Current
	return sm
}

// ---- calls ----

func (c *Client) get(ctx context.Context, hc *http.Client, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("docker %s: %s: %s", path, resp.Status, strings.TrimSpace(string(b)))
	}
	return resp, nil
}

func (c *Client) getJSON(ctx context.Context, path string, v any) error {
	resp, err := c.get(ctx, c.short, path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(v)
}

func (c *Client) Ping(ctx context.Context) error {
	resp, err := c.get(ctx, c.short, "/_ping")
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (c *Client) ListContainers(ctx context.Context, all bool) ([]Container, error) {
	var out []Container
	p := "/containers/json"
	if all {
		p += "?all=1"
	}
	return out, c.getJSON(ctx, p, &out)
}

func (c *Client) Inspect(ctx context.Context, id string) (Inspect, error) {
	var out Inspect
	return out, c.getJSON(ctx, "/containers/"+id+"/json", &out)
}

// InspectSize reads a container's writable-layer size in bytes via
// GET /containers/{id}/json?size=true. The daemon walks the layer to measure
// it, so callers cache the result instead of calling it per request.
// A missing SizeRw (some daemons omit it) decodes as 0.
func (c *Client) InspectSize(ctx context.Context, id string) (int64, error) {
	var out struct {
		SizeRw int64 `json:"SizeRw"`
	}
	return out.SizeRw, c.getJSON(ctx, "/containers/"+id+"/json?size=true", &out)
}

// Info reads daemon metadata: machine name, CPU count, total memory, docker
// root directory and server version.
func (c *Client) Info(ctx context.Context) (Info, error) {
	var out Info
	return out, c.getJSON(ctx, "/info", &out)
}

// Version reads GET /version; the result is the daemon version string
// ("28.1.1"), used as a fallback when /info omits ServerVersion.
func (c *Client) Version(ctx context.Context) (string, error) {
	var out struct {
		Version string `json:"Version"`
	}
	return out.Version, c.getJSON(ctx, "/version", &out)
}

// SystemDF reads storage usage. It walks every image, volume and build-cache
// entry and can take seconds on a busy daemon — cache the result.
func (c *Client) SystemDF(ctx context.Context) (SystemDF, error) {
	var out SystemDF
	return out, c.getJSON(ctx, "/system/df", &out)
}

// Reclaimable approximates the RECLAIMABLE column of `docker system df`: the
// storage nothing is using right now.
//
//   - images no container uses, counting only their unshared part so layers
//     shared with other images are never counted twice;
//   - volumes with no referrers (RefCount 0);
//   - build-cache entries not in use;
//   - stopped containers' writable layers.
//
// Not byte-for-byte identical to the CLI's arithmetic, but the same order of
// magnitude, and every unknown/negative Size (-1 from the API) is skipped.
func (df SystemDF) Reclaimable() int64 {
	var n int64
	add := func(v int64) {
		if v > 0 {
			n += v
		}
	}
	for _, im := range df.Images {
		if im.Containers == 0 {
			add(im.Size - im.SharedSize)
		}
	}
	for _, v := range df.Volumes {
		if v.UsageData.RefCount == 0 {
			add(v.UsageData.Size)
		}
	}
	for _, b := range df.BuildCache {
		if !b.InUse {
			add(b.Size)
		}
	}
	for _, c := range df.Containers {
		if !strings.EqualFold(c.State, "running") {
			add(c.SizeRw)
		}
	}
	return n
}

// Logs follows a container's logs until the stream ends or ctx is cancelled.
// tail is "all" or a number; since, when set, is exclusive of earlier lines.
func (c *Client) Logs(ctx context.Context, id string, tty bool, since time.Time, tail string, maxLine int, fn func(LogLine)) error {
	q := url.Values{"follow": {"1"}, "stdout": {"1"}, "stderr": {"1"}, "timestamps": {"1"}}
	if tail != "" && tail != "all" {
		q.Set("tail", tail)
	}
	if !since.IsZero() {
		q.Set("since", c.since(since))
	}
	resp, err := c.get(ctx, c.stream, "/containers/"+id+"/logs?"+q.Encode())
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if tty {
		return readRaw(resp.Body, maxLine, fn)
	}
	return readMultiplexed(resp.Body, maxLine, fn)
}

// Stats streams stats frames (about one per second) until the stream ends.
func (c *Client) Stats(ctx context.Context, id string, fn func(Stats) error) error {
	resp, err := c.get(ctx, c.stream, "/containers/"+id+"/stats?stream=true")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	for {
		var s Stats
		if err := dec.Decode(&s); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if err := fn(s); err != nil {
			return err
		}
	}
}

// Exec runs a command inside a running container and returns its combined stdout/stderr output.
func (c *Client) Exec(ctx context.Context, id string, cmd []string) ([]byte, error) {
	// Create the exec instance.
	type execCreate struct {
		Cmd          []string `json:"Cmd"`
		AttachStdout bool     `json:"AttachStdout"`
		AttachStderr bool     `json:"AttachStderr"`
		Tty          bool     `json:"Tty"`
	}
	body, err := json.Marshal(execCreate{
		Cmd:          cmd,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          false,
	})
	if err != nil {
		return nil, err
	}
	resp, err := c.postJSON(ctx, c.short, "/containers/"+id+"/exec", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var idResp struct{ ID string }
	if err := json.NewDecoder(resp.Body).Decode(&idResp); err != nil {
		return nil, err
	}
	// Start the exec and attach to output.
	type execStart struct {
		Detach bool `json:"Detach"`
		Tty    bool `json:"Tty"`
	}
	startBody, _ := json.Marshal(execStart{Detach: false, Tty: false})
	connResp, err := c.postRaw(ctx, c.stream, "/exec/"+idResp.ID+"/start", startBody)
	if err != nil {
		return nil, err
	}
	defer connResp.Body.Close()
	return io.ReadAll(connResp.Body)
}

// postJSON sends a JSON POST request.
func (c *Client) postJSON(ctx context.Context, hc *http.Client, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return hc.Do(req)
}

// postRaw sends a raw POST request (for exec attach, hijacked connection).
func (c *Client) postRaw(ctx context.Context, hc *http.Client, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Upgrade", "tcp")
	req.Header.Set("Connection", "Upgrade")
	return hc.Do(req)
}

// CreateContainer creates a new container from an image with the given config.
func (c *Client) CreateContainer(ctx context.Context, config ContainerConfig) (string, error) {
	body, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	resp, err := c.postJSON(ctx, c.short, "/containers/create", body)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var idResp struct{ ID string }
	if err := json.NewDecoder(resp.Body).Decode(&idResp); err != nil {
		return "", err
	}
	return idResp.ID, nil
}

// StartContainer starts a previously created container.
func (c *Client) StartContainer(ctx context.Context, id string) error {
	resp, err := c.postJSON(ctx, c.short, "/containers/"+id+"/start", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// StopContainer stops a running container.
func (c *Client) StopContainer(ctx context.Context, id string, timeout *int) error {
	path := "/containers/" + id + "/stop"
	if timeout != nil {
		path += "?t=" + strconv.Itoa(*timeout)
	}
	resp, err := c.postJSON(ctx, c.short, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// RemoveContainer removes a container.
func (c *Client) RemoveContainer(ctx context.Context, id string, force bool) error {
	path := "/containers/" + id
	if force {
		path += "?force=1"
	}
	resp, err := c.postJSON(ctx, c.short, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// PruneBuildCache removes unused build cache.
func (c *Client) PruneBuildCache(ctx context.Context) error {
	resp, err := c.postJSON(ctx, c.short, "/build/prune", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// PruneVolumes removes unused volumes.
func (c *Client) PruneVolumes(ctx context.Context) error {
	resp, err := c.postJSON(ctx, c.short, "/volumes/prune", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// PruneStoppedContainers removes stopped containers.
func (c *Client) PruneStoppedContainers(ctx context.Context) error {
	resp, err := c.postJSON(ctx, c.short, "/containers/prune", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// PruneUnusedImages removes unused images.
func (c *Client) PruneUnusedImages(ctx context.Context) error {
	resp, err := c.postJSON(ctx, c.short, "/images/prune", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// ContainerConfig is the configuration for creating a container.
type ContainerConfig struct {
	Image        string            `json:"Image"`
	Cmd          []string          `json:"Cmd,omitempty"`
	Env          []string          `json:"Env,omitempty"`
	HostConfig   *HostConfig       `json:"HostConfig,omitempty"`
	Labels       map[string]string `json:"Labels,omitempty"`
	Name         string            `json:"Name,omitempty"`
	WorkingDir   string            `json:"WorkingDir,omitempty"`
	User         string            `json:"User,omitempty"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
}

// HostConfig is the host configuration for a container.
type HostConfig struct {
	Binds           []string `json:"Binds,omitempty"`
	Memory          int64    `json:"Memory,omitempty"`
	MemorySwap      int64    `json:"MemorySwap,omitempty"`
	CPUShares       int64    `json:"CPUShares,omitempty"`
	CPUPeriod       int64    `json:"CPUPeriod,omitempty"`
	CPUQuota        int64    `json:"CPUQuota,omitempty"`
	RestartPolicy   struct {
		Name              string `json:"Name"`
		MaximumRetryCount int    `json:"MaximumRetryCount"`
	} `json:"RestartPolicy,omitempty"`
	NetworkMode  string `json:"NetworkMode,omitempty"`
	PortBindings map[string][]struct {
		HostIP   string `json:"HostIp,omitempty"`
		HostPort string `json:"HostPort,omitempty"`
	} `json:"PortBindings,omitempty"`
}

// Events streams container lifecycle events from since onwards.
func (c *Client) Events(ctx context.Context, since time.Time, fn func(Event) error) error {
	q := url.Values{"filters": {`{"type":["container"]}`}}
	if !since.IsZero() {
		q.Set("since", c.since(since))
	}
	resp, err := c.get(ctx, c.stream, "/events?"+q.Encode())
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	for {
		var ev struct {
			Event
			HealthStatus string
		}
		if err := dec.Decode(&ev); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if c.podman {
			normalizePodman(&ev.Event, ev.HealthStatus)
		}
		if err := fn(ev.Event); err != nil {
			return err
		}
	}
}

// ---- log stream decoding ----

func emit(stream, line string, maxLine int, fn func(LogLine)) {
	line = strings.TrimSuffix(line, "\r")
	ll := LogLine{Stream: stream, Text: line}
	if i := strings.IndexByte(line, ' '); i >= 20 && i < 40 {
		if t, err := time.Parse(time.RFC3339Nano, line[:i]); err == nil {
			ll.TS, ll.Text = t, line[i+1:]
		}
	}
	if maxLine > 0 && len(ll.Text) > maxLine {
		ll.Text = ll.Text[:maxLine] + " ...[truncated]"
	}
	fn(ll)
}

// readMultiplexed decodes Docker's 8-byte-header framing used when the container has no TTY.
func readMultiplexed(r io.Reader, maxLine int, fn func(LogLine)) error {
	br := bufio.NewReaderSize(r, 64*1024)
	bufs := map[byte]*bytes.Buffer{1: new(bytes.Buffer), 2: new(bytes.Buffer)}
	names := map[byte]string{1: "stdout", 2: "stderr"}
	flush := func() {
		for k, b := range bufs {
			if b.Len() > 0 {
				emit(names[k], b.String(), maxLine, fn)
				b.Reset()
			}
		}
	}
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			flush()
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return nil
			}
			return err
		}
		n := binary.BigEndian.Uint32(hdr[4:8])
		if n > 1<<24 {
			return fmt.Errorf("log frame too large: %d bytes", n)
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(br, payload); err != nil {
			flush()
			if err == io.ErrUnexpectedEOF {
				return nil
			}
			return err
		}
		st := hdr[0]
		if st != 1 && st != 2 {
			st = 1
		}
		b := bufs[st]
		b.Write(payload)
		for {
			i := bytes.IndexByte(b.Bytes(), '\n')
			if i < 0 {
				break
			}
			emit(names[st], string(b.Next(i + 1)[:i]), maxLine, fn)
		}
		if maxLine > 0 && b.Len() > maxLine*2 {
			emit(names[st], b.String(), maxLine, fn)
			b.Reset()
		}
	}
}

// readRaw decodes the plain stream used when the container has a TTY (stdout and stderr merged).
func readRaw(r io.Reader, maxLine int, fn func(LogLine)) error {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			emit("stdout", strings.TrimSuffix(line, "\n"), maxLine, fn)
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}
