// Package collector watches Docker, follows logs and stats for each running
// container, persists them, and writes a crash snapshot when a container dies.
package collector

import (
	"context"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oschwald/geoip2-golang"

	"capscope/internal/access"
	"capscope/internal/alerts"
	"capscope/internal/config"
	"capscope/internal/docker"
	"capscope/internal/hub"
	"capscope/internal/logproc"
	"capscope/internal/pipeline"
	"capscope/internal/store"
)

type Manager struct {
	cfg config.Config
	dk  *docker.Client
	st  *store.Store
	hub *hub.Hub
	log *slog.Logger

	lines         chan store.LogRow
	accessRows    chan store.AccessRow
	accDet        access.Detector
	accDropped    atomic.Int64
	lineDropped   atomic.Int64 // log rows dropped when the writer channel is full
	linesIngested atomic.Int64 // log rows accepted into the ingestion pipeline

	mu      sync.Mutex
	tracked map[string]*tracker
	lastTS  map[string]logPosition // last accepted timestamp and number of lines at that instant
	// Flags from oom/kill events of containers without a tracker, kept so a
	// death replayed after downtime (C8) is still classified correctly.
	pending map[string]pendingEv

	// lastUnhealthy is the unix ms of the last unhealthy snapshot per
	// container, used to deduplicate health_status events that fire on every
	// health check interval while a container stays unhealthy.
	lastUnhealthy map[string]int64

	curMu    sync.Mutex
	curSaved int64 // last Docker event cursor persisted to the store (ns)

	// A6: fan-out target for alert-relevant container events. Set with
	// SetEventSink (main wires it to the alerts engine); nil disables it.
	evSink func(alerts.ContainerEvent)

	// sink routes collected rows (serve: SQLite+hub; agent: transport stream).
	sink Sink

	// trackIf, when set, filters which discovered containers get tracked
	// (agent mode: DockerFilter label selector).
	trackIf func(docker.Container) bool

	// pipe is the logs→metrics pipeline engine (Phase 2). When set, every log
	// row is evaluated against compiled pipelines and matching rows emit
	// MetricPoints into the same metrics table.
	pipe *pipeline.Engine

	// hostID is this CapScope instance's host identifier. Trackers created by
	// this manager inherit it so Containers(hostID) can filter by host. Empty
	// in serve mode unless AGENT_HOST_ID is set; set to the agent's host ID in
	// agent mode.
	hostID string

	// host samples the host machine's own CPU and memory usage from
	// /proc/stat and /proc/meminfo. Nil in agent mode (no local UI to chart
	// it); the sampler itself is cheap and reads only /proc.
	host *HostSampler

	// geoip resolves client IPs to country codes for access-log rows (C9.7).
	// Nil when GEOIP_DB is not configured.
	geoip *geoip2.Reader
}

// pendingEv is an event flag waiting for its container's die event.
type pendingEv struct {
	ts  int64 // event time, unix ns
	oom bool
	sig string
}

const (
	maxCatchUp = 24 * time.Hour // longest event gap replayed from the Docker buffer on startup
	maxPending = 10 * time.Minute
)

func NewManager(cfg config.Config, dk *docker.Client, st *store.Store, h *hub.Hub, log *slog.Logger) *Manager {
	m := &Manager{
		cfg: cfg, dk: dk, st: st, hub: h, log: log,
		// Sized to bridge one writer flush (batches break at 1000 rows or
		// 250 ms), not to be a deep queue. The slot arrays are allocated
		// eagerly and each row may carry up to MaxLineBytes of text, so a
		// deep buffer is retained memory that only ever fills under write
		// pressure — where the non-blocking send drops and counts instead.
		lines:         make(chan store.LogRow, cfg.WriterBuffer),
		accessRows:    make(chan store.AccessRow, 1024),
		accDet:        access.NewDetector(cfg.AccessLog),
		tracked:       map[string]*tracker{},
		lastTS:        map[string]logPosition{},
		pending:       map[string]pendingEv{},
		lastUnhealthy: map[string]int64{},
		hostID:        cfg.AgentHostID,
	}
	// Host-level metrics (host CPU/mem) are charted beside per-container
	// metrics in /api/overview. The sampler reads /proc directly and is
	// independent of Docker; skip it in agent mode where there is no local UI.
	if st != nil && cfg.Runtime != "kubernetes" {
		m.host = NewHostSampler()
	}
	// GeoIP country labels for access-log rows (C9.7): open the MMDB once and
	// reuse it for every lookup. The reader is safe for concurrent use.
	if cfg.GeoIPDB != "" {
		if r, err := geoip2.Open(cfg.GeoIPDB); err == nil {
			m.geoip = r
			m.log.Info("geoip: country database loaded", "path", cfg.GeoIPDB)
		} else {
			m.log.Warn("geoip: cannot open database, country labels disabled", "path", cfg.GeoIPDB, "err", err)
		}
	}
	m.sink = storeSink{st: st, h: h}
	return m
}

// Sink is where collected rows go. serve mode writes to SQLite + the hub;
// agent mode streams them over the transport to a remote hub. The manager
// routes every write path through the sink so the same collection logic
// (log following, stats, events) serves both modes.
type Sink interface {
	UpsertContainer(c store.ContainerRow) error
	InsertLogs(rows []store.LogRow) error
	InsertMetric(containerID, app string, p store.MetricPoint) error
	InsertAccess(rows []store.AccessRow) error
	Publish(rows []store.LogRow)
}

// storeSink persists to SQLite and publishes live rows to the hub (serve mode).
type storeSink struct {
	st *store.Store
	h  *hub.Hub
}

