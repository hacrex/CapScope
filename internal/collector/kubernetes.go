package collector

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"capscope/internal/alerts"
	"capscope/internal/diagnosis"
	"capscope/internal/k8s"
	"capscope/internal/logproc"
	"capscope/internal/store"
)

// Polls never overlap. Only a complete namespace list can remove trackers.
// This path has no Docker connection and keeps the normal retention loop.
func (m *Manager) RunKubernetes(ctx context.Context, client *k8s.Client) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.maintenance(ctx)
	}()
	for ctx.Err() == nil {
		if err := m.syncKubernetes(ctx, client); err != nil && ctx.Err() == nil {
			m.log.Warn("Kubernetes collection failed", "err", err)
		}
		sleepCtx(ctx, m.cfg.KubePoll)
	}
	<-done
}

type podExecution struct {
	pod      k8s.Pod
	ctr      k8s.Container
	row      store.ContainerRow
	prefix   string
	start    time.Time
	end      *k8s.Termination
	previous bool
	backoff  string
}

func execution(p k8s.Pod, c k8s.Container, previous bool, host string) (podExecution, bool) {
	meta := p.Metadata
	state := c.State
	if previous {
		state = c.LastState
	}
	prefix := "k8s:" + meta.UID + ":" + c.Name + ":"
	x := podExecution{pod: p, ctr: c, prefix: prefix, end: state.Terminated, previous: previous}
	id := c.ContainerID
	status := "running"
	switch {
	case x.end != nil:
		if x.end.ExitCode == nil || x.end.FinishedAt.IsZero() || x.end.FinishedAt.UnixNano() <= 0 {
			return x, false
		}
		if previous || x.end.ContainerID != "" {
			id = x.end.ContainerID
		}
		x.start, status = x.end.StartedAt, "exited"
	case state.Running != nil && !previous:
		x.start = state.Running.StartedAt
	default:
		return x, false
	}
	if _, raw, ok := strings.Cut(id, "://"); ok {
		id = raw
	}
	if id == "" {
		if x.start.IsZero() {
			if x.end == nil {
				return x, false
			}
			id = fmt.Sprintf("end-%d", x.end.FinishedAt.UnixNano())
		} else {
			id = fmt.Sprintf("start-%d", x.start.UnixNano())
		}
	}
	if len(id) > 256 || strings.ContainsAny(id, "/\\ \n\r\t") {
		return x, false
	}
	name := meta.Namespace + "/" + meta.Name
	x.row = store.ContainerRow{
		ID: prefix + id, HostID: host, App: "k8s/" + name, Name: name + "/" + c.Name,
		Image: logproc.Redact(c.Image), Replica: c.Name, State: status,
	}
	return x, true
}

func (m *Manager) syncKubernetes(ctx context.Context, client *k8s.Client) error {
	pods, err := client.ListPods(ctx)
	if err != nil {
		return err
	}
	live := make(map[string]*tracker)
	for _, p := range pods {
		var samples map[string]k8s.Sample
		var warnings map[string]time.Time
		for _, ctr := range p.Containers() {
			for _, previous := range []bool{true, false} {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				x, ok := execution(p, ctr, previous, m.hostID)
				if !ok || m.excluded(x.row.Name, x.row.App) {
					continue
				}
				if x.end != nil && *x.end.ExitCode != 0 && (!previous || ctr.State.Terminated == nil) {
					if ctr.State.Waiting != nil && ctr.State.Waiting.Reason == "CrashLoopBackOff" {
						x.backoff = "waiting"
					} else if m.cfg.KubeBackOff {
						if warnings == nil {
							warnings, err = client.BackOffs(ctx, p)
							if err != nil {
								m.log.Warn("pod backoff events unavailable", "pod", p.Metadata.Name, "err", err)
								warnings = map[string]time.Time{}
							}
						}
						at := warnings[ctr.Name]
						if !at.Before(x.end.FinishedAt) && (ctr.State.Running == nil || !at.After(ctr.State.Running.StartedAt)) {
							x.backoff = "event"
						}
					}
				}
				if x.end == nil && samples == nil && m.cfg.KubeMetrics && m.cfg.StatsInterval > 0 {
					samples, err = client.Metrics(ctx, p)
					if err != nil {
						m.log.Warn("pod metrics unavailable", "pod", p.Metadata.Name, "err", err)
						samples = map[string]k8s.Sample{}
					}
				}
				if err := m.collectExecution(ctx, client, x, live, samples[ctr.Name]); err != nil {
					m.log.Warn("pod execution collection failed", "container", x.row.Name, "err", err)
				}
			}
		}
	}
	m.mu.Lock()
	old := m.tracked
	m.tracked = live
	m.mu.Unlock()
	for id := range old {
		if live[id] == nil {
			_ = m.st.MarkContainerState(id, "exited")
		}
	}
	return nil
}

