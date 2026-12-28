package api

import (
	"net/http"
	"strconv"

	"capscope/internal/store"
)

func (s *Server) otlpMetrics(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	app := v.Get("app")
	if !s.requireScopedApp(w, r, app) {
		return
	}
	limit, _ := strconv.Atoi(v.Get("limit"))
	points, err := s.st.QueryOTLPMetrics(r.Context(), app, v.Get("name"), limit)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"points": points})
}

// A single distributed trace may cross several applications. Resolve access
// for every returned span, including for direct links and tree roots.
func (s *Server) visibleTrace(r *http.Request, traceID string) ([]store.Span, error) {
	spans, err := s.st.QuerySpansByTrace(r.Context(), traceID)
	if err != nil {
		return nil, err
	}
	apps, restricted := s.viewerScope(r)
	if !restricted {
		return spans, nil
	}
	visible := make([]store.Span, 0)
	for _, span := range spans {
		if appInScope(span.Service, apps) {
			visible = append(visible, span)
		}
	}
	return visible, nil
}
