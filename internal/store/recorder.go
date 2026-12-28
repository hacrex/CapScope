package store

import (
	"context"
	"errors"
	"slices"
)

// Preserve the daemon timestamp at nanosecond resolution. Events in the
// same millisecond can belong to different runs of a restarting container.
const recorderMigration = `
	CREATE TABLE IF NOT EXISTS container_events (
	  id INTEGER PRIMARY KEY AUTOINCREMENT,
	  time_ns INTEGER NOT NULL,
	  host_id TEXT NOT NULL,
	  container_id TEXT NOT NULL,
	  container TEXT NOT NULL,
	  app TEXT NOT NULL,
	  action TEXT NOT NULL,
	  exit_code INTEGER,
	  signal INTEGER,
	  health TEXT NOT NULL DEFAULT '',
	  UNIQUE(host_id,container_id,time_ns,action)
	);
	CREATE INDEX IF NOT EXISTS idx_container_events_app ON container_events(app,host_id,time_ns);
	CREATE INDEX IF NOT EXISTS idx_container_events_time ON container_events(time_ns);`

// LifecycleEvent contains an allowlisted projection. Raw Docker event
// attributes may include secrets and must never be serialized here.
type LifecycleEvent struct {
	ID          int64  `json:"id"`
	TimeNS      int64  `json:"time_ns,string"`
	TS          int64  `json:"ts"`
	HostID      string `json:"host_id,omitempty"`
	ContainerID string `json:"container_id"`
	Container   string `json:"container"`
	App         string `json:"app"`
	Action      string `json:"action"`
	ExitCode    *int   `json:"exit_code,omitempty"`
	Signal      *int   `json:"signal,omitempty"`
	Health      string `json:"health,omitempty"`
}

// RecordLifecycle tolerates the overlap when reconnecting to Docker's stream.
func (s *Store) RecordLifecycle(ctx context.Context, e LifecycleEvent) error {
	if e.ContainerID == "" || e.App == "" || e.Action == "" || e.TimeNS <= 0 {
		return errors.New("incomplete container event")
	}
	_, err := s.w.ExecContext(ctx, `INSERT INTO container_events
		(time_ns,host_id,container_id,container,app,action,exit_code,signal,health)
		VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(host_id,container_id,time_ns,action) DO NOTHING`,
		e.TimeNS, e.HostID, e.ContainerID, e.Container, e.App, e.Action, e.ExitCode, e.Signal, e.Health)
	return err
}

type EventQuery struct {
	App, HostID, ContainerID string
	FromMS, ToMS             int64 // inclusive
	Limit                    int
	First                    bool // retain the earliest events after a crash
}

type EventPage struct {
	Events    []LifecycleEvent `json:"events"`
	Truncated bool             `json:"truncated"`
}

// Lifecycle returns events in chronological order. The empty host denotes
// the local Docker daemon and never acts as a wildcard.
func (s *Store) Lifecycle(ctx context.Context, q EventQuery) (EventPage, error) {
	if q.App == "" || q.FromMS < 0 || q.ToMS < q.FromMS || q.ToMS > (1<<63-1)/1_000_000-1 {
		return EventPage{}, errors.New("invalid lifecycle query")
	}
	if q.Limit < 1 || q.Limit > 500 {
		q.Limit = 200
	}
	sql := `SELECT id,time_ns,host_id,container_id,container,app,action,exit_code,signal,health
		FROM container_events WHERE app=? AND host_id=? AND time_ns>=? AND time_ns<?`
	args := []any{q.App, q.HostID, q.FromMS * 1_000_000, (q.ToMS + 1) * 1_000_000}
	if q.ContainerID != "" {
		sql += " AND container_id=?"
		args = append(args, q.ContainerID)
	}
	if q.First {
		sql += " ORDER BY time_ns, id LIMIT ?"
	} else {
		sql += " ORDER BY time_ns DESC, id DESC LIMIT ?"
	}
	rows, err := s.r.QueryContext(ctx, sql, append(args, q.Limit+1)...)
	if err != nil {
		return EventPage{}, err
	}
	defer func() { _ = rows.Close() }()
	page := EventPage{Events: []LifecycleEvent{}}
	for rows.Next() {
		if len(page.Events) == q.Limit {
			page.Truncated = true
			break
		}
		var e LifecycleEvent
		if err := rows.Scan(&e.ID, &e.TimeNS, &e.HostID, &e.ContainerID, &e.Container,
			&e.App, &e.Action, &e.ExitCode, &e.Signal, &e.Health); err != nil {
			return EventPage{}, err
		}
		e.TS = e.TimeNS / 1_000_000
		page.Events = append(page.Events, e)
	}
	if !q.First {
		slices.Reverse(page.Events)
	}
	return page, rows.Err()
}
