package store

import (
	"context"
	"database/sql"
	"encoding/json"
)

// Keep OTLP context out of Docker's containers table. A service can export
// logs without a Docker ID or have a different name from the local container.
const otlpLogView = `
	DROP VIEW IF EXISTS logs_view;
	CREATE VIEW logs_view AS
	  SELECT l.id, l.ts, l.container_id, COALESCE(o.container,c.name,'') AS container,
	         COALESCE(o.app,c.app,'') AS app, l.host_id, l.stream, l.level, l.line,
	         COALESCE(o.context,'') AS otlp
	  FROM logs l
	  LEFT JOIN containers c ON l.container_id = c.id
	  LEFT JOIN otlp_log_context o ON l.id = o.log_id;
	CREATE TRIGGER IF NOT EXISTS otlp_log_delete AFTER DELETE ON logs BEGIN
	  DELETE FROM otlp_log_context WHERE log_id = old.id;
	END;`

const otlpMigration = `
	CREATE TABLE IF NOT EXISTS otlp_log_context(
	  log_id INTEGER PRIMARY KEY, app TEXT NOT NULL, container TEXT NOT NULL, context TEXT NOT NULL
	);
	CREATE TABLE IF NOT EXISTS otlp_metrics(
	  id INTEGER PRIMARY KEY AUTOINCREMENT, ts INTEGER NOT NULL, app TEXT NOT NULL,
	  host_id TEXT NOT NULL, name TEXT NOT NULL, unit TEXT NOT NULL, kind TEXT NOT NULL,
	  temporality INTEGER NOT NULL, monotonic INTEGER NOT NULL,
	  attributes TEXT NOT NULL, point TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_otlp_metrics_app_name_ts ON otlp_metrics(app,name,ts);
	CREATE INDEX IF NOT EXISTS idx_otlp_metrics_ts ON otlp_metrics(ts);
	CREATE INDEX IF NOT EXISTS idx_spans_start ON spans(start_ts);` + otlpLogView

type LogContext struct {
	TraceID    string            `json:"trace_id,omitempty"`
	SpanID     string            `json:"span_id,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

func scanLog(rows *sql.Rows, r *LogRow) error {
	var meta string
	if err := rows.Scan(&r.ID, &r.TS, &r.ContainerID, &r.Container, &r.App, &r.HostID, &r.Stream, &r.Level, &r.Line, &meta); err != nil {
		return err
	}
	if meta != "" {
		return json.Unmarshal([]byte(meta), &r.OTLP)
	}
	return nil
}

// OTLPMetric is one sample. Keep the point in ProtoJSON to retain exact
// int64 values, bucket counts, quantiles and exemplars without float coercion.
type OTLPMetric struct {
	TS          int64             `json:"ts"` // unix nanoseconds
	App         string            `json:"app"`
	HostID      string            `json:"host_id,omitempty"`
	Name        string            `json:"name"`
	Unit        string            `json:"unit,omitempty"`
	Kind        string            `json:"kind"`
	Temporality int32             `json:"temporality,omitempty"`
	Monotonic   bool              `json:"monotonic,omitempty"`
	Attributes  map[string]string `json:"attributes,omitempty"`
	Point       json.RawMessage   `json:"point"`
}

func insertBatch[T any](ctx context.Context, db *sql.DB, query string, rows []T, args func(T) ([]any, error)) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, query)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, row := range rows {
		values, err := args(row)
		if err != nil {
			return err
		}
		if _, err = stmt.ExecContext(ctx, values...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) InsertSpans(ctx context.Context, spans []Span) error {
	return insertBatch(ctx, s.w, spanInsert, spans, spanArgs)
}

func (s *Store) InsertOTLPMetrics(ctx context.Context, points []OTLPMetric) error {
	return insertBatch(ctx, s.w, `INSERT INTO otlp_metrics
		(ts,app,host_id,name,unit,kind,temporality,monotonic,attributes,point)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, points, func(p OTLPMetric) ([]any, error) {
		attrs, err := json.Marshal(p.Attributes)
		return []any{p.TS, p.App, p.HostID, p.Name, p.Unit, p.Kind, p.Temporality, p.Monotonic, string(attrs), string(p.Point)}, err
	})
}

// QueryOTLPMetrics returns recent points, optionally limited to one series.
func (s *Store) QueryOTLPMetrics(ctx context.Context, app, name string, limit int) ([]OTLPMetric, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	query := `SELECT ts,app,host_id,name,unit,kind,temporality,monotonic,attributes,point FROM otlp_metrics WHERE 1=1`
	var args []any
	if app != "" {
		query += " AND app=?"
		args = append(args, app)
	}
	if name != "" {
		query += " AND name=?"
		args = append(args, name)
	}
	rows, err := s.r.QueryContext(ctx, query+" ORDER BY ts DESC,id DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []OTLPMetric{}
	for rows.Next() {
		var p OTLPMetric
		var attrs, point string
		if err := rows.Scan(&p.TS, &p.App, &p.HostID, &p.Name, &p.Unit, &p.Kind, &p.Temporality, &p.Monotonic, &attrs, &point); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(attrs), &p.Attributes); err != nil {
			return nil, err
		}
		p.Point = json.RawMessage(point)
		out = append(out, p)
	}
	return out, rows.Err()
}
