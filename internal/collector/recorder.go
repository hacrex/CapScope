package collector

import (
	"context"
	"maps"
	"strconv"
	"strings"
	"time"

	"capscope/internal/docker"
	"capscope/internal/logproc"
	"capscope/internal/store"
)

// Docker sends "health_status: unhealthy". Some API-compatible daemons
// instead send the status separately. Use one representation for snapshots,
// alert dispatch and the recorder without modifying the source map.
func normalizeHealth(ev docker.Event) docker.Event {
	if status, ok := strings.CutPrefix(ev.Action, "health_status: "); ok {
		attrs := make(map[string]string, len(ev.Actor.Attributes)+1)
		maps.Copy(attrs, ev.Actor.Attributes)
		attrs["status"] = status
		ev.Actor.Attributes = attrs
		ev.Action = "health_status"
	}
	return ev
}

func eventNumber(raw string, low, high int) *int {
	n, err := strconv.Atoi(raw)
	if err != nil || n < low || n > high {
		return nil
	}
	return &n
}

func (m *Manager) recordLifecycle(ctx context.Context, ev docker.Event) {
	if !m.cfg.RecorderEnabled || m.st == nil || ev.Actor.ID == "" || ev.TimeNano <= 0 {
		return
	}
	attrs := ev.Actor.Attributes
	e := store.LifecycleEvent{TimeNS: ev.TimeNano, HostID: m.hostID, ContainerID: ev.Actor.ID, Action: ev.Action}
	switch ev.Action {
	case "create", "start", "stop", "restart", "pause", "unpause", "oom", "destroy":
	case "die":
		e.ExitCode = eventNumber(attrs["exitCode"], 0, 255)
	case "kill":
		e.Signal = eventNumber(attrs["signal"], 1, 64)
	case "health_status":
		switch attrs["status"] {
		case "starting", "healthy", "unhealthy":
			e.Health = attrs["status"]
		default:
			return
		}
	default:
		// In particular, exec actions can include raw commands and arguments.
		return
	}
	if t := m.get(e.ContainerID); t != nil {
		if t.accessOnly {
			return
		}
		e.Container, e.App = t.name, t.app
	} else {
		e.Container = strings.TrimPrefix(attrs["name"], "/")
		e.App, _ = AppName(e.Container, attrs)
	}
	if e.App == "" || m.excluded(e.Container, e.App) {
		return
	}
	e.Container = logproc.Redact(e.Container)
	e.App = logproc.Redact(e.App)
	// Commit before advancing the Docker replay cursor. A recorder failure
	// must not prevent crash snapshots or alerts from being processed.
	writeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if err := m.st.RecordLifecycle(writeCtx, e); err != nil && ctx.Err() == nil {
		m.log.Warn("container event could not be recorded", "action", e.Action, "err", err)
	}
}