func (s storeSink) UpsertContainer(c store.ContainerRow) error {
	return s.st.UpsertContainer(c)
}

func (s storeSink) InsertLogs(rows []store.LogRow) error {
	return s.st.InsertLogs(rows)
}

func (s storeSink) InsertMetric(containerID, app string, p store.MetricPoint) error {
	return s.st.InsertMetric(containerID, app, p)
}

func (s storeSink) InsertAccess(rows []store.AccessRow) error {
	return s.st.InsertAccess(rows)
}

func (s storeSink) Publish(rows []store.LogRow) {
	s.h.Publish(rows)
}

// NewManagerWithSink is like NewManager but takes an explicit sink. A nil
// store is valid (agent mode): snapshot/state persistence is skipped and all
// rows flow through the sink.
func NewManagerWithSink(cfg config.Config, dk *docker.Client, st *store.Store, h *hub.Hub, sink Sink, log *slog.Logger) *Manager {
	if sink == nil {
		sink = storeSink{st: st, h: h}
	}
	m := NewManager(cfg, dk, st, h, log)
	m.sink = sink
	return m
}

// SetEventSink wires the fan-out callback for container lifecycle events
// (A6). main connects it to the alerts engine after both are built; the
// callback must be cheap and non-blocking (the engine's is).
func (m *Manager) SetEventSink(fn func(alerts.ContainerEvent)) { m.evSink = fn }

// SetTrackIf restricts which discovered containers get tracked. Used by agent
// mode for Docker label filtering (DOCKER_FILTER).
func (m *Manager) SetTrackIf(fn func(docker.Container) bool) { m.trackIf = fn }

// SetPipelineEngine attaches the logs→metrics pipeline engine (Phase 2). When
// set, every log row is evaluated against compiled pipelines and matching rows
// emit MetricPoints into the same metrics table.
func (m *Manager) SetPipelineEngine(eng *pipeline.Engine) { m.pipe = eng }

// CurrentImages implements alerts.ImageLister for the update checker (A7):
// the image of every tracked container, one entry per container. The updater
// deduplicates replicas itself.
func (m *Manager) CurrentImages(ctx context.Context) []alerts.ImageRef {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]alerts.ImageRef, 0, len(m.tracked))
	for _, t := range m.tracked {
		out = append(out, alerts.ImageRef{App: t.app, Container: t.name, Image: t.image})
	}
	return out
}

// ContainerInfo is the live view returned by the API.
type ContainerInfo struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	App      string  `json:"app"`
	Replica  string  `json:"replica"`
	Image    string  `json:"image"`
	HostID   string  `json:"host_id"`
	Started  int64   `json:"started"`
	CPU      float64 `json:"cpu"`
	Mem      int64   `json:"mem"`
	MemLimit int64   `json:"mem_limit"`
	SampleTS int64   `json:"sample_ts"`
	// SizeRW is the writable-layer size in bytes from inspect?size=true:
	// -1 until the first measurement (see sizeLoop).
	SizeRW int64 `json:"size_rw"`
	// GitCommit is the git commit SHA from Docker image labels
	// (org.opencontainers.image.revision).
	GitCommit string `json:"git_commit,omitempty"`
	// Health is the container's last known Docker health status
	// ("healthy", "unhealthy", "starting", "no"; "" when no health check is
	// configured). Updated on health_status events.
	Health string `json:"health,omitempty"`
	// SwarmNodeID is the Docker Swarm node ID the container runs on
	// (com.docker.swarm.node.id label). Empty for standalone Docker.
	SwarmNodeID string `json:"swarm_node_id,omitempty"`
}

func (m *Manager) Containers(hostID string) []ContainerInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ContainerInfo, 0, len(m.tracked))
	for _, t := range m.tracked {
		if hostID != "" && t.hostID != hostID {
			continue
		}
		out = append(out, t.info())
	}
	return out
}

// HostID is this instance's host identity: empty in serve mode unless
// AGENT_HOST_ID is set. /api/overview uses it to decide whether a ?host=
// filter names the local daemon (fill the host block) or a remote host
// (report only the id/name and hide the rest).
func (m *Manager) HostID() string { return m.hostID }

// HostCurrent returns the newest host CPU% (0-100 of total capacity) and mem%
// (0-100 of MemTotal) readings, or (0, 0) until the first sample lands.
func (m *Manager) HostCurrent() (cpu, mem float64) {
	if m.host == nil {
		return 0, 0
	}
	return m.host.Current()
}

// HostSeries returns bucketed host CPU% and mem% series matching the overview
// grid (60 buckets of 10s ending at nowMs). Empty when no samples exist yet.
func (m *Manager) HostSeries(nowMs int64) (cpu, mem Series) {
	if m.host == nil {
		empty := Series{StepMS: OverviewHistStepMS, V: []float64{}}
		return empty, empty
	}
	return m.host.Series(nowMs)
}

// Ingested returns the total number of log rows accepted into the ingestion
// pipeline (prometheus: capscope_ingest_lines_total).
func (m *Manager) Ingested() int64 { return m.linesIngested.Load() }

// DroppedLines returns the total number of log rows dropped by write pressure
// (prometheus: capscope_dropped_lines_total).
func (m *Manager) DroppedLines() int64 { return m.lineDropped.Load() }

// DroppedAccess returns the total number of access rows dropped by write
// pressure (prometheus: capscope_dropped_access_rows_total).
func (m *Manager) DroppedAccess() int64 { return m.accDropped.Load() }