func (m *Manager) collectExecution(ctx context.Context, client *k8s.Client, x podExecution, live map[string]*tracker, sample k8s.Sample) error {
	row := x.row
	now := time.Now()
	if x.end != nil {
		finish := x.end.FinishedAt
		if m.cfg.SnapshotRetention > 0 && finish.Before(now.Add(-m.cfg.SnapshotRetention)) {
			return nil
		}
		if seen, err := m.st.SnapshotExists(ctx, row.ID, row.HostID, finish.UnixMilli()); err != nil || seen {
			if seen && x.backoff != "" {
				return m.st.MarkPodBackOff(ctx, row.HostID, row.ID, finish.UnixMilli(), x.ctr.RestartCount, x.backoff)
			}
			return err
		}
	}
	row.FirstSeen, row.LastSeen = now.UnixMilli(), now.UnixMilli()
	if !x.start.IsZero() {
		row.FirstSeen = x.start.UnixMilli()
	}
	if x.end != nil {
		row.LastSeen = x.end.FinishedAt.UnixMilli()
	}
	if err := m.st.UpsertContainer(row); err != nil {
		return err
	}
	t := m.get(row.ID)
	if t == nil {
		t = &tracker{
			id: row.ID, name: row.Name, app: row.App, replica: row.Replica, hostID: row.HostID, image: row.Image,
			started: x.start, created: now, sizeRW: -1, maxMets: max(m.cfg.SnapshotMetricSamples, 1),
		}
	}
	if x.end == nil {
		live[row.ID] = t
		m.podMetric(t, sample)
	}
	if m.cfg.RecorderEnabled {
		m.podEvents(ctx, x)
	}
	tail, logErr := m.podLogs(ctx, client, x)
	if logErr != nil {
		m.log.Warn("pod log tail unavailable", "container", row.Name, "previous", x.previous, "err", logErr)
	}
	if x.end == nil {
		return nil
	}
	return m.podSnapshot(ctx, x, t, tail, logErr == nil)
}

func (m *Manager) podMetric(t *tracker, sample k8s.Sample) {
	if sample.Time.IsZero() || sample.Time.Before(t.started) || sample.Time.After(time.Now().Add(time.Minute)) {
		return
	}
	ts := sample.Time.UnixMilli()
	if last := t.info().SampleTS; last > 0 && ts-last < m.cfg.StatsInterval.Milliseconds() {
		return
	}
	point := store.MetricPoint{TS: ts, CPU: sample.CPU, Mem: sample.Memory, HostID: t.hostID}
	if err := m.st.InsertMetric(t.id, t.app, point); err != nil {
		m.log.Warn("pod sample write failed", "err", err)
		return
	}
	t.pushMetric(point)
}

// A polling API can return old lines and pod starts forever. Do not
// reinsert observations already expired by the store's retention rules.
func (m *Manager) podCutoff(app string, keep time.Duration) time.Time {
	if d := m.cfg.AppRetention[app]; d > 0 && (keep <= 0 || d < keep) {
		keep = d
	}
	if keep <= 0 {
		return time.Time{}
	}
	return time.Now().Add(-keep)
}

func (m *Manager) podEvents(ctx context.Context, x podExecution) {
	cutoff := m.podCutoff(x.row.App, m.cfg.SnapshotRetention)
	write := func(when time.Time, action string, exit *int) {
		if when.IsZero() || when.Before(cutoff) {
			return
		}
		event := store.LifecycleEvent{
			TimeNS: when.UnixNano(), Action: action, ExitCode: exit, HostID: x.row.HostID,
			App: x.row.App, ContainerID: x.row.ID, Container: x.row.Name,
		}
		if err := m.st.RecordLifecycle(ctx, event); err != nil {
			m.log.Warn("pod event write failed", "action", action, "err", err)
		}
	}
	write(x.start, "start", nil)
	if end := x.end; end != nil {
		if end.Reason == "OOMKilled" {
			write(end.FinishedAt, "oom", nil)
		}
		write(end.FinishedAt, "die", end.ExitCode)
	}
}

