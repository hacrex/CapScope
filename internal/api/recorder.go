package api

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"capscope/internal/diagnosis"
	"capscope/internal/logproc"
	"capscope/internal/store"
)

// recorderEvents makes clean exits and other transitions without a snapshot
// discoverable too. Require an exact application and a bounded time range.
func (s *Server) recorderEvents(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	app := v.Get("app")
	if !s.requireScopedApp(w, r, app) {
		return
	}
	if app == "" {
		fail(w, 400, errors.New("app is required"))
		return
	}
	to := time.Now().UnixMilli()
	if v.Has("until") {
		to, _ = strconv.ParseInt(v.Get("until"), 10, 64)
	}
	from := to - time.Hour.Milliseconds()
	if v.Has("since") {
		from, _ = strconv.ParseInt(v.Get("since"), 10, 64)
	}
	limit := 200
	if v.Has("limit") {
		limit, _ = strconv.Atoi(v.Get("limit"))
	}
	if from <= 0 || to < from || to > (1<<63-1)/1_000_000-1 || to-from > (24*time.Hour).Milliseconds() || limit < 1 || limit > 500 {
		fail(w, 400, errors.New("use epoch milliseconds, up to 24 hours and a limit of 1 to 500"))
		return
	}
	page, err := s.st.Lifecycle(r.Context(), store.EventQuery{
		App: app, HostID: v.Get("host"), ContainerID: v.Get("container_id"),
		FromMS: from, ToMS: to, Limit: limit,
	})
	if err != nil {
		fail(w, 500, errors.New("cannot load lifecycle events"))
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, page)
}

type recording struct {
	Version     int                    `json:"version"`
	Enabled     bool                   `json:"enabled"`
	FromMS      int64                  `json:"from_ms"`
	ToMS        int64                  `json:"to_ms"`
	Snapshot    store.Snapshot         `json:"snapshot"`
	Events      []store.LifecycleEvent `json:"events"`
	Truncated   bool                   `json:"truncated"`
	Explanation diagnosis.Report       `json:"explanation"`
}

func window(raw string, fallback time.Duration) (int64, error) {
	if raw == "" {
		return fallback.Milliseconds(), nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 || d > 30*time.Minute || d%time.Millisecond != 0 {
		return 0, errors.New("window must be between 0 and 30m in whole milliseconds")
	}
	return d.Milliseconds(), nil
}

// snapshotRecording binds both sides of the timeline to the stored identity.
// Never trust a caller-supplied app, host or container to select evidence.
func (s *Server) snapshotRecording(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil || id < 1 {
		fail(w, 400, errors.New("invalid snapshot id"))
		return
	}
	before, err := window(r.URL.Query().Get("before"), 5*time.Minute)
	if err != nil {
		fail(w, 400, err)
		return
	}
	after, err := window(r.URL.Query().Get("after"), time.Minute)
	if err != nil {
		fail(w, 400, err)
		return
	}
	sn, err := s.snapshotEnriched(r.Context(), id)
	if err != nil {
		fail(w, 404, errors.New("snapshot unavailable"))
		return
	}
	if !s.requireScopedApp(w, r, sn.App) {
		return
	}
	out := recording{
		Explanation: diagnosis.Analyze(sn),
		Version: 1, Enabled: s.cfg.RecorderEnabled, Snapshot: exportSnapshot(sn),
		FromMS: max(int64(0), sn.TS-before), ToMS: sn.TS + after,
		Events: []store.LifecycleEvent{},
	}
	if sn.App != "" && sn.ContainerID != "" {
		q := store.EventQuery{
			App: sn.App, ContainerID: sn.ContainerID, HostID: sn.HostID,
			FromMS: out.FromMS, ToMS: sn.TS, Limit: 200,
		}
		left, err := s.st.Lifecycle(r.Context(), q)
		if err != nil {
			fail(w, 500, errors.New("cannot load pre-incident events"))
			return
		}
		out.Events, out.Truncated = left.Events, left.Truncated
		if after > 0 {
			q.FromMS, q.ToMS, q.First = sn.TS+1, out.ToMS, true
			right, err := s.st.Lifecycle(r.Context(), q)
			if err != nil {
				fail(w, 500, errors.New("cannot load post-incident events"))
				return
			}
			out.Events = append(out.Events, right.Events...)
			out.Truncated = out.Truncated || right.Truncated
		}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="capscope-recording-%d.json"`, id))
	writeJSON(w, out)
}

// The export is deliberately narrower than Docker inspect or an arbitrary
// log row. Reapply text redaction even for older, unredacted snapshots.
func exportSnapshot(sn store.Snapshot) store.Snapshot {
	sn.Inspect = nil
	sn.Error = logproc.Redact(sn.Error)
	sn.Summary = logproc.Redact(sn.Summary)
	sn.Image = logproc.Redact(sn.Image)
	sn.Container = logproc.Redact(sn.Container)
	sn.App = logproc.Redact(sn.App)
	if sn.Deploy != nil {
		d := *sn.Deploy
		d.App, d.Version, d.Note = sn.App, logproc.Redact(d.Version), ""
		sn.Deploy = &d
	}
	logs := make([]store.LogRow, 0, len(sn.Logs))
	for _, row := range sn.Logs {
		logs = append(logs, store.LogRow{
			TSMs: row.TSMs, Stream: row.Stream, Level: row.Level, Line: logproc.Redact(row.Line),
			App: sn.App, Container: sn.Container, ContainerID: sn.ContainerID, HostID: sn.HostID,
		})
	}
	sn.Logs = logs
	return sn
}