// Run blocks until ctx is cancelled.
func (m *Manager) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); m.writer(ctx) }()
	go func() { defer wg.Done(); m.accessWriter(ctx) }()
	go func() { defer wg.Done(); m.maintenance(ctx) }()

	m.reconcile(ctx)
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				m.reconcile(ctx)
			}
		}
	}()
	// Host-level metrics: sample /proc once per tick so /api/overview can
	// chart host CPU% and mem% beside per-container metrics. Exits on ctx
	// cancel, so it never outlives the manager.
	if m.host != nil {
		go m.host.Run(ctx)
	}
	m.eventLoop(ctx)
	wg.Wait()
}

// ---- discovery ----

func (m *Manager) reconcile(ctx context.Context) {
	cs, err := m.dk.ListContainers(ctx, false)
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("list containers failed", "err", err)
		}
		return
	}
	seen := map[string]bool{}
	for _, c := range cs {
		seen[c.ID] = true
		if m.trackIf != nil && !m.trackIf(c) {
			continue
		}
		m.ensure(ctx, c.ID)
	}
	// Drop trackers for containers that vanished without a die event (missed
	// while reconnecting). The grace window is measured from when CapScope
	// started tracking the container (created), not its Docker start time:
	// a just-discovered long-running container must get time to appear in
	// subsequent listings before being judged stale.
	m.mu.Lock()
	var stale []*tracker
	for id, t := range m.tracked {
		if !seen[id] && time.Since(t.created) > 20*time.Second {
			stale = append(stale, t)
			delete(m.tracked, id)
		}
	}
	m.mu.Unlock()
	for _, t := range stale {
		t.markExited()
		t.cancel()
		if !t.accessOnly && m.st != nil {
			_ = m.st.MarkContainerState(t.id, "exited")
		}
		m.log.Info("tracker dropped (no die event seen)", "container", t.name)
	}
	m.maybeSweepGone(ctx)
}

// lastTSSweepThreshold bounds m.lastTS + m.pending before we pay for a full
// (all=1) container listing to discover which ids Docker has forgotten.
// Entries are ~100 B each and are normally removed by the "destroy" event,
// but that event is missed whenever CapScope is down or the event stream
// reconnects — so without a bound the maps hold one entry per container id
// ever seen, forever. Sweeping only above the threshold keeps the common
// path free of the extra listing.
const lastTSSweepThreshold = 512

// maybeSweepGone drops per-container bookkeeping for containers Docker no
// longer knows about at all (removed, not merely stopped). Stopped
// containers must keep their entry: it is the log follower's resume cursor,
// and losing it would replay the initial tail as duplicate rows on restart.
func (m *Manager) maybeSweepGone(ctx context.Context) {
	m.mu.Lock()
	n := len(m.lastTS) + len(m.pending)
	m.mu.Unlock()
	if n < lastTSSweepThreshold {
		return
	}
	cs, err := m.dk.ListContainers(ctx, true)
	if err != nil {
		return
	}
	alive := make(map[string]struct{}, len(cs))
	for _, c := range cs {
		alive[c.ID] = struct{}{}
	}
	m.mu.Lock()
	for id := range m.lastTS {
		if _, ok := alive[id]; !ok {
			delete(m.lastTS, id)
		}
	}
	for id := range m.pending {
		if _, ok := alive[id]; !ok {
			delete(m.pending, id)
		}
	}
	m.mu.Unlock()
}

func (m *Manager) excluded(name, app string) bool {
	if m.cfg.Include != nil && !m.cfg.Include.MatchString(name) && !m.cfg.Include.MatchString(app) {
		return true
	}
	if m.cfg.Exclude != nil && (m.cfg.Exclude.MatchString(name) || m.cfg.Exclude.MatchString(app)) {
		return true
	}
	return false
}

// newTracker inspects a container and builds its tracker. Returns (nil, false, err)
// when the container is not running; excluded containers are still tracked,
// but only to parse their access logs (accessOnly).
func (m *Manager) newTracker(ctx context.Context, id string) (*tracker, bool, error) {
	insp, err := m.dk.Inspect(ctx, id)
	if err != nil {
		return nil, false, err
	}
	name := strings.TrimPrefix(insp.Name, "/")
	app, replica := AppName(name, insp.Config.Labels)
	if !insp.State.Running {
		return nil, false, nil
	}
	now := time.Now()
	return &tracker{
		id: id, name: name, app: app, replica: replica, image: insp.Config.Image,
		hostID:    m.hostID,
		gitCommit: insp.Config.Labels["org.opencontainers.image.revision"],
		health:    insp.State.Health.Status,
		swarmNodeID: insp.Config.Labels["com.docker.swarm.node.id"],
		tty:       insp.Config.Tty, created: now, started: parseStartedAt(insp.State.StartedAt, now),
		logDone:    make(chan struct{}),
		accessOnly: m.excluded(name, app),
		acc:        m.accDet.Stream(app),
		maxLogs:    m.cfg.SnapshotLogLines, maxMets: m.cfg.SnapshotMetricSamples,
		maxLogBytes: m.cfg.SnapshotLogRingMB << 20,
		sizeRW: -1, // not measured yet; sizeLoop fills it in
	}, true, nil
}