// The API returns merged stdout and stderr. Preserve that uncertainty.
// An exact SQLite tail provides a cursor across observer restarts and a
// fallback when the kubelet has already rotated the previous log.
func (m *Manager) podLogs(ctx context.Context, client *k8s.Client, x podExecution) ([]store.LogRow, error) {
	row := x.row
	limit := min(5000, max(1, m.cfg.SnapshotLogLines))
	tail := min(5000, max(limit, m.cfg.InitialTail))
	budget := min(8, max(1, m.cfg.SnapshotLogRingMB)) << 20
	stored, err := m.st.PodLogTail(ctx, row.HostID, row.ID, limit)
	if err != nil {
		return nil, err
	}
	var latest int64
	for _, r := range stored {
		latest = max(latest, r.TS)
	}
	lines, err := client.Logs(ctx, x.pod, x.ctr, x.previous, tail, budget)
	if err != nil {
		return stored, err
	}
	cutoff := m.podCutoff(row.App, m.cfg.LogRetention)
	var fresh []store.LogRow
	for _, line := range lines {
		if line.Time.UnixNano() <= latest || line.Time.Before(x.start) || line.Time.Before(cutoff) {
			continue
		}
		text := logproc.Redact(line.Text)
		if n := m.cfg.MaxLineBytes; n > 0 && len(text) > n {
			text = text[:n] + " ...[truncated]"
		}
		fresh = append(fresh, store.LogRow{
			TS: line.Time.UnixNano(), TSMs: line.Time.UnixMilli(), HostID: row.HostID,
			App: row.App, ContainerID: row.ID, Container: row.Name,
			Stream: "combined", Line: text, Level: logproc.Level(text),
		})
	}
	if len(fresh) != 0 {
		if err := m.st.InsertLogsContext(ctx, fresh); err != nil {
			return stored, err
		}
		m.linesIngested.Add(int64(len(fresh)))
		m.sink.Publish(fresh)
		stored = append(stored, fresh...)
	}
	start := len(stored)
	for start > 0 && len(stored)-start < limit {
		budget -= len(stored[start-1].Line)
		if budget < 0 {
			break
		}
		start--
	}
	return stored[start:], nil
}

func (m *Manager) podSnapshot(ctx context.Context, x podExecution, t *tracker, logs []store.LogRow, read bool) error {
	end := x.end
	kind := classify(*end.ExitCode, end.Reason == "OOMKilled", "")
	if !m.cfg.SnapshotKinds[kind] {
		return nil
	}
	ts := end.FinishedAt.UnixMilli()
	n, err := m.st.CountPodDeaths(ctx, m.hostID, x.prefix, ts-m.cfg.RestartLoopWindow.Milliseconds(), ts)
	if err != nil {
		return err
	}
	reason := end.Reason
	if !slices.Contains([]string{"Completed", "Error", "OOMKilled", "ContainerCannotRun", "StartError", "ContainerStatusUnknown", "DeadlineExceeded"}, reason) {
		reason = "Unknown"
	}
	p := x.pod.Metadata
	sn := store.Snapshot{
		ContainerID: t.id, Container: t.name, HostID: t.hostID, App: t.app, Image: t.image,
		TS: ts, DieTS: ts, Kind: kind, ExitCode: *end.ExitCode, OOMKilled: kind == "oom",
		RestartCount: x.ctr.RestartCount, Logs: logs, Metrics: t.recentMetrics(),
		Kubernetes: &store.PodEvidence{
			Namespace: p.Namespace, Pod: p.Name, UID: p.UID, Container: x.ctr.Name,
			Reason: reason, Previous: x.previous, LogsRead: read, Signal: end.Signal,
			BackOff: x.backoff != "", BackOffSource: x.backoff,
		},
	}
	if !x.start.IsZero() && end.FinishedAt.After(x.start) {
		sn.UptimeSec = int64(end.FinishedAt.Sub(x.start).Seconds())
	}
	if m.cfg.RestartLoopCount >= 2 {
		sn.RestartsWindow = n + 1
	}
	sn.Summary = diagnosis.Analyze(sn).Conclusion
	if _, err := m.st.InsertSnapshot(sn); err != nil {
		return err
	}
	if m.evSink != nil {
		ev := alerts.ContainerEvent{Action: "die", ID: t.id, App: t.app, Container: t.name, ExitCode: sn.ExitCode, TS: end.FinishedAt}
		m.evSink(ev)
		if sn.OOMKilled {
			ev.Action = "oom"
			m.evSink(ev)
		}
	}
	return nil
}
