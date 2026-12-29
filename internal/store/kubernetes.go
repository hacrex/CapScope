package store

import (
	"context"
	"slices"
)

// PodEvidence is the only Kubernetes metadata stored with a snapshot.
// It deliberately excludes API objects, env, arbitrary messages and labels.
type PodEvidence struct {
	Namespace     string `json:"namespace"`
	Pod           string `json:"pod"`
	UID           string `json:"uid"`
	Container     string `json:"container"`
	Reason        string `json:"reason"`
	Signal        int    `json:"signal,omitempty"`
	Previous      bool   `json:"previous"`
	BackOff       bool   `json:"crash_loop_backoff"`
	BackOffSource string `json:"backoff_source,omitempty"`
	LogsRead      bool   `json:"logs_read"`
}

// PodLogTail uses an exact execution ID. The public log search also accepts
// name and prefix matches, which could mix executions during a restart.
func (s *Store) PodLogTail(ctx context.Context, host, id string, limit int) ([]LogRow, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT id,ts,container_id,container,app,host_id,stream,level,line,otlp
		FROM logs_view WHERE host_id=? AND container_id=? ORDER BY id DESC LIMIT ?`, host, id, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []LogRow
	for rows.Next() {
		var row LogRow
		if err := scanLog(rows, &row); err != nil {
			return nil, err
		}
		row.TSMs = row.TS / 1_000_000
		out = append(out, row)
	}
	slices.Reverse(out)
	return out, rows.Err()
}

// CountPodDeaths spans different executions of one named container in one
// pod UID. It excludes later deaths when older evidence is discovered.
func (s *Store) CountPodDeaths(ctx context.Context, host, prefix string, from, to int64) (int, error) {
	var count int
	err := s.r.QueryRowContext(ctx, `SELECT COUNT(*) FROM snapshots
		WHERE host_id=? AND substr(container_id,1,length(?))=? AND die_ts BETWEEN ? AND ?`,
		host, prefix, prefix, from, to).Scan(&count)
	return count, err
}

// MarkPodBackOff records the transition if the kubelet first returned a
// termination and only reported CrashLoopBackOff on a later poll.
func (s *Store) MarkPodBackOff(ctx context.Context, host, id string, dieMS int64, restarts int, source string) error {
	_, err := s.w.ExecContext(ctx, `UPDATE snapshots SET
		inspect_json=json_set(inspect_json,'$.crash_loop_backoff',json('true'),'$.backoff_source',?),
		restart_count=max(restart_count,?)
		WHERE host_id=? AND container_id=? AND die_ts=?
		AND json_extract(inspect_json,'$.crash_loop_backoff')=0`, source, restarts, host, id, dieMS)
	return err
}