func (m *Manager) ensure(ctx context.Context, id string) {
	m.mu.Lock()
	_, ok := m.tracked[id]
	m.mu.Unlock()
	if ok {
		return
	}
	t, running, err := m.newTracker(ctx, id)
	if err != nil {
		if ctx.Err() == nil {
			m.log.Debug("inspect failed", "id", short(id), "err", err)
		}
		return
	}
	if t == nil || !running {
		return
	}
	tctx, cancel := context.WithCancel(ctx)
	t.cancel = cancel // must be set before the tracker becomes visible to event handlers
	m.mu.Lock()
	if _, ok := m.tracked[id]; ok {
		m.mu.Unlock()
		cancel()
		return
	}
	m.tracked[id] = t
	m.mu.Unlock()

	now := time.Now().UnixMilli()
	if t.accessOnly {
		m.log.Info("tracking container (access logs only)", "container", t.name)
	} else {
		if err := m.sink.UpsertContainer(store.ContainerRow{ID: id, Name: t.name, App: t.app, Image: t.image, Replica: t.replica, HostID: t.hostID, State: "running", FirstSeen: now, LastSeen: now, GitCommit: t.gitCommit}); err != nil {
			m.log.Error("upsert container failed", "container", t.name, "err", err)
		}
		m.log.Info("tracking container", "app", t.app, "container", t.name)
	}
	go m.logLoop(tctx, t)
	if !t.accessOnly {
		go m.statsLoop(tctx, t)
	}
	go m.sizeLoop(tctx, t) // writable-layer size for /api/overview and /api/containers
}

func (m *Manager) stillRunning(ctx context.Context, id string) bool {
	insp, err := m.dk.Inspect(ctx, id)
	return err == nil && insp.State.Running
}

func sleepCtx(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// ---- logs ----

type logPosition struct {
	ns    int64
	count int
}

// Older Podman compatibility streams emit whole seconds. On reconnect,
// reread the boundary and skip only the prefix already consumed there.
// The stream owns replay, while the manager protects the shared position.
func (pos *logPosition) accept(ns int64, replay *logPosition, podman bool) bool {
	if ns < pos.ns || (ns == pos.ns && !podman) {
		return false
	}
	if ns == replay.ns && replay.count > 0 {
		replay.count--
		return false
	}
	if ns != pos.ns {
		*pos = logPosition{ns: ns}
	}
	pos.count++
	return true
}

func (m *Manager) logLoop(ctx context.Context, t *tracker) {
	defer close(t.logDone)
	for ctx.Err() == nil {
		var since time.Time
		tail := "all"
		m.mu.Lock()
		last := m.lastTS[t.id]
		m.mu.Unlock()
		if last.ns > 0 {
			since = time.Unix(0, last.ns+1)
			if m.cfg.Runtime == "podman" {
				since = time.Unix(0, last.ns-1)
			}
		} else {
			tail = strconv.Itoa(m.cfg.InitialTail)
		}
		err := m.dk.Logs(ctx, t.id, t.tty, since, tail, m.cfg.MaxLineBytes, func(l docker.LogLine) { m.handleLine(ctx, t, l, &last) })
		if ctx.Err() != nil || t.isExited() {
			return
		}
		if err != nil {
			m.log.Debug("log stream ended", "container", t.name, "err", err)
		}
		if !m.stillRunning(ctx, t.id) {
			return
		}
		sleepCtx(ctx, time.Second)
	}
}

func (m *Manager) handleLine(ctx context.Context, t *tracker, l docker.LogLine, replay *logPosition) {
	ts := l.TS
	if ts.IsZero() {
		ts = time.Now()
	}
	n := ts.UnixNano()
	// A missing timestamp never advances the cursor.
	if !l.TS.IsZero() {
		m.mu.Lock()
		pos := m.lastTS[t.id]
		if !pos.accept(n, replay, m.cfg.Runtime == "podman") {
			m.mu.Unlock()
			return
		}
		m.lastTS[t.id] = pos
		m.mu.Unlock()
	}

	text := l.Text
	if m.cfg.Redact {
		text = logproc.Redact(text)
	}

	m.maybeAccess(t, text, n)

	row := store.LogRow{
		TS: n, TSMs: n / 1_000_000, ContainerID: t.id, Container: t.name, App: t.app,
		Stream: "o", Level: logproc.Level(text), Line: text,
	}
	if l.Stream == "stderr" {
		row.Stream = "e"
	}
	if t.accessOnly {
		return // not part of the log history; access rows above are the payload
	}
	t.pushLog(row)
	// Non-blocking send: if the writer is stalled (e.g. SQLite under
	// pressure), drop the row and count it rather than blocking this
	// container's log-stream goroutine — with many containers a blocked
	// handleLine would freeze every stream until ctx cancellation. The
	// in-memory snapshot ring buffer above still keeps the line for crash
	// evidence, and drops are reported by the writer ("log lines dropped").
	m.linesIngested.Add(1)
	select {
	case m.lines <- row:
	default:
		m.lineDropped.Add(1)
	}
}

// maybeAccess parses the line and queues an access row when the container's
// stream parses as web-server access logs. Excluded (accessOnly) containers
// are the prime source: their lines exist here exactly once, in parsed form.
func (m *Manager) maybeAccess(t *tracker, text string, ns int64) {
	rec, ok := t.acc.Observe(text)
	if !ok {
		return
	}
	ar := store.AccessRow{
		TS: ns / 1_000_000, ContainerID: t.id, Container: t.name, App: t.app,
		Method: rec.Method, Path: logproc.Redact(rec.Path), Status: rec.Status,
		Bytes: rec.Bytes, Referer: logproc.Redact(rec.Referer), UA: rec.UA,
	}
	// GeoIP country label uses the original client IP (anonymization only
	// hides the IP in storage, not the derived country).
	ar.Country = m.geoipCountry(rec.IP)
	if m.cfg.AnonIPS {
		ar.IP = access.Anonymize(rec.IP)
	} else {
		ar.IP = rec.IP
	}
	select {
	case m.accessRows <- ar:
	default:
		m.accDropped.Add(1)
	}
}

// geoipCountry resolves an IP to a two-letter country code using the loaded
// MMDB, or returns "" when GeoIP is disabled or the IP cannot be located.
func (m *Manager) geoipCountry(ip string) string {
	if m.geoip == nil || ip == "" {
		return ""
	}
	rec, err := m.geoip.Country(net.ParseIP(ip))
	if err != nil || rec == nil || rec.Country.IsoCode == "" {
		return ""
	}
	return rec.Country.IsoCode
}

// accessWriter batches parsed access rows into SQLite.
func (m *Manager) accessWriter(ctx context.Context) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	batch := make([]store.AccessRow, 0, 512)
	flush := func() {
		if n := m.accDropped.Swap(0); n > 0 {
			m.log.Warn("access rows dropped (buffer full)", "dropped", n)
		}
		if len(batch) == 0 {
			return
		}
		if err := m.sink.InsertAccess(batch); err != nil {
			m.log.Error("insert access failed", "err", err, "rows", len(batch))
		}
		batch = batch[:0]
	}
	for {
		select {
		case r := <-m.accessRows:
			batch = append(batch, r)
			if len(batch) >= 1000 {
				flush()
			}
		case <-tick.C:
			flush()
		case <-ctx.Done():
			for {
				select {
				case r := <-m.accessRows:
					batch = append(batch, r)
				default:
					flush()
					return
				}
			}
		}
	}
}

