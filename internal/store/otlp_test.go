package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestOTLPStorageUpgradeAndRetention(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "upgrade.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	old := time.Now().Add(-48 * time.Hour)
	logs := []LogRow{{TS: old.UnixNano(), App: "cart", Line: "checkout", OTLP: &LogContext{TraceID: "trace"}}}
	if err := s.InsertLogsContext(ctx, logs); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CAPSCOPE_ENABLE_NORMALIZE", "1")
	if err := s.NormalizeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.InsertLogsContext(ctx, logs); err != nil {
		t.Fatal(err)
	}
	got, err := s.QueryLogs(ctx, LogQuery{App: "cart", Q: "checkout"})
	if err != nil || len(got) != 2 || got[0].OTLP == nil || got[0].OTLP.TraceID != "trace" {
		t.Fatalf("standalone logs after normalization: %+v %v", got, err)
	}
	for _, app := range []string{"cart", "web"} {
		if err := s.InsertSpans(ctx, []Span{{TraceID: app, SpanID: "1", StartTs: old.UnixNano(), Service: app}}); err != nil {
			t.Fatal(err)
		}
		if err := s.InsertOTLPMetrics(ctx, []OTLPMetric{{App: app, TS: old.UnixNano(), Name: "hits", Point: []byte("{}")}}); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.PrunePerApp(ctx, map[string]time.Duration{"cart": time.Hour}); err != nil || n != 4 {
		t.Fatalf("pruned %d: %v", n, err)
	}
	var n int
	if err := s.r.QueryRowContext(ctx, `SELECT count(*) FROM otlp_log_context`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("orphaned context rows: %d, %v", n, err)
	}
	if n, err := s.Prune(ctx, 24*time.Hour, 24*time.Hour, 0); err != nil || n != 2 {
		t.Fatalf("global prune: %d %v", n, err)
	}
}

func TestOTLPBatchRollback(t *testing.T) {
	s := open(t)
	ctx := t.Context()
	if _, err := s.w.ExecContext(ctx, `CREATE TRIGGER reject_span BEFORE INSERT ON spans
		WHEN new.name='fail' BEGIN SELECT RAISE(ABORT,'test'); END;
		CREATE TRIGGER reject_metadata BEFORE INSERT ON otlp_log_context
		BEGIN SELECT RAISE(ABORT,'test'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertSpans(ctx, []Span{{Name: "first"}, {Name: "fail"}}); err == nil {
		t.Fatal("expected second span to fail")
	}
	if err := s.InsertLogsContext(ctx, []LogRow{{App: "web", OTLP: &LogContext{}}}); err == nil {
		t.Fatal("expected metadata failure")
	}
	for _, table := range []string{"logs", "spans", "logs_fts"} {
		var n int
		if err := s.r.QueryRowContext(ctx, "SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s contains %d rows after rollback: %v", table, n, err)
		}
	}
}
