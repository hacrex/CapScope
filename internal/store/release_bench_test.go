package store

import (
	"fmt"
	"testing"
	"time"
)

// Use the normal SQLite writer and the same batch size as BenchmarkInsertLogs.
// These numbers measure persistence, excluding OTLP decoding and HTTP.
func BenchmarkInsertOTLPLogs(b *testing.B) {
	s := open(b)
	now := time.Now()
	batch := make([]LogRow, 1000)
	for i := range batch {
		batch[i] = row("web", fmt.Sprintf(`{"level":"info","msg":"request handled","path":"/api/items/%d","ms":12}`, i), "info", now)
		batch[i].OTLP = &LogContext{
			TraceID: fmt.Sprintf("%032x", i+1), SpanID: fmt.Sprintf("%016x", i+1),
			Attributes: map[string]string{"http.request.method": "GET"},
		}
	}
	for b.Loop() {
		if err := s.InsertLogsContext(b.Context(), batch); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(b.N*len(batch))/b.Elapsed().Seconds(), "rows/s")
	rows, err := s.QueryLogs(b.Context(), LogQuery{App: "web", Limit: 1})
	if err != nil || len(rows) != 1 || rows[0].OTLP == nil || rows[0].OTLP.TraceID != batch[len(batch)-1].OTLP.TraceID {
		b.Fatalf("missing OTLP context after benchmark: %v", err)
	}
}

func BenchmarkReleaseSearch(b *testing.B) {
	s := open(b)
	now := time.Now()
	rows := make([]LogRow, 20_000)
	for i := range rows {
		line := "request completed"
		if i%100 == 0 {
			line = "upstream timeout"
		}
		rows[i] = row("web", line, "info", now.Add(time.Duration(i)*time.Millisecond))
	}
	if err := insertLogsWithContainer(s, "web", rows); err != nil {
		b.Fatal(err)
	}
	q := LogQuery{App: "web", Q: "upstream timeout", Limit: 50}
	for b.Loop() {
		// Check the FTS path directly so the substring fallback cannot hide a regression.
		found, err := s.queryLogsFTS(b.Context(), q)
		if err != nil || len(found) != q.Limit || found[49].ID != rows[19_900].ID {
			b.Fatalf("incorrect search results: %v", err)
		}
	}
}

func BenchmarkReleaseRecorder(b *testing.B) {
	s := open(b)
	start := time.Now().Add(-time.Minute).UnixMilli()
	for i := range 2000 {
		if err := s.RecordLifecycle(b.Context(), LifecycleEvent{
			App: "web", ContainerID: fmt.Sprintf("replica-%d", i%4),
			Action: "start", TimeNS: (start + int64(i)) * 1_000_000,
		}); err != nil {
			b.Fatal(err)
		}
	}
	q := EventQuery{App: "web", ContainerID: "replica-0", FromMS: start, ToMS: start + 1999, Limit: 200}
	for b.Loop() {
		page, err := s.Lifecycle(b.Context(), q)
		if err != nil || !page.Truncated || len(page.Events) != q.Limit ||
			page.Events[0].TS != start+1200 || page.Events[199].TS != start+1996 {
			b.Fatalf("incorrect recorder window: %v", err)
		}
	}
}