// writer batches rows into SQLite, then publishes them (with IDs) to live subscribers.
func (m *Manager) writer(ctx context.Context) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	batch := make([]store.LogRow, 0, 1024)
	flush := func() {
		if n := m.lineDropped.Swap(0); n > 0 {
			m.log.Warn("log lines dropped (write pressure)", "dropped", n)
		}
		if len(batch) == 0 {
			return
		}
		if err := m.sink.InsertLogs(batch); err != nil {
			m.log.Error("insert logs failed", "err", err, "rows", len(batch))
		} else {
			m.sink.Publish(batch)
			// Phase 2: evaluate log rows through the pipeline engine and emit
			// matching metrics into the same metrics table.
			if m.pipe != nil {
				pts := make([]store.MetricPoint, 0, len(batch))
				for _, row := range batch {
					pts = append(pts, m.pipe.Evaluate(row)...)
				}
				if len(pts) > 0 {
					for _, p := range pts {
						if err := m.sink.InsertMetric(p.Container, p.App, p); err != nil {
							m.log.Debug("pipeline insert metric failed", "err", err)
						}
					}
				}
			}
		}
		batch = batch[:0]
	}
	for {
		select {
		case r := <-m.lines:
			batch = append(batch, r)
			if len(batch) >= 1000 {
				flush()
			}
		case <-tick.C:
			flush()
		case <-ctx.Done():
			for {
				select {
				case r := <-m.lines:
					batch = append(batch, r)
				default:
					flush()
					return
				}
			}
		}
	}
}

// ---- stats ----

func (m *Manager) statsLoop(ctx context.Context, t *tracker) {
	var lastSample time.Time
	for ctx.Err() == nil && !t.isExited() {
		err := m.dk.Stats(ctx, t.id, func(s docker.Stats) error {
			if s.PreCPUStats.CPUUsage.TotalUsage == 0 {
				return nil // first frame has no baseline for CPU%
			}
			now := time.Now()
			if now.Sub(lastSample) < m.cfg.StatsInterval {
				return nil
			}
			lastSample = now
			sm := s.Sample()
			p := store.MetricPoint{
				TS: now.UnixMilli(), CPU: sm.CPUPct, Mem: int64(sm.Mem), MemLimit: int64(sm.MemLimit),
				NetRx: int64(sm.NetRx), NetTx: int64(sm.NetTx), BlkR: int64(sm.BlkR), BlkW: int64(sm.BlkW), Pids: int64(sm.Pids),
			}
			t.pushMetric(p)
			if err := m.sink.InsertMetric(t.id, t.app, p); err != nil {
				m.log.Error("insert metric failed", "err", err)
			}
			return nil
		})
		if ctx.Err() != nil || t.isExited() {
			return
		}
		if err != nil {
			m.log.Debug("stats stream ended", "container", t.name, "err", err)
		}
		sleepCtx(ctx, 2*time.Second)
		if !m.stillRunning(ctx, t.id) {
			return
		}
	}
}

// sizeLoop measures the container's writable-layer size (inspect?size=true)
// shortly after tracking starts, then at most every 5 minutes. The daemon
// walks the layer on every call, so it runs in its own goroutine with a
// bounded context: a slow measure can never stall the stats loop. Failures
// (daemon busy, container mid-restart) retry sooner than the normal cadence
// so the value is not stuck at -1 for a full period.
func (m *Manager) sizeLoop(ctx context.Context, t *tracker) {
	const (
		settle = 3 * time.Second // let a just-started container finish writing
		retry  = 20 * time.Second
		period = 5 * time.Minute
	)
	delay := settle
	for ctx.Err() == nil {
		sleepCtx(ctx, delay)
		if ctx.Err() != nil {
			return
		}
		sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		sz, err := m.dk.InspectSize(sctx, t.id)
		cancel()
		// Checked on the success path too: a container that exited but whose
		// die event was missed stays tracked, and without this the loop would
		// keep walking its layers every period for the life of the process.
		if t.isExited() {
			return
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			m.log.Debug("size measure failed", "container", t.name, "err", err)
			delay = retry
			continue
		}
		t.setSizeRW(sz)
		delay = period
	}
}

