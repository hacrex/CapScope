// Package recording builds the same incident export for HTTP and MCP.
package recording

import (
	"context"

	"capscope/internal/diagnosis"
	"capscope/internal/logproc"
	"capscope/internal/store"
)

type Recording struct {
	Version     int                    `json:"version"`
	Enabled     bool                   `json:"enabled"`
	FromMS      int64                  `json:"from_ms"`
	ToMS        int64                  `json:"to_ms"`
	Snapshot    store.Snapshot         `json:"snapshot"`
	Events      []store.LifecycleEvent `json:"events"`
	Truncated   bool                   `json:"truncated"`
	Explanation diagnosis.Report       `json:"explanation"`
}

func Build(ctx context.Context, st *store.Store, sn store.Snapshot, before, after int64, enabled bool) (Recording, error) {
	safe := ExportSnapshot(sn)
	out := Recording{
		Explanation: diagnosis.Analyze(safe),
		Version: 1, Enabled: enabled, Snapshot: safe,
		FromMS: max(int64(0), sn.TS-before), ToMS: sn.TS + after,
		Events: []store.LifecycleEvent{},
	}
	if sn.App != "" && sn.ContainerID != "" {
		q := store.EventQuery{
			App: sn.App, ContainerID: sn.ContainerID, HostID: sn.HostID,
			FromMS: out.FromMS, ToMS: sn.TS, Limit: 200,
		}
		left, err := st.Lifecycle(ctx, q)
		if err != nil {
			return Recording{}, err
		}
		out.Events, out.Truncated = left.Events, left.Truncated
		if after > 0 {
			q.FromMS, q.ToMS, q.First = sn.TS+1, out.ToMS, true
			right, err := st.Lifecycle(ctx, q)
			if err != nil {
				return Recording{}, err
			}
			out.Events = append(out.Events, right.Events...)
			out.Truncated = out.Truncated || right.Truncated
		}
	}
	return out, nil
}

// The export is deliberately narrower than Docker inspect or an arbitrary
// log row. Reapply text redaction even for older, unredacted snapshots.
func ExportSnapshot(sn store.Snapshot) store.Snapshot {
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
