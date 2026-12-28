package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"capscope/internal/auth"
	"capscope/internal/store"
)

func TestOTLPViewerScope(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "scope.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	s := &Server{st: st, sessions: auth.NewSessionManager(slog.Default())}
	id, err := st.CreateUser("viewer", "unused", auth.RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceUserApps(id, []string{"cart"}); err != nil {
		t.Fatal(err)
	}
	token, err := s.sessions.CreateSession(id, "viewer", auth.RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	for _, app := range []string{"cart", "payments"} {
		if err := st.InsertSpans(t.Context(), []store.Span{{Service: app, TraceID: "abc", SpanID: app, Name: app}}); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertOTLPMetrics(t.Context(), []store.OTLPMetric{{App: app, Point: []byte("{}")}}); err != nil {
			t.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/traces", s.traces)
	mux.HandleFunc("GET /api/traces/{trace_id}", s.traceByID)
	mux.HandleFunc("GET /api/otlp/metrics", s.otlpMetrics)
	for _, tc := range []struct {
		path string
		code int
	}{
		{"/api/traces?app=cart&service=payments", 403},
		{"/api/traces?service=cart", 200},
		{"/api/traces/abc", 200},
		{"/api/traces?trace_id=abc&app=cart", 200},
		{"/api/otlp/metrics", 403},
		{"/api/otlp/metrics?app=payments", 403},
		{"/api/otlp/metrics?app=cart", 200},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != tc.code || strings.Contains(w.Body.String(), "payments") ||
			(tc.code == 200 && !strings.Contains(w.Body.String(), "cart")) {
			t.Errorf("%s: HTTP %d: %s", tc.path, w.Code, w.Body.String())
		}
	}
}