// ---- events and crash snapshots ----

func (m *Manager) eventLoop(ctx context.Context) {
	since := m.catchUpStart(ctx)
	for ctx.Err() == nil {
		err := m.dk.Events(ctx, since, func(ev docker.Event) error {
			if ev.TimeNano > 0 {
				since = time.Unix(0, ev.TimeNano)
			}
			m.handleEvent(ctx, ev)
			// Die and oom decide crash snapshots, so never lose those from the
			// cursor; ordinary events are checkpointed at most once a second.
			force := ev.Type == "container" && (ev.Action == "die" || ev.Action == "oom")
			m.saveCursor(ev.TimeNano, force)
			return nil
		})
		if ctx.Err() != nil {
			return
		}
		m.log.Warn("container event stream ended, reconnecting", "err", err)
		sleepCtx(ctx, 2*time.Second)
		m.reconcile(ctx)
	}
}

func (m *Manager) cursorKey() string {
	if m.cfg.Runtime == "podman" {
		return "podman_event_cursor_ns"
	}
	return "event_cursor_ns"
}

// catchUpStart returns where the event stream should start: the last event
// CapScope processed when that was recent enough to still sit in Docker's
// event buffer (C8), otherwise now. Deaths inside the gap are replayed and
// snapshotted like live ones, so a restart no longer loses crash evidence.
func (m *Manager) catchUpStart(ctx context.Context) time.Time {
	now := time.Now()
	var ns int64
	if m.st != nil {
		ns = m.st.StateGet(ctx, m.cursorKey())
	}
	if ns <= 0 {
		return now
	}
	gap := now.Sub(time.Unix(0, ns))
	if gap <= 0 || gap > maxCatchUp {
		return now
	}
	m.log.Info("replaying container events missed while CapScope was down", "gap", gap.Round(time.Second))
	return time.Unix(0, ns)
}

// saveCursor checkpoints the newest processed event so the next start can
// replay from it. Throttled to once a second unless force is set.
func (m *Manager) saveCursor(ns int64, force bool) {
	if ns <= 0 {
		return
	}
	m.curMu.Lock()
	defer m.curMu.Unlock()
	if ns <= m.curSaved {
		return
	}
	if !force && ns-m.curSaved < int64(time.Second) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if m.st != nil {
		if err := m.st.StateSet(ctx, m.cursorKey(), ns); err != nil {
			m.log.Debug("save event cursor failed", "err", err)
			return
		}
	}
	m.curSaved = ns
}

func (m *Manager) handleEvent(ctx context.Context, ev docker.Event) {
	if ev.Type != "container" {
		return
	}
	ev = normalizeHealth(ev)
	m.recordLifecycle(ctx, ev)
	id := ev.Actor.ID
	// A6: fan alert-relevant lifecycle events into the collector sink (if
	// wired by main; an event rule decides about firing). The app name comes
	// from the live tracker when there is one, otherwise from the event's own
	// name attribute and the same AppName rules the tracker uses.
	if m.evSink != nil {
		switch ev.Action {
		case "die", "oom", "health_status":
			ce := alerts.ContainerEvent{
				Action: ev.Action,
				ID:     id,
				Attr:   ev.Actor.Attributes,
				TS:     time.Unix(0, ev.TimeNano),
			}
			if t := m.get(id); t != nil {
				ce.Container, ce.App = t.name, t.app
			}
			if ce.Container == "" {
				ce.Container = strings.TrimPrefix(ev.Actor.Attributes["name"], "/")
			}
			if ce.App == "" && ce.Container != "" {
				ce.App, _ = AppName(ce.Container, ev.Actor.Attributes)
			}
			if ev.Action == "die" {
				ce.ExitCode, _ = strconv.Atoi(ev.Actor.Attributes["exitCode"])
			}
			m.evSink(ce)
		}
	}
	switch ev.Action {
	case "start":
		go m.ensure(ctx, id)
	case "oom":
		if t := m.get(id); t != nil {
			t.setOOM()
		} else {
			m.rememberFlag(id, ev.TimeNano, pendingEv{ts: ev.TimeNano, oom: true})
		}
	case "kill":
		if sig := ev.Actor.Attributes["signal"]; sig != "" && sig != "0" {
			if t := m.get(id); t != nil {
				t.setSignal(sig)
			} else {
				m.rememberFlag(id, ev.TimeNano, pendingEv{ts: ev.TimeNano, sig: sig})
			}
		}
	case "health_status":
		// Track the container's health status on every transition so the
		// UI can surface it (live badge) even when the container keeps running.
		if t := m.get(id); t != nil {
			t.setHealth(ev.Actor.Attributes["status"])
		}
		// X8: health-check-failure snapshot. When a container transitions to
		// unhealthy, capture its current state (logs, metrics, inspect) as
		// evidence without disturbing the live tracker — the container is
		// still running. Deduplicate per container with a 5-minute cooldown
		// so a container that stays unhealthy doesn't spam snapshots.
		if ev.Actor.Attributes["status"] != "unhealthy" {
			break
		}
		nowMs := time.Unix(0, ev.TimeNano).UnixMilli()
		m.mu.Lock()
		last := m.lastUnhealthy[id]
		if nowMs-last <= 5*time.Minute.Milliseconds() {
			m.mu.Unlock()
			break
		}
		m.lastUnhealthy[id] = nowMs
		m.mu.Unlock()
		go m.snapshotUnhealthy(ctx, id)
	case "die":
		exit, _ := strconv.Atoi(ev.Actor.Attributes["exitCode"])
		// Compare against the container's real Docker start time (t.started),
		// not when CapScope began tracking it: a die event timestamped before
		// the current incarnation started is a historical death (e.g. replayed
		// after downtime) and must not disturb the live tracker. With no
		// parseable StartedAt, t.started equals t.created and behavior is as
		// before.
		if t := m.get(id); t != nil && ev.TimeNano > 0 && t.started.After(time.Unix(0, ev.TimeNano)) {
			// Historical death (replayed after downtime): this container id has
			// died and been recreated since, and the live tracker belongs to the
			// new incarnation. Snapshot the old death without disturbing it.
			go m.finishDie(ctx, nil, id, exit, ev.TimeNano)
			return
		}
		// Detach synchronously so a restart-policy "start" event for the same id
		// (processed next) creates a fresh tracker instead of seeing the dying one.
		t := m.detach(id)
		go m.finishDie(ctx, t, id, exit, ev.TimeNano)
	case "destroy":
		m.mu.Lock()
		delete(m.lastTS, id)
		delete(m.pending, id)
		m.mu.Unlock()
	}
}

