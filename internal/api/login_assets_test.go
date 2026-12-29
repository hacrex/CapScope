package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"capscope/internal/auth"
	"capscope/internal/config"
)

func TestLoginAssetBoundary(t *testing.T) {
	for _, provider := range []string{"local", "proxy", "oidc"} {
		s := &Server{cfg: config.Config{AuthProvider: provider, AuthPass: "test-only", ProxyUserHeader: "Remote-User"}}
		if provider == "local" {
			s.sessions = auth.NewSessionManager(slog.Default())
		}
		h := s.auth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
		for _, path := range []string{"/", "/style.css", "/app.js", "/recorder.js", "/api/logs", "/api/snapshots/1/recorder", "/api/private.js"} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
			want := 204
			if strings.HasPrefix(path, "/api/") {
				want = 401
				if provider == "oidc" {
					want = 302
				}
			}
			if w.Code != want {
				t.Errorf("%s %s: got %d, want %d", provider, path, w.Code, want)
			}
		}
	}
}