// rememberFlag stores an oom/kill flag for a container that has no tracker
// yet, so the die event that follows (possibly replayed after downtime) can
// still be classified. Older flags than maxPending are dropped.
func (m *Manager) rememberFlag(id string, now int64, f pendingEv) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, v := range m.pending {
		if now-v.ts > int64(maxPending) {
			delete(m.pending, k)
		}
	}
	m.pending[id] = f
}

// takePending consumes and clears the stored flags for one container.
func (m *Manager) takePending(id string, now int64) (oom bool, sig string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.pending[id]
	delete(m.pending, id)
	if !ok || now-f.ts > int64(maxPending) {
		return false, ""
	}
	return f.oom, f.sig
}

func (m *Manager) get(id string) *tracker {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tracked[id]
}

func (m *Manager) detach(id string) *tracker {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.tracked[id]
	delete(m.tracked, id)
	return t
}

func (m *Manager) finishDie(ctx context.Context, t *tracker, id string, exit int, dieNs int64) {
	if t != nil {
		t.markExited()
		// Let the log follower drain the final lines (it ends by itself when the container stops).
		select {
		case <-t.logDone:
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return
		}
		t.cancel()
		if t.accessOnly {
			return // excluded container: nothing to snapshot
		}
	} else {
		// No tracker: the death happened while CapScope was down (events are
		// replayed from the persisted cursor) or between reconcile passes.
		// Rebuild what we can; this works on stopped containers too (C8).
		nt := m.rebuildTracker(ctx, id)
		if nt == nil {
			return
		}
		t = nt
	}
	insp, ierr := m.dk.Inspect(ctx, id)
	if ierr != nil || !insp.State.Running {
		if m.st != nil {
			_ = m.st.MarkContainerState(id, "exited")
		}
	}
	oomFlag, sig := t.flags()
	pOOM, pSig := m.takePending(id, dieNs)
	oom := oomFlag || pOOM || (ierr == nil && insp.State.OOMKilled)
	if sig == "" {
		sig = pSig
	}
	kind := classify(exit, oom, sig)
	dieMs := dieNs / 1_000_000
	if m.st == nil {
		// Agent mode: no local storage; death events are streamed to the hub
		// via the transport sink instead of snapshotted locally.
		return
	}
	if ok, _ := m.st.SnapshotExists(ctx, id, t.hostID, dieMs); ok {
		return // this death was already snapshotted (replayed event)
	}
	loop := m.deathLoop(ctx, id, dieMs)
	if !m.cfg.SnapshotKinds[kind] {
		return
	}
	sn := buildSnapshot(t, exit, insp, ierr == nil, kind, dieMs, loop)
	sid, err := m.st.InsertSnapshot(sn)
	if err != nil {
		m.log.Error("insert snapshot failed", "err", err)
		return
	}
	m.log.Warn("crash snapshot saved", "id", sid, "app", t.app, "container", t.name, "kind", kind, "exit", exit, "deaths_in_window", loop.count)
	if loop.threshold > 0 && loop.count == loop.threshold {
		m.log.Warn("possible restart loop", "app", t.app, "container", t.name, "deaths", loop.count, "window", loop.window)
	}
}

// snapshotUnhealthy captures the current state of a still-running container
// that is failing its Docker health check (X8). Unlike finishDie it does not
// detach the tracker or wait for log drain — the container keeps running.
// Dedup is handled by the caller (lastUnhealthy map, 5-minute cooldown).
func (m *Manager) snapshotUnhealthy(ctx context.Context, id string) {
	t := m.get(id)
	if t == nil {
		m.log.Debug("unhealthy snapshot: no tracker", "id", short(id))
		return
	}
	if t.accessOnly {
		return
	}
	if !m.cfg.SnapshotKinds["unhealthy"] {
		return
	}
	insp, ierr := m.dk.Inspect(ctx, id)
	if ierr != nil {
		m.log.Error("unhealthy snapshot: inspect failed", "id", short(id), "err", ierr)
		return
	}
	sn := buildSnapshot(t, 0, insp, ierr == nil, "unhealthy", 0, restartLoop{})
	sn.DieTS = 0 // no death time; container is still running
	sid, err := m.st.InsertSnapshot(sn)
	if err != nil {
		m.log.Error("insert unhealthy snapshot failed", "err", err)
		return
	}
	m.log.Warn("unhealthy snapshot saved", "id", sid, "app", t.app, "container", t.name)
}

// rebuildTracker builds the tracker of a container that died without a live
// follower. Unlike newTracker it accepts stopped containers, because that is
// their normal state during catch-up. Its log buffer comes from the lines
// already stored, or straight from Docker's log file when none were — the
// container died while CapScope was down, so nothing was ever collected.
func (m *Manager) rebuildTracker(ctx context.Context, id string) *tracker {
	insp, err := m.dk.Inspect(ctx, id)
	if err != nil {
		// Removed entirely (docker run --rm, swarm task cleanup): nothing left
		// to inspect or read logs from.
		m.log.Debug("cannot rebuild tracker", "id", short(id), "err", err)
		return nil
	}
	name := strings.TrimPrefix(insp.Name, "/")
	app, replica := AppName(name, insp.Config.Labels)
	if m.excluded(name, app) {
		return nil
	}
	now := time.Now()
	t := &tracker{
		id: id, name: name, app: app, replica: replica, image: insp.Config.Image, hostID: m.hostID,
		tty: insp.Config.Tty, created: now, started: parseStartedAt(insp.State.StartedAt, now),
		logDone: make(chan struct{}), cancel: func() {},
		maxLogs: m.cfg.SnapshotLogLines, maxMets: m.cfg.SnapshotMetricSamples,
		sizeRW: -1, // historical rebuild: never measured, and never shown live
		swarmNodeID: insp.Config.Labels["com.docker.swarm.node.id"],
	}
	var rows []store.LogRow
	if m.st != nil {
		rows, _ = m.st.QueryLogs(ctx, store.LogQuery{Container: id, Limit: m.cfg.SnapshotLogLines})
	}
	if len(rows) == 0 && !insp.State.Running {
		// The container is not running now, so its log file still holds the
		// lines from before this death. If it IS running, it's a new
		// incarnation and its log file belongs to it — do not misattribute
		// those lines to the historical death.
		rows = m.fetchFinalLogs(ctx, t)
	}
	t.logs = rows
	t.logBytes = 0
	for _, r := range rows {
		t.logBytes += logRowBytes(r)
	}
	return t
}

// fetchFinalLogs reads the last lines of a (possibly stopped) container
// straight from Docker's log file — the only evidence left when the death
// happened while CapScope was down. Works until the container is removed.
func (m *Manager) fetchFinalLogs(ctx context.Context, t *tracker) []store.LogRow {
	var rows []store.LogRow
	err := m.dk.Logs(ctx, t.id, t.tty, time.Time{}, strconv.Itoa(m.cfg.SnapshotLogLines), m.cfg.MaxLineBytes, func(l docker.LogLine) {
		ts := l.TS
		if ts.IsZero() {
			ts = time.Now()
		}
		text := l.Text
		if m.cfg.Redact {
			text = logproc.Redact(text)
		}
		stream := "o"
		if l.Stream == "stderr" {
			stream = "e"
		}
		rows = append(rows, store.LogRow{
			TS: ts.UnixNano(), TSMs: ts.UnixMilli(), ContainerID: t.id,
			Container: t.name, App: t.app, Stream: stream, Level: logproc.Level(text), Line: text,
		})
	})
	if err != nil {
		m.log.Debug("final log fetch failed", "container", t.name, "err", err)
	}
	return rows
}

// deathLoop counts the deaths of one container stored inside the configured
// window, including this one, for restart-loop detection (X7).
func (m *Manager) deathLoop(ctx context.Context, id string, dieMs int64) restartLoop {
	if m.cfg.RestartLoopCount < 2 {
		return restartLoop{} // disabled
	}
	n := int64(1)
	if dieMs > 0 && m.st != nil {
		if c, err := m.st.CountDeathsSince(ctx, id, dieMs-m.cfg.RestartLoopWindow.Milliseconds()); err == nil {
			n = c + 1
		} else {
			m.log.Debug("count deaths failed", "err", err)
		}
	}
	return restartLoop{count: int(n), threshold: m.cfg.RestartLoopCount, window: m.cfg.RestartLoopWindow}
}

// ---- housekeeping ----

func (m *Manager) maintenance(ctx context.Context) {
	// Retention/size enforcement needs a store; agent mode streams instead.
	if m.st == nil {
		return
	}
	run := func() {
		n, err := m.st.Prune(ctx, m.cfg.LogRetention, m.cfg.MetricsRetention, m.cfg.SnapshotRetention)
		if err != nil && ctx.Err() == nil {
			m.log.Error("prune failed", "err", err)
		}
		// S7: per-app budgets run before the global size cap, so a single
		// noisy app is trimmed on its own first.
		p, err := m.st.PrunePerApp(ctx, m.cfg.AppRetention)
		if err != nil && ctx.Err() == nil {
			m.log.Error("per-app prune failed", "err", err)
		}
		budgets := make(map[string]int64, len(m.cfg.AppMaxMB))
		for app, mb := range m.cfg.AppMaxMB {
			budgets[app] = mb << 20
		}
		b, err := m.st.EnforcePerAppSize(ctx, budgets)
		if err != nil && ctx.Err() == nil {
			m.log.Error("per-app size enforcement failed", "err", err)
		}
		d, err := m.st.EnforceSize(ctx, m.cfg.MaxDBMB<<20)
		if err != nil && ctx.Err() == nil {
			m.log.Error("size enforcement failed", "err", err)
		}
		if n+p+b+d > 0 {
			m.log.Info("retention pass", "pruned_by_age", n, "pruned_by_app_age", p, "pruned_by_app_size", b, "pruned_by_size", d)
		}
	}
	sleepCtx(ctx, 30*time.Second)
	for ctx.Err() == nil {
		run()
		sleepCtx(ctx, 10*time.Minute)
	}
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
