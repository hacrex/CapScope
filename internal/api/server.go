// Package api serves the JSON/SSE API and the embedded web UI.
package api

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"capscope/internal/alerts"
	"capscope/internal/auth"
	"capscope/internal/collector"
	"capscope/internal/config"
	"capscope/internal/diagnosis"
	"capscope/internal/docker"
	"capscope/internal/hub"
	"capscope/internal/incidents"
	"capscope/internal/logproc"
	"capscope/internal/store"
	"capscope/internal/web"

	"capscope/internal/appbackup"
	"capscope/internal/cleanup"
	"capscope/internal/hardening"
	"capscope/internal/reports"
	"capscope/internal/safeedit"
	"capscope/internal/update"
)

// dashTTL is how long an assembled /api/dashboard payload stays fresh. The UI
// polls on its own cadence; this only prevents overlapping requests from each
// re-running every aggregation query.
const dashTTL = 15 * time.Second

// sseWriteTimeout bounds a single SSE write. A client that stops reading
// (dead tab, suspended laptop, full TCP window) would otherwise block the
// handler forever, pinning its goroutine and subscriber row buffer; the
// deadline converts that stall into a write error the handler returns on.
// It is reset before every write, so it only ever fires on a genuine stall.
const sseWriteTimeout = 60 * time.Second

// errPNGFull stops the PNG export's row paging once the render budget is
// met. It is a control-flow signal, not a failure, so the caller ignores it.
var errPNGFull = errors.New("png export line budget reached")

// dashCache is a tiny single-entry TTL cache for the dashboard payload, with a
// generation counter so data written after an assembly started cannot be
// cached stale (self-healing: a miss simply rebuilds).
type dashCache struct {
	mu     sync.Mutex
	value  map[string]any
	expiry time.Time
	gen    int64
}

func (c *dashCache) begin() (int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.value != nil && time.Now().Before(c.expiry) {
		return 0, true // fresh hit; caller serves c.value via get()
	}
	c.gen++
	return c.gen, false
}

func (c *dashCache) get() (map[string]any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.value != nil && time.Now().Before(c.expiry) {
		return c.value, true
	}
	return nil, false
}

func (c *dashCache) store(gen int64, v map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gen == c.gen { // no newer assembly superseded this one
		c.value = v
		c.expiry = time.Now().Add(dashTTL)
	}
}

type Server struct {
	cfg      config.Config
	st       *store.Store
	mgr      *collector.Manager
	hub      *hub.Hub
	log      *slog.Logger
	eng      *alerts.Engine       // nil when alerting is disabled
	sessions *auth.SessionManager // session manager (nil when auth is off)
	incid    *store.Store         // incident store uses store.Store methods (Phase 5)
	dash     dashCache            // short-lived /api/dashboard payload cache
	dk       *docker.Client       // Docker daemon behind the manager (nil when host info is not wired)
	host     hostCache            // /info + /system/df cache for /api/overview

	// DockNest parity features.
	appBackup     *appbackup.Service   // P0.4: app/container backups
	totpEnabled   bool                 // P0.3: TOTP MFA enabled
	cleanupScan   *cleanup.Scanner     // P3.1: server cleanup
	hardeningScan *hardening.Scanner   // P3.2: hardening scorecard
	updateCheck   *update.Checker      // P3.3: update center
	safeEdit      *safeedit.Editor     // P2.1: safe edit / auto-rollback
}

// WithAlerts attaches the alert engine so /api/alerts works.
func WithAlerts(e *alerts.Engine) func(*Server) { return func(s *Server) { s.eng = e } }

// WithAuth attaches a session manager for bearer-token login auth.
func WithAuth(a *auth.SessionManager) func(*Server) { return func(s *Server) { s.sessions = a } }

// WithUserStore attaches the store for user lookups (multi-user mode).
func WithUserStore(st *store.Store) func(*Server) { return func(s *Server) { s.st = st } }

// WithIncidents attaches the incident store (Phase 5).
func WithIncidents(st *store.Store) func(*Server) { return func(s *Server) { s.incid = st } }

// WithAppBackup attaches the app/container backup service (P0.4).
func WithAppBackup(svc *appbackup.Service) func(*Server) {
	return func(s *Server) { s.appBackup = svc }
}

// WithTotp enables TOTP multi-factor authentication (P0.3).
func WithTotp(enabled bool) func(*Server) {
	return func(s *Server) { s.totpEnabled = enabled }
}

// WithCleanup attaches the server cleanup scanner (P3.1).
func WithCleanup(svc *cleanup.Scanner) func(*Server) {
	return func(s *Server) { s.cleanupScan = svc }
}

// WithHardening attaches the hardening scorecard scanner (P3.2).
func WithHardening(svc *hardening.Scanner) func(*Server) {
	return func(s *Server) { s.hardeningScan = svc }
}

// WithUpdateCheck attaches the update center checker (P3.3).
func WithUpdateCheck(svc *update.Checker) func(*Server) {
	return func(s *Server) { s.updateCheck = svc }
}

// WithSafeEdit attaches the safe edit editor (P2.1).
func WithSafeEdit(svc *safeedit.Editor) func(*Server) {
	return func(s *Server) { s.safeEdit = svc }
}

func New(cfg config.Config, st *store.Store, mgr *collector.Manager, h *hub.Hub, log *slog.Logger, opts ...func(*Server)) *Server {
	s := &Server{cfg: cfg, st: st, mgr: mgr, hub: h, log: log}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.logout)
	mux.HandleFunc("GET /api/session", s.session)
	mux.HandleFunc("GET /api/oidc/login", s.oidcLogin)
	mux.HandleFunc("GET /api/oidc/callback", s.oidcCallback)
	mux.HandleFunc("POST /api/share", s.shareCreate)
	mux.HandleFunc("GET /s/{token}", s.sharePage)
	mux.HandleFunc("GET /api/containers", s.containers)
	mux.HandleFunc("GET /api/overview", s.overview)
	mux.HandleFunc("GET /api/hosts", s.hosts)
	mux.HandleFunc("GET /api/apps", s.apps)
	mux.HandleFunc("GET /api/logs", s.logs)
	mux.HandleFunc("GET /api/logs/export", s.logsExport)
	mux.HandleFunc("GET /api/logs/raw", s.logsRaw)
	mux.HandleFunc("GET /api/logs/stream", s.logStream)
	mux.HandleFunc("GET /api/access", s.access)
	mux.HandleFunc("GET /api/access/export", s.accessExport)
	mux.HandleFunc("GET /api/sql", s.sql)
	mux.Handle("POST /api/admin/redact-test", s.requireAdmin(http.HandlerFunc(s.redactTest)))
	mux.Handle("POST /api/admin/normalize-schema", s.requireAdmin(http.HandlerFunc(s.normalizeSchema)))
	mux.HandleFunc("GET /api/metrics", s.metrics)
	mux.HandleFunc("GET /api/metrics/promql", s.metricsPromQL)
	mux.HandleFunc("GET /api/otlp/metrics", s.otlpMetrics)
	mux.HandleFunc("GET /api/traces", s.traces)
	mux.HandleFunc("GET /api/traces/{trace_id}", s.traceByID)
	mux.HandleFunc("GET /api/recorder/events", s.recorderEvents)
	mux.HandleFunc("GET /api/snapshots/{id}/recorder", s.snapshotRecording)
	mux.HandleFunc("GET /api/snapshots", s.snapshots)
	mux.HandleFunc("GET /api/snapshots/{id}", s.snapshot)
	mux.HandleFunc("GET /api/snapshots/{id}/export", s.snapshotExport)
	mux.HandleFunc("GET /api/snapshots/{id}/incident.html", s.snapshotIncident)
	mux.HandleFunc("GET /api/snapshots/{id}/bundle", s.snapshotBundle)
	mux.HandleFunc("GET /api/alerts", s.alertsList)
	mux.HandleFunc("GET /api/alerts/rules", s.alertsRules)
	mux.HandleFunc("POST /api/alerts/test", s.alertsTest)
	mux.HandleFunc("POST /api/alerts/test-rule", s.alertsTestRule)
	mux.HandleFunc("POST /api/alerts/rules", s.alertsRulesSave)
	mux.HandleFunc("POST /api/alerts/rules/validate", s.alertsRulesValidate)
	mux.HandleFunc("GET /api/deploys", s.deploysList)
	mux.HandleFunc("POST /api/deploys", s.deploysCreate)
	mux.HandleFunc("GET /api/dashboard", s.dashboard)
	mux.HandleFunc("GET /api/crashloops", s.crashLoops)
	mux.HandleFunc("GET /api/anomalies", s.anomalies)
	mux.HandleFunc("GET /api/costs", s.costs)
	mux.HandleFunc("GET /api/log-clusters", s.logClusters)
	mux.HandleFunc("GET /api/evidence/verify", s.evidenceVerify)
	mux.HandleFunc("GET /api/evidence/head", s.evidenceHead)
	mux.HandleFunc("GET /api/evidence/chain", s.evidenceChain)
	mux.HandleFunc("GET /api/commit/", s.commitInfo)
	mux.HandleFunc("GET /api/oncall", s.onCall)
	mux.HandleFunc("GET /api/advice/", s.advice)
	mux.HandleFunc("GET /metrics", s.prometheus)
	// User management (Phase 3.3): admin only.
	mux.HandleFunc("GET /api/users", s.usersList)
	mux.HandleFunc("POST /api/users", s.usersCreate)
	mux.HandleFunc("POST /api/users/{id}/role", s.usersSetRole)
	mux.HandleFunc("GET /api/users/{id}/apps", s.userAppsList)
	mux.HandleFunc("PUT /api/users/{id}/apps", s.userAppsReplace)
	mux.HandleFunc("DELETE /api/users/{id}", s.usersDelete)
	// Incident management (Phase 5): admin writes, viewers read scoped apps.
	mux.HandleFunc("GET /api/incidents", s.incidentsList)
	mux.HandleFunc("GET /api/incidents/{id}", s.incidentGet)
	mux.HandleFunc("POST /api/incidents/{id}/state", s.incidentSetState)
	// Audit log (Phase 7): admin-only append-only trail of security-sensitive actions.
	mux.HandleFunc("GET /api/audit", s.auditList)
	// DockNest parity features.
	mux.HandleFunc("GET /api/update/check", s.updateCheckHandler)
	mux.Handle("GET /api/hardening/scan", s.requireAdmin(http.HandlerFunc(s.hardeningScanHandler)))
	mux.Handle("GET /api/cleanup/preview", s.requireAdmin(http.HandlerFunc(s.cleanupPreviewHandler)))
	mux.HandleFunc("GET /api/appbackup/backups", s.appBackupListHandler)
	mux.Handle("POST /api/appbackup/backup", s.requireAdmin(http.HandlerFunc(s.appBackupRunHandler)))
	mux.HandleFunc("POST /api/reports", s.reportsCreateHandler)
	mux.Handle("POST /api/safeedit/apply", s.requireAdmin(http.HandlerFunc(s.safeEditApplyHandler)))
	// Settings: sanitized configuration view (admin only). Secrets are omitted.
	mux.HandleFunc("GET /api/settings", s.settings)
	sub, _ := fs.Sub(web.FS, "static")
	staticHandler := http.FileServerFS(sub)
	// Static assets must be served with correct Content-Type (text/css for .css,
	// application/javascript for .js, etc.) because Go's http.FileServer only
	// sniffs content from the first 512 bytes — which returns text/plain for
	// CSS/JS. With X-Content-Type-Options: nosniff set, browsers then refuse
	// to apply those assets. Setting the header explicitly before ServeContent
	// runs prevents the sniffing fallback.
	mux.Handle("GET /", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ext := filepath.Ext(r.URL.Path); ext != "" {
			if ct := mime.TypeByExtension(ext); ct != "" {
				w.Header().Set("Content-Type", ct)
			}
		}
		staticHandler.ServeHTTP(w, r)
	}))
	// Apply security headers and rate limiting to everything.
	return s.securityHeaders(s.rateLimit(s.auth(mux)))
}

// sessionCookie carries the bearer token so streaming clients that cannot set
// an Authorization header (EventSource) authenticate like fetch() callers do.
// SameSite=Lax: sent on same-site GET requests (including EventSource), so
// live-tail streaming works behind reverse proxies like CapRover. Still blocks
// cross-site POSTs for CSRF protection.
const (
	sessionCookie = "capscope_token"
	cookieMaxAge  = 24 * 60 * 60 // session lifetime is 24h (see auth package)
)

// newSessionCookie writes the login cookie. Secure is set on HTTPS responses.
// Behind TLS-terminating reverse proxies (CapRover), X-Forwarded-Proto indicates
// the original client scheme so the Secure flag is set correctly.
func newSessionCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	secure := r.TLS != nil
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		secure = strings.ToLower(proto) == "https"
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
		Secure:   secure,
	})
}

// requestToken resolves the caller's session token from an Authorization
// header first, falling back to the login cookie.
func requestToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		return c.Value
	}
	return ""
}

// The login form is part of the embedded SPA. Only its exact static assets
// are public. Requests for incident data still go through normal auth.
func loginAsset(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch r.URL.Path {
	case "/", "/app.js", "/recorder.js", "/style.css":
		return true
	}
	return false
}

// proxyAuth trusts the identity header set by a reverse proxy in front of
// CapScope (AUTH_PROVIDER=proxy, PROXY_USER_HEADER=Remote-User by default).
// Authelia, Authentik, Cloudflare Access and friends set it after their own
// authentication; CapScope never sees a password in this mode.
//
// The header is whoever can reach CapScope's port: anything that connects
// directly — bypassing the proxy — can claim any identity. Publish only the
// proxy, keep CapScope on an internal network, and HTTPS stays on the proxy.
// Login-adjacent endpoints stay reachable so the SPA can boot and report state.
func (s *Server) proxyAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The SPA boots and reports state without a session; login is proxied
		// so authentication stays with the reverse proxy entirely. /s/ share
		// links are capability links: the token authorizes the redirect, and
		// the view the SPA then loads is auth-protected as usual.
		if r.URL.Path == "/healthz" || loginAsset(r) || strings.HasPrefix(r.URL.Path, "/s/") ||
			strings.HasPrefix(r.URL.Path, "/favicon") {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/api/login" && r.Method == http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		user := strings.TrimSpace(r.Header.Get(s.cfg.ProxyUserHeader))
		if user == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="capscope"`)
			http.Error(w, "unauthorized: "+s.cfg.ProxyUserHeader+" not set — connect through the reverse proxy that sets it", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) auth(next http.Handler) http.Handler {
	if s.cfg.AuthProvider == "proxy" {
		return s.proxyAuth(next)
	}
	if s.cfg.AuthProvider == "oidc" {
		return s.oidcAuth(next)
	}
	// Local password auth: fail closed. If AUTH_PASS is empty (which config
	// validation should already prevent when ALLOW_NO_AUTH is unset), deny
	// every request rather than passing through unauthenticated.
	// ALLOW_NO_AUTH=true is the only supported escape hatch.
	if s.cfg.AuthPass == "" || s.sessions == nil {
		if s.cfg.AuthProvider == "local" && !s.cfg.AllowNoAuth {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="capscope"`)
				http.Error(w, "authentication not configured: set AUTH_PASS (or ALLOW_NO_AUTH=true for local testing)", http.StatusUnauthorized)
			})
		}
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || loginAsset(r) || strings.HasPrefix(r.URL.Path, "/s/") ||
			strings.HasPrefix(r.URL.Path, "/favicon") {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/api/login" && r.Method == http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/api/oidc/login" || strings.HasPrefix(r.URL.Path, "/api/oidc/callback") {
			next.ServeHTTP(w, r)
			return
		}
		token := requestToken(r)
		if token == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="capscope"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if _, _, _, ok := s.sessions.Validate(token); !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="capscope"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireAdmin wraps next so that only admin-role sessions can proceed.
func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := requestToken(r)
		if token == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="capscope"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _, role, ok := s.sessions.Validate(token)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="capscope"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if role != auth.RoleAdmin {
			http.Error(w, "forbidden: admin required", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// noApps is a non-empty sentinel returned by viewerScope when the user's app
// scope cannot be resolved (store error). It never matches a real app name,
// so the store enforces an empty IN() clause (matching nothing) instead of
// treating an empty slice as unrestricted — scope errors fail closed.
var noApps = []string{"__capscope_invalid_scope__"}

// viewerScope returns the explicit app scope for local/OIDC viewer sessions.
// Admins and auth-disabled deployments are unrestricted. Proxy-auth users do
// not have local user records and therefore remain globally read-only.
func (s *Server) viewerScope(r *http.Request) ([]string, bool) {
	if s.sessions == nil || s.st == nil || s.cfg.AuthProvider == "proxy" {
		return nil, false
	}
	uid, _, role, ok := s.sessions.Validate(requestToken(r))
	if !ok || role == auth.RoleAdmin {
		return nil, false
	}
	apps, err := s.st.UserApps(uid)
	if err != nil {
		return noApps, true
	}
	if len(apps) == 0 {
		return noApps, true
	}
	return apps, true
}

func appInScope(app string, apps []string) bool {
	for _, allowed := range apps {
		if allowed == app {
			return true
		}
	}
	return false
}

func (s *Server) requireScopedApp(w http.ResponseWriter, r *http.Request, app string) bool {
	apps, restricted := s.viewerScope(r)
	if restricted && !appInScope(app, apps) {
		http.Error(w, "forbidden: application is not assigned to this user", http.StatusForbidden)
		return false
	}
	return true
}

// oidcAuth is the middleware for AUTH_PROVIDER=oidc. It redirects unauthenticated
// requests to /api/oidc/login to start the OIDC flow.
func (s *Server) oidcAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || loginAsset(r) || strings.HasPrefix(r.URL.Path, "/s/") ||
			strings.HasPrefix(r.URL.Path, "/favicon") {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/api/oidc/login" || strings.HasPrefix(r.URL.Path, "/api/oidc/callback") {
			next.ServeHTTP(w, r)
			return
		}
		token := requestToken(r)
		if token == "" {
			http.Redirect(w, r, "/api/oidc/login?redirect_to="+url.QueryEscape(r.URL.Path), http.StatusFound)
			return
		}
		if _, _, _, ok := s.sessions.Validate(token); !ok {
			http.Redirect(w, r, "/api/oidc/login?redirect_to="+url.QueryEscape(r.URL.Path), http.StatusFound)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// login validates username/password against AUTH_USER/AUTH_PASS and issues a
// bearer token. Body: {"username": "...", "password": "..."}.
// Rate limiting is enforced by the rateLimit middleware (see security.go).
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AuthProvider == "proxy" {
		fail(w, 400, errors.New("AUTH_PROVIDER=proxy — authentication is handled by the reverse proxy setting "+s.cfg.ProxyUserHeader))
		return
	}
	if s.cfg.AuthProvider == "oidc" {
		fail(w, 400, errors.New("AUTH_PROVIDER=oidc — use /api/oidc/login instead"))
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.sessions == nil {
		fail(w, 500, errors.New("sessions not configured"))
		return
	}
	var creds struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&creds); err != nil {
		fail(w, 400, err)
		return
	}
	user, err := s.st.GetUserByName(creds.Username)
	if err != nil {
		fail(w, 401, auth.ErrInvalidCredentials)
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(creds.Password)); err != nil {
		fail(w, 401, auth.ErrInvalidCredentials)
		return
	}
	token, err := s.sessions.CreateSession(user.ID, user.Name, user.Role)
	if err != nil {
		fail(w, 500, err)
		return
	}
	// Mirror the token into an HttpOnly cookie: EventSource cannot send an
	// Authorization header, so /api/logs/stream (live tail) needs the cookie.
	newSessionCookie(w, r, token, cookieMaxAge)
	writeJSON(w, map[string]any{"token": token, "user": user.Name, "role": user.Role})
	s.auditLog(r, "login", "auth", user.Name, map[string]string{"provider": s.cfg.AuthProvider})
}

// logout deletes the caller's session.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.cfg.AuthProvider == "proxy" {
		// Nothing to delete: sessions live in the reverse proxy. The UI stays
		// in the proxy's own flow for logging out.
		writeJSON(w, map[string]string{"status": "logged out"})
		return
	}
	token := requestToken(r)
	var actor string
	if token != "" {
		if _, name, _, ok := s.sessions.Validate(token); ok {
			actor = name
		}
	}
	if token != "" {
		s.sessions.Delete(token)
	}
	newSessionCookie(w, r, "", -1) // clear the login cookie
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "logged out"})
	s.auditLog(r, "logout", "auth", actor, nil)
}

// session returns the authenticated user, or 401 when no valid session exists.
// When auth is disabled (no AUTH_PASS configured), it reports auth_enabled:false
// with an anonymous user so the SPA can skip the login overlay entirely.
func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AuthProvider == "proxy" {
		user := strings.TrimSpace(r.Header.Get(s.cfg.ProxyUserHeader))
		if user == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		// Sessionless: the reverse proxy owns the credential. Report a nominal
		// expiry so the SPA's expiry-warning banner stays quiet.
		writeJSON(w, map[string]any{"auth_enabled": true, "user": user, "role": auth.RoleViewer, "expires_at": time.Now().Add(24 * time.Hour).Unix()})
		return
	}
	if s.cfg.AuthProvider == "oidc" {
		// OIDC: the session cookie is set by /api/oidc/callback. Validate it.
		token := requestToken(r)
		if token == "" {
			writeJSON(w, map[string]any{"auth_enabled": true, "user": "anonymous", "expires_at": 0})
			return
		}
		userID, name, role, ok := s.sessions.Validate(token)
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		writeJSON(w, map[string]any{"auth_enabled": true, "user": name, "role": role, "user_id": userID, "expires_at": s.sessions.Expiry(token)})
		return
	}
	if s.cfg.AuthPass == "" || s.sessions == nil {
		writeJSON(w, map[string]any{"auth_enabled": false, "user": "anonymous", "expires_at": 0})
		return
	}
	token := requestToken(r)
	_, name, role, ok := s.sessions.Validate(token)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	writeJSON(w, map[string]any{"auth_enabled": true, "user": name, "role": role, "expires_at": s.sessions.Expiry(token)})
}

// oidcLogin starts the OIDC authorization code flow with PKCE.
// Query (optional): ?redirect_to=/logs  where to go after login.
func (s *Server) oidcLogin(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AuthProvider != "oidc" {
		fail(w, 400, errors.New("OIDC is not configured (AUTH_PROVIDER=oidc)"))
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// The callback must match what the provider expects: a real URL, not the
	// ":8080"-style listen address.
	redirectURI := oidcCallbackURL(r)
	if s.cfg.OIDCClientID == "" || s.cfg.OIDCIssuer == "" {
		fail(w, 500, errors.New("OIDC is not fully configured"))
		return
	}
	// Build the provider fresh each time (Discovery is cheap and cached by the provider)
	prov, err := auth.NewProvider(s.cfg.OIDCIssuer, s.cfg.OIDCClientID, s.cfg.OIDCClientSecret, s.cfg.AuthUser, s.log)
	if err != nil {
		fail(w, 500, fmt.Errorf("oidc discovery failed: %w", err))
		return
	}
	redirectTo := oidcRedirectTarget(r.URL.Query().Get("redirect_to"))
	authURL, state, err := prov.AuthorizationURL(redirectURI, redirectTo)
	if err != nil {
		fail(w, 500, fmt.Errorf("oidc: build auth URL failed: %w", err))
		return
	}
	// Store the state in a short-lived cookie so the callback can verify it.
	http.SetCookie(w, &http.Cookie{
		Name:     "oidc_state",
		Value:    state,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   600, // 10 minutes
		Secure:   cookieSecure(r),
	})
	http.Redirect(w, r, authURL, http.StatusFound)
}

// oidcRedirectTarget validates a post-login redirect target: it must be a
// same-origin path (start with "/", no scheme, no protocol-relative "//").
// Anything else falls back to "/", preventing open redirects.
func oidcRedirectTarget(v string) string {
	if v == "" {
		return "/"
	}
	if !strings.HasPrefix(v, "/") || strings.HasPrefix(v, "//") || strings.Contains(v, "://") {
		return "/"
	}
	return v
}

// oidcCallbackURL builds the absolute callback URL this service registers with
// the OIDC provider, derived from the request's Host and the original scheme.
func oidcCallbackURL(r *http.Request) string {
	scheme := "https"
	if r.TLS == nil {
		if proto := strings.ToLower(r.Header.Get("X-Forwarded-Proto")); proto != "" {
			scheme = proto
		} else {
			scheme = "http"
		}
	}
	return scheme + "://" + r.Host + "/api/oidc/callback"
}

// cookieSecure reports whether the response should mark cookies Secure.
func cookieSecure(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.ToLower(r.Header.Get("X-Forwarded-Proto")) == "https"
}

// oidcCallback handles the OIDC authorization response.
// Query params: code, state, error, error_description.
func (s *Server) oidcCallback(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AuthProvider != "oidc" {
		fail(w, 400, errors.New("OIDC is not configured (AUTH_PROVIDER=oidc)"))
		return
	}
	if r.URL.Query().Get("error") != "" {
		fail(w, 400, errors.New("oidc: "+r.URL.Query().Get("error_description")))
		return
	}
	code := r.URL.Query().Get("code")
	stateParam := r.URL.Query().Get("state")
	if code == "" || stateParam == "" {
		fail(w, 400, errors.New("oidc: missing code or state"))
		return
	}
	// Verify state against the cookie.
	cookie, err := r.Cookie("oidc_state")
	if err != nil || cookie.Value != stateParam {
		fail(w, 400, errors.New("oidc: state mismatch"))
		return
	}
	// Clear the state cookie.
	http.SetCookie(w, &http.Cookie{
		Name:     "oidc_state",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   cookieSecure(r),
	})

	prov, err := auth.NewProvider(s.cfg.OIDCIssuer, s.cfg.OIDCClientID, s.cfg.OIDCClientSecret, s.cfg.AuthUser, s.log)
	if err != nil {
		fail(w, 500, fmt.Errorf("oidc discovery failed: %w", err))
		return
	}
	redirectURI := oidcCallbackURL(r)
	name, redirectToParam, err := prov.Callback(redirectURI, stateParam, code)
	if err != nil {
		fail(w, 400, fmt.Errorf("oidc: callback failed: %w", err))
		return
	}
	// Find or create the user in the store.
	u, err := s.st.GetUserByName(name)
	if err != nil {
		// Auto-provision the first user as admin.
		users, err := s.st.ListUsers()
		if err != nil {
			fail(w, 500, err)
			return
		}
		role := auth.RoleViewer
		if len(users) == 0 {
			role = auth.RoleAdmin
		}
		userID, err := s.st.CreateUser(name, "", role)
		if err != nil {
			fail(w, 500, fmt.Errorf("oidc: create user failed: %w", err))
			return
		}
		u = &store.User{ID: userID, Name: name, Role: role}
	}
	token, err := s.sessions.CreateSession(u.ID, u.Name, u.Role)
	if err != nil {
		fail(w, 500, err)
		return
	}
	newSessionCookie(w, r, token, cookieMaxAge)
	// The redirect target was captured in the state at login; validate it
	// before redirecting (no open redirect to an arbitrary URL).
	redirectTo := oidcRedirectTarget(redirectToParam)
	http.Redirect(w, r, redirectTo, http.StatusFound)
}

// shareCreate issues an expiring capability link for the current view. Body:
// {"qs":"tab=logs&app=web&range=1d&q=x","hash":"crash=12","ttl":"24h"}.
// The link expires server-side and redirects to the saved view.
func (s *Server) shareCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		QS   string `json:"qs"`
		Hash string `json:"hash"`
		TTL  string `json:"ttl"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		fail(w, 400, err)
		return
	}
	qs := strings.TrimPrefix(strings.TrimSpace(body.QS), "?")
	hash := strings.TrimPrefix(body.Hash, "#")
	// Whitelist the query-string characters on the way in: the redirect target
	// must stay a same-origin URL that demo/applyURL can parse.
	if qs == "" && hash == "" {
		fail(w, 400, errors.New("share: qs or hash required"))
		return
	}
	if len(qs) > 2048 || len(hash) > 64 || strings.ContainsAny(qs+hash, "\n\r\"'<>\\") {
		fail(w, 400, errors.New("share: qs/hash malformed or too long"))
		return
	}
	ttl := 7 * 24 * time.Hour
	if d, err := config.ParseDuration(body.TTL); err == nil && d > 0 {
		ttl = d
	}
	if ttl < time.Minute {
		ttl = time.Minute
	}
	if ttl > 90*24*time.Hour {
		ttl = 90 * 24 * time.Hour
	}
	sh, err := s.st.CreateShare(r.Context(), qs, hash, ttl)
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"url": "/s/" + sh.Token, "expires_at": sh.ExpiresMs})
}

// ---- user management (Phase 3.3) ----

// usersList returns all users (admin only).
func (s *Server) usersList(w http.ResponseWriter, r *http.Request) {
	if s.sessions == nil {
		http.Error(w, "forbidden: admin authentication is not configured", http.StatusForbidden)
		return
	}
	token := requestToken(r)
	if _, _, role, ok := s.sessions.Validate(token); !ok || role != auth.RoleAdmin {
		http.Error(w, "forbidden: admin required", http.StatusForbidden)
		return
	}
	users, err := s.st.ListUsers()
	if err != nil {
		fail(w, 500, err)
		return
	}
	// Never return password hashes.
	out := make([]map[string]any, 0, len(users))
	for _, u := range users {
		apps, _ := s.st.UserApps(u.ID)
		out = append(out, map[string]any{
			"id":         u.ID,
			"name":       u.Name,
			"role":       u.Role,
			"created_ms": u.CreatedMs,
			"apps":       apps,
		})
	}
	writeJSON(w, map[string]any{"users": out})
}

// usersCreate creates a new user (admin only).
func (s *Server) usersCreate(w http.ResponseWriter, r *http.Request) {
	if s.sessions == nil {
		http.Error(w, "forbidden: admin authentication is not configured", http.StatusForbidden)
		return
	}
	token := requestToken(r)
	if _, _, role, ok := s.sessions.Validate(token); !ok || role != auth.RoleAdmin {
		http.Error(w, "forbidden: admin required", http.StatusForbidden)
		return
	}
	var body struct {
		Name     string   `json:"name"`
		Password string   `json:"password"`
		Role     string   `json:"role"`
		Apps     []string `json:"apps"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		fail(w, 400, err)
		return
	}
	if body.Name == "" || body.Password == "" {
		fail(w, 400, errors.New("name and password are required"))
		return
	}
	if body.Role != auth.RoleAdmin && body.Role != auth.RoleViewer {
		body.Role = auth.RoleViewer
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(body.Password), bcrypt.DefaultCost)
	if err != nil {
		fail(w, 500, err)
		return
	}
	id, err := s.st.CreateUser(body.Name, string(hash), body.Role)
	if err != nil {
		fail(w, 400, fmt.Errorf("user already exists: %s", body.Name))
		return
	}
	if body.Role == auth.RoleViewer {
		if err := s.st.ReplaceUserApps(id, body.Apps); err != nil {
			fail(w, 500, err)
			return
		}
	}
	writeJSON(w, map[string]any{"id": id, "name": body.Name, "role": body.Role})
	s.auditLog(r, "user_mgmt", "create", body.Name, map[string]string{"role": body.Role, "apps": strings.Join(body.Apps, ",")})
}

func (s *Server) userAppsList(w http.ResponseWriter, r *http.Request) {
	if s.sessions == nil || s.sessions.Role(requestToken(r)) != auth.RoleAdmin {
		http.Error(w, "forbidden: admin required", http.StatusForbidden)
		return
	}
	var id int64
	if _, err := fmt.Sscanf(r.PathValue("id"), "%d", &id); err != nil {
		fail(w, 400, errors.New("invalid user id"))
		return
	}
	apps, err := s.st.UserApps(id)
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"apps": apps})
}

func (s *Server) userAppsReplace(w http.ResponseWriter, r *http.Request) {
	if s.sessions == nil || s.sessions.Role(requestToken(r)) != auth.RoleAdmin {
		http.Error(w, "forbidden: admin required", http.StatusForbidden)
		return
	}
	var id int64
	if _, err := fmt.Sscanf(r.PathValue("id"), "%d", &id); err != nil {
		fail(w, 400, errors.New("invalid user id"))
		return
	}
	var body struct {
		Apps []string `json:"apps"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		fail(w, 400, err)
		return
	}
	user, err := s.st.GetUserByID(id)
	if err != nil {
		fail(w, 404, err)
		return
	}
	if user.Role == auth.RoleAdmin {
		fail(w, 400, errors.New("admin users have access to every application"))
		return
	}
	if err := s.st.ReplaceUserApps(id, body.Apps); err != nil {
		fail(w, 400, err)
		return
	}
	s.sessions.RevokeUser(id)
	writeJSON(w, map[string]any{"ok": true, "apps": body.Apps})
	s.auditLog(r, "user_mgmt", "apps", strconv.FormatInt(id, 10), map[string]string{"apps": strings.Join(body.Apps, ",")})
}

// usersSetRole changes a user's role (admin only).
func (s *Server) usersSetRole(w http.ResponseWriter, r *http.Request) {
	if s.sessions == nil {
		http.Error(w, "forbidden: admin authentication is not configured", http.StatusForbidden)
		return
	}
	token := requestToken(r)
	if _, _, role, ok := s.sessions.Validate(token); !ok || role != auth.RoleAdmin {
		http.Error(w, "forbidden: admin required", http.StatusForbidden)
		return
	}
	idStr := r.PathValue("id")
	var id int64
	if _, err := fmt.Sscanf(idStr, "%d", &id); err != nil {
		fail(w, 400, errors.New("invalid user id"))
		return
	}
	var body struct {
		Role string `json:"role"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		fail(w, 400, err)
		return
	}
	if err := s.st.UpdateUserRole(id, body.Role); err != nil {
		fail(w, 400, err)
		return
	}
	s.sessions.RevokeUser(id)
	writeJSON(w, map[string]any{"ok": true})
	s.auditLog(r, "user_mgmt", "role", strconv.FormatInt(id, 10), map[string]string{"role": body.Role})
}

// usersDelete removes a user (admin only).
func (s *Server) usersDelete(w http.ResponseWriter, r *http.Request) {
	if s.sessions == nil {
		http.Error(w, "forbidden: admin authentication is not configured", http.StatusForbidden)
		return
	}
	token := requestToken(r)
	if _, _, role, ok := s.sessions.Validate(token); !ok || role != auth.RoleAdmin {
		http.Error(w, "forbidden: admin required", http.StatusForbidden)
		return
	}
	idStr := r.PathValue("id")
	var id int64
	if _, err := fmt.Sscanf(idStr, "%d", &id); err != nil {
		fail(w, 400, errors.New("invalid user id"))
		return
	}
	// Prevent self-delete.
	if _, _, _, ok := s.sessions.Validate(token); ok {
		if uid := s.sessions.UserID(token); uid == id {
			fail(w, 400, errors.New("cannot delete yourself"))
			return
		}
	}
	if err := s.st.DeleteUser(id); err != nil {
		fail(w, 400, err)
		return
	}
	s.sessions.RevokeUser(id)
	writeJSON(w, map[string]any{"ok": true})
	s.auditLog(r, "user_mgmt", "delete", strconv.FormatInt(id, 10), nil)
}

// sharePage redirects to the saved view when the capability token is still
// alive. Unknown/expired links read exactly the same (410, no oracle).
func (s *Server) sharePage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	sh, err := s.st.GetShare(ctx, r.PathValue("token"))
	if err != nil {
		http.Error(w, "share link not found or expired", http.StatusGone)
		return
	}
	target := "/?" + sh.QS
	if sh.Hash != "" {
		target += "#" + sh.Hash
	}
	if target == "/?" {
		target = "/"
	}
	http.Redirect(w, r, target, http.StatusFound)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, err error) {
	http.Error(w, err.Error(), code)
}

func (s *Server) containers(w http.ResponseWriter, r *http.Request) {
	conts := s.mgr.Containers(r.URL.Query().Get("host"))
	if apps, restricted := s.viewerScope(r); restricted {
		filtered := conts[:0]
		for _, c := range conts {
			if appInScope(c.App, apps) {
				filtered = append(filtered, c)
			}
		}
		conts = filtered
	}
	// Group containers by swarm node ID for cross-node visibility.
	byNode := make(map[string][]collector.ContainerInfo)
	for _, c := range conts {
		key := c.SwarmNodeID
		if key == "" {
			key = c.HostID
		}
		if key == "" {
			key = "local"
		}
		byNode[key] = append(byNode[key], c)
	}
	writeJSON(w, map[string]any{
		"containers": conts,
		"by_node":    byNode,
	})
}

func (s *Server) hosts(w http.ResponseWriter, r *http.Request) {
	list, err := s.st.ListHosts(r.Context())
	if err != nil {
		fail(w, 500, err)
		return
	}
	if list == nil {
		list = []store.Host{}
	}
	writeJSON(w, map[string]any{"hosts": list})
}

func (s *Server) apps(w http.ResponseWriter, r *http.Request) {
	a, err := s.st.AppSummaries(r.Context(), r.URL.Query().Get("host"))
	if err != nil {
		fail(w, 500, err)
		return
	}
	if a == nil {
		a = []store.AppSummary{}
	}
	if apps, restricted := s.viewerScope(r); restricted {
		filtered := a[:0]
		for _, item := range a {
			if appInScope(item.App, apps) {
				filtered = append(filtered, item)
			}
		}
		a = filtered
	}
	writeJSON(w, map[string]any{"apps": a})
}

// parseLogQuery reads the shared filter parameters used by /api/logs and /api/logs/stream.
func parseLogQuery(r *http.Request) (store.LogQuery, error) {
	v := r.URL.Query()
	q := store.LogQuery{
		App:       v.Get("app"),
		Container: v.Get("container"),
		Q:         v.Get("q"),
	}
	switch v.Get("stream") {
	case "stdout", "o":
		q.Stream = "o"
	case "stderr", "e":
		q.Stream = "e"
	}
	if l := v.Get("level"); l != "" {
		for _, x := range strings.Split(l, ",") {
			if x = strings.TrimSpace(x); x != "" {
				q.Levels = append(q.Levels, x)
			}
		}
	}
	if b, _ := strconv.ParseBool(v.Get("regex")); b && q.Q != "" {
		re, err := regexp.Compile("(?i)" + q.Q)
		if err != nil {
			return q, fmt.Errorf("invalid regex: %w", err)
		}
		q.Regex = re
	}
	q.SinceMs = parseSince(v.Get("since"))
	q.UntilMs, _ = strconv.ParseInt(v.Get("until"), 10, 64)
	q.AfterID, _ = strconv.ParseInt(v.Get("after_id"), 10, 64)
	// The UI speaks since_id for /api/logs catch-ups; accept it as an alias so
	// both names work instead of one silently being ignored.
	if q.AfterID == 0 {
		q.AfterID, _ = strconv.ParseInt(v.Get("since_id"), 10, 64)
	}
	q.BeforeID, _ = strconv.ParseInt(v.Get("before_id"), 10, 64)
	q.Asc = v.Get("asc") == "1"
	q.Limit, _ = strconv.Atoi(v.Get("limit"))
	if q.Limit <= 0 || q.Limit > 5000 {
		q.Limit = 500 // mirror store.QueryLogs so paging math is exact here too
	}
	return q, nil
}

// parseSince accepts a relative duration ("15m", "2h", "1d") or an epoch in milliseconds.
func parseSince(s string) int64 {
	if s == "" {
		return 0
	}
	if d, err := config.ParseDuration(s); err == nil {
		return time.Now().Add(-d).UnixMilli()
	}
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	q, err := parseLogQuery(r)
	if err != nil {
		fail(w, 400, err)
		return
	}
	if apps, restricted := s.viewerScope(r); restricted {
		q.AllowedApps = apps
	}
	rows, err := s.st.QueryLogs(r.Context(), q)
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"logs": rows})
}

// access serves the GoAccess-style dashboard aggregates for one window:
// totals, status-code distribution, top paths/IPs/referrers and a timeline.
func (s *Server) access(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	if apps, restricted := s.viewerScope(r); restricted && !appInScope(v.Get("app"), apps) {
		http.Error(w, "forbidden: choose an assigned application", http.StatusForbidden)
		return
	}
	rng := time.Hour
	if d, err := config.ParseDuration(v.Get("range")); err == nil && d > 0 {
		rng = d
	}
	bucket := rng.Milliseconds() / 300
	if bucket < 30000 {
		bucket = 30000
	}
	topN := 20
	if n, err := strconv.Atoi(v.Get("top")); err == nil && n > 0 && n <= 100 {
		topN = n
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	agg, err := s.st.QueryAccessFiltered(ctx, v.Get("app"), v.Get("status"), time.Now().Add(-rng).UnixMilli(), 0, bucket, topN)
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, agg)
}

// csvHeader writes the download fields common to both CSV exports.
func csvHeader(w http.ResponseWriter, name string) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
}

// logsExport streams the log table as CSV, paginating by id so exports can
// reach beyond the normal 5000-row API cap (200k lines at most).
// logsExport streams the matching rows as CSV; `fmt=json` streams the same
// rows as one JSON document (Phase 6.2: any-range export for BI tools).
func (s *Server) logsExport(w http.ResponseWriter, r *http.Request) {
	q, err := parseLogQuery(r)
	if err != nil {
		fail(w, 400, err)
		return
	}
	if apps, restricted := s.viewerScope(r); restricted {
		q.AllowedApps = apps
	}
	if r.URL.Query().Get("fmt") == "json" {
		s.logsExportJSON(w, r, q)
		return
	}
	if r.URL.Query().Get("fmt") == "png" {
		s.logsExportPNG(w, r, q)
		return
	}
	csvHeader(w, "capscope-logs.csv")
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"ts", "ts_ms", "container_id", "container", "app", "stream", "level", "line"})
	defer cw.Flush()
	// Page at the store's maximum: parseLogQuery defaults limit to 500, which
	// would make paging needlessly slow (and, on the FTS path, fragile).
	q.Limit = 5000
	err = s.eachLogRow(r.Context(), q, 200_000, func(l store.LogRow) error { // matches the documented export ceiling (docs/API.md)
		return cw.Write([]string{
			time.Unix(0, l.TS).UTC().Format(time.RFC3339Nano), itoa64(l.TSMs),
			l.ContainerID, l.Container, l.App, streamName(l.Stream), l.Level, l.Line,
		})
	})
	if err != nil {
		_ = err // headers are already sent; a mid-stream error leaves a truncated file either way
	}
}

// eachLogRow pages the log store ascending up to exportCap and calls fn per
// row. Shared by the CSV and raw-text exports so both reach the same ceiling
// with the same FTS overlap guard.
func (s *Server) eachLogRow(ctx context.Context, q store.LogQuery, exportCap int, fn func(store.LogRow) error) error {
	// Walk oldest→newest so q.AfterID=lastID genuinely advances through the
	// whole range: without this, page 1 is the newest page (DESC then flipAsc),
	// lastID becomes the table's maximum id, and page 2 (`id > max`) is empty.
	q.Asc = true
	written := 0
	lastID := int64(0) // highest id already written; rows are always ascending
	for written < exportCap && ctx.Err() == nil {
		rows, err := s.st.QueryLogs(ctx, q)
		if err != nil || len(rows) == 0 {
			if err != nil {
				return err
			}
			return nil
		}
		// Skip rows already emitted. This matters on the FTS fast path, which
		// re-runs its own query and may return an overlapping newest-first
		// page regardless of AfterID.
		start := 0
		for start < len(rows) && rows[start].ID <= lastID {
			start++
		}
		fresh := rows[start:]
		if len(fresh) == 0 {
			return nil // no forward progress: everything returned was already written
		}
		pageSize := q.Limit
		if pageSize <= 0 || pageSize > 5000 {
			pageSize = 500
		}
		for _, l := range fresh {
			if written == exportCap {
				return nil
			}
			if err := fn(l); err != nil {
				return err
			}
			written++
			lastID = l.ID
		}
		if len(fresh) < pageSize {
			return nil // partial page: result set exhausted (or regex scan cap hit)
		}
		// Force subsequent pages strictly ascending from the last written id.
		q.AfterID = lastID
	}
	return nil
}

// logsRaw streams the raw line text, one row per line, no CSV quoting —
// the shape pipe/grep/awk expects beside the CSV export.
func (s *Server) logsRaw(w http.ResponseWriter, r *http.Request) {
	q, err := parseLogQuery(r)
	if err != nil {
		fail(w, 400, err)
		return
	}
	if apps, restricted := s.viewerScope(r); restricted {
		q.AllowedApps = apps
	}
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Disposition", `attachment; filename="capscope-logs.txt"`)
	q.Limit = 5000
	const exportCap = 200_000 // same ceiling as the CSV export
	first := true
	_ = s.eachLogRow(r.Context(), q, exportCap, func(l store.LogRow) error {
		if !first {
			w.Write([]byte{'\n'})
		}
		first = false
		_, err := w.Write([]byte(l.Line))
		return err
	})
}

// logsExportJSON streams the same paging shape as the CSV export but as a
// valid JSON document — `{"logs":[...]}` — so any range fits into jq or a BI
// pipeline without the /api/logs limit page cap.
func (s *Server) logsExportJSON(w http.ResponseWriter, r *http.Request, q store.LogQuery) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Content-Disposition", `attachment; filename="capscope-logs.json"`)
	q.Limit = 5000
	const exportCap = 200_000 // same ceiling as the CSV export
	w.Write([]byte(`{"logs":[`))
	first := true
	_ = s.eachLogRow(r.Context(), q, exportCap, func(l store.LogRow) error {
		b, err := json.Marshal(l)
		if err != nil {
			return err
		}
		if !first {
			w.Write([]byte(","))
		}
		first = false
		_, err = w.Write(b)
		return err
	})
	w.Write([]byte(`]}`))
}

// logsExportPNG streams the matching rows as a PNG image (visual export).
// Renders each log row as monospace text on a PNG canvas using a built-in
// 5x5 bitmap font (no external font dependencies).
func (s *Server) logsExportPNG(w http.ResponseWriter, r *http.Request, q store.LogQuery) {
	h := w.Header()
	h.Set("Content-Type", "image/png")
	h.Set("Content-Disposition", `attachment; filename="capscope-logs.png"`)
	q.Limit = 5000

	// The render budget applies during collection, not after: buffering up to
	// exportCap rows (200k × line text) and only then truncating to maxLines
	// spent ~120 MB per request — enough to OOM the process on a long range.
	// maxLines is the real ceiling; the pixel check below stays as a guard.
	const (
		maxLineLen = 200  // chars rendered per line
		maxLines   = 4000 // lines rendered in one PNG
		maxPixels  = 4_000_000
	)
	var rows []store.LogRow
	_ = s.eachLogRow(r.Context(), q, maxLines, func(l store.LogRow) error {
		rows = append(rows, l)
		if len(rows) >= maxLines {
			return errPNGFull // stop paging; eachLogRow propagates it
		}
		return nil
	})
	if len(rows) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	const (
		charW   = 6
		charH   = 8
		marginX = 10
		marginY = 10
		lineGap = 2
	)

	type line struct {
		text string
	}
	lines := make([]line, 0, len(rows))
	maxTextLen := 0
	for _, l := range rows {
		ts := time.Unix(0, l.TS).UTC().Format("15:04:05.000")
		text := fmt.Sprintf("%s %s %s %s %s %s %s", ts, l.ContainerID, l.Container, l.App, l.Stream, l.Level, l.Line)
		if len(text) > maxTextLen {
			maxTextLen = len(text)
		}
		lines = append(lines, line{text: text})
	}
	if maxTextLen == 0 {
		maxTextLen = 1
	}

	// Guard: a single very long line still has to fit the canvas budget.
	if maxTextLen > maxLineLen {
		maxTextLen = maxLineLen
	}

	imgW := marginX*2 + maxTextLen*charW
	imgH := marginY*2 + len(lines)*(charH+lineGap)
	if imgW*imgH > maxPixels {
		http.Error(w, "log range too large for PNG export; use CSV/JSON instead", http.StatusRequestEntityTooLarge)
		return
	}

	img := image.NewRGBA(image.Rect(0, 0, imgW, imgH))
	draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)

	black := color.RGBA{0, 0, 0, 255}
	y := marginY
	for _, ln := range lines {
		x := marginX
		for _, ch := range ln.text {
			bits, ok := font5x5[ch]
			if !ok {
				x += charW
				continue
			}
			for row := 0; row < 5; row++ {
				for col := 0; col < 5; col++ {
					if bits>>(uint(row)*5+uint(col))&1 != 0 {
						img.Set(x+col, y+row, black)
					}
				}
			}
			x += charW
		}
		y += charH + lineGap
	}

	_ = png.Encode(w, img)
}

// font5x5 is a minimal 5x5 bitmap font for common ASCII characters.
// Each uint32 encodes 5 rows (bits 0-4 of each byte group), each bit is a column.
var font5x5 = map[rune]uint32{
	' ':  0x00000,
	'!':  0x02828,
	'"':  0x0A000,
	'#':  0x0A1FA,
	'$':  0x081FA,
	'%':  0x110A2,
	'&':  0x0A1BA,
	'\'': 0x02000,
	'(':  0x04180,
	')':  0x08110,
	'*':  0x042A4,
	'+':  0x00284,
	',':  0x00280,
	'-':  0x00020,
	'.':  0x00060,
	'/':  0x10108,
	'0':  0x0A11A,
	'1':  0x02022,
	'2':  0x001FA,
	'3':  0x020FA,
	'4':  0x088FA,
	'5':  0x021FA,
	'6':  0x021BA,
	'7':  0x0001E,
	'8':  0x021BA,
	'9':  0x021FA,
	':':  0x00202,
	';':  0x00206,
	'<':  0x01024,
	'=':  0x00200,
	'>':  0x04081,
	'?':  0x0000A,
	'@':  0x0A1BA,
	'A':  0x0211A,
	'B':  0x0213A,
	'C':  0x04118,
	'D':  0x02118,
	'E':  0x021FE,
	'F':  0x0211E,
	'G':  0x041BA,
	'H':  0x0111A,
	'I':  0x021FE,
	'J':  0x0011C,
	'K':  0x01124,
	'L':  0x0011E,
	'M':  0x0911A,
	'N':  0x0911A,
	'O':  0x0A11A,
	'P':  0x0213A,
	'Q':  0x0A11A,
	'R':  0x0213A,
	'S':  0x020FA,
	'T':  0x000FE,
	'U':  0x0111A,
	'V':  0x0110A,
	'W':  0x0910A,
	'X':  0x09069,
	'Y':  0x09060,
	'Z':  0x010E1,
	'[':  0x04118,
	'\\': 0x10084,
	']':  0x08110,
	'^':  0x00500,
	'_':  0x0000E,
	'`':  0x00000,
	'a':  0x001FA,
	'b':  0x0019E,
	'c':  0x000BA,
	'd':  0x00AFA,
	'e':  0x000FA,
	'f':  0x001FE,
	'g':  0x00AF0,
	'h':  0x0019E,
	'i':  0x00022,
	'j':  0x00026,
	'k':  0x001A4,
	'l':  0x0001E,
	'm':  0x001DA,
	'n':  0x0019A,
	'o':  0x0009A,
	'p':  0x0013A,
	'q':  0x00AFA,
	'r':  0x00180,
	's':  0x000FA,
	't':  0x000FE,
	'u':  0x0019A,
	'v':  0x000A4,
	'w':  0x000AA,
	'x':  0x000A4,
	'y':  0x009A0,
	'z':  0x000E1,
	'{':  0x04148,
	'|':  0x00100,
	'}':  0x08140,
	'~':  0x00540,
}

// streamName maps a stream code to a display name.
func streamName(s string) string {
	if s == "combined" {
		return "combined"
	}
	if s == "e" {
		return "stderr"
	}
	return "stdout"
}

func itoa64(v int64) string { return strconv.FormatInt(v, 10) }

// sql runs one read-only ad-hoc statement over the stored tables. Validation
// and the row cap live in store.QuerySQL; a 5s deadline keeps a heavy scan
// sql runs a read-only ad-hoc SQL query over the stored tables. The users
// table (with password hashes) is off-limits even for admins via this endpoint.
func (s *Server) sql(w http.ResponseWriter, r *http.Request) {
	if s.sessions == nil {
		http.Error(w, "forbidden: admin authentication is not configured", http.StatusForbidden)
		return
	}
	if _, _, role, ok := s.sessions.Validate(requestToken(r)); !ok || role != auth.RoleAdmin {
		http.Error(w, "forbidden: admin required", http.StatusForbidden)
		return
	}
	query := r.URL.Query().Get("query")
	// Block any reference to the users table, which contains password hashes.
	if strings.Contains(strings.ToLower(query), "users") {
		fail(w, 400, errors.New("the users table is not accessible via /api/sql"))
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	res, err := s.st.QuerySQL(ctx, query, limit)
	if err != nil {
		if errors.Is(err, store.ErrInvalidQuery) {
			fail(w, 400, err)
		} else {
			fail(w, 500, err)
		}
		return
	}
	s.auditLog(r, "sql", "query", query[:min(200, len(query))], map[string]string{"limit": strconv.Itoa(limit)})
	writeJSON(w, res)
}

// auditLog appends an audit entry for a security-sensitive action. It never
// blocks the underlying action: a DB failure is logged and the request
// proceeds, because the audit trail must never take the UI offline.
func (s *Server) auditLog(r *http.Request, action, resource, target string, meta map[string]string) {
	if s.st == nil || s.sessions == nil {
		return
	}
	actor := "proxy"
	token := requestToken(r)
	if token != "" {
		if uid, name, _, ok := s.sessions.Validate(token); ok {
			actor = name
			if uid > 0 {
				actor = strconv.FormatInt(uid, 10)
			}
		}
	}
	metaJSON := "{}"
	if len(meta) > 0 {
		if b, err := json.Marshal(meta); err == nil {
			metaJSON = string(b)
		}
	}
	if err := s.st.InsertAuditLog(r.Context(), actor, action, resource, target, metaJSON); err != nil {
		s.log.Warn("audit: write failed", "action", action, "resource", resource, "err", err)
	}
}

// auditList returns audit log entries, newest first. Admin only.
// Query: ?actor=...&action=...&limit=...
func (s *Server) auditList(w http.ResponseWriter, r *http.Request) {
	if s.sessions == nil {
		http.Error(w, "forbidden: admin authentication is not configured", http.StatusForbidden)
		return
	}
	if _, _, role, ok := s.sessions.Validate(requestToken(r)); !ok || role != auth.RoleAdmin {
		http.Error(w, "forbidden: admin required", http.StatusForbidden)
		return
	}
	actor := r.URL.Query().Get("actor")
	action := r.URL.Query().Get("action")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	rows, err := s.st.ListAuditLog(ctx, actor, action, limit)
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"audit": rows})
}

// settings returns a sanitized view of the running configuration for the
// Settings page. Secrets (passwords, tokens, keys) are omitted; boolean
// "configured" flags indicate whether each secret channel is set.
// Admin only.
func (s *Server) settings(w http.ResponseWriter, r *http.Request) {
	if s.sessions == nil {
		http.Error(w, "forbidden: admin authentication is not configured", http.StatusForbidden)
		return
	}
	if _, _, role, ok := s.sessions.Validate(requestToken(r)); !ok || role != auth.RoleAdmin {
		http.Error(w, "forbidden: admin required", http.StatusForbidden)
		return
	}
	cfg := s.cfg
	type channel struct {
		URL     string `json:"url"`
		Configured bool `json:"configured"`
	}
	out := map[string]any{
		"server": map[string]any{
			"listen":      cfg.Listen,
			"db_path":     cfg.DBPath,
			"docker_host": cfg.DockerHost,
			"runtime":     cfg.Runtime,
		},
		"auth": map[string]any{
			"provider":       cfg.AuthProvider,
			"proxy_header":   cfg.ProxyUserHeader,
			"allow_no_auth":  cfg.AllowNoAuth,
			"auth_user":      cfg.AuthUser,
			"auth_pass_set":  cfg.AuthPass != "",
		},
		"storage": map[string]any{
			"max_db_mb":       cfg.MaxDBMB,
			"log_retention":   cfg.LogRetention.String(),
			"metrics_retention": cfg.MetricsRetention.String(),
			"snapshot_retention": cfg.SnapshotRetention.String(),
			"redact":           cfg.Redact,
			"initial_tail":     cfg.InitialTail,
			"max_line_bytes":   cfg.MaxLineBytes,
			"snapshot_kinds":   sortedSnapshotKinds(cfg.SnapshotKinds),
		},
		"collection": map[string]any{
			"stats_interval":  cfg.StatsInterval.String(),
			"access_log":      cfg.AccessLog,
			"anon_ips":        cfg.AnonIPS,
			"geoip_db":        cfg.GeoIPDB,
			"include":         includeExcludeStr(cfg.Include),
			"exclude":         includeExcludeStr(cfg.Exclude),
		},
		"alerts": map[string]any{
			"alerts_file":     cfg.AlertsFile,
			"alerts_interval": cfg.AlertsInterval.String(),
			"webhook":         channel{cfg.AlertWebhookURL, cfg.AlertWebhookURL != ""},
			"telegram":        map[string]any{"configured": cfg.AlertTelegramTok != "" && cfg.AlertTelegramChat != ""},
			"slack":           channel{cfg.AlertSlackURL, cfg.AlertSlackURL != ""},
			"discord":         channel{cfg.AlertDiscordURL, cfg.AlertDiscordURL != ""},
			"ntfy":            channel{cfg.AlertNtfyURL, cfg.AlertNtfyURL != ""},
			"smtp_host":       cfg.SMTPHost,
			"update_check":    cfg.UpdateCheck,
		},
		"agent": map[string]any{
			"agent_host_id":   cfg.AgentHostID,
			"agent_hub":       cfg.AgentHub,
			"agent_hub_listen": cfg.AgentHubListen,
			"docker_filter":   cfg.DockerFilter,
			"otlp_listen":     cfg.OTELListen,
			"otlp_path":       cfg.OTELPath,
			"pipelines_file":  cfg.PipelinesFile,
			"archive_bucket":  cfg.ArchiveBucket,
			"archive_prefix":  cfg.ArchivePrefix,
			"retention_hot_days": cfg.RetentionHotDays,
		},
	}
	writeJSON(w, out)
}

// sortedSnapshotKinds returns the enabled snapshot kinds as a sorted slice.
func sortedSnapshotKinds(kinds map[string]bool) []string {
	var out []string
	for k, v := range kinds {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// includeExcludeStr returns the include/exclude regex pattern or "" if unset.
func includeExcludeStr(re *regexp.Regexp) string {
	if re == nil {
		return ""
	}
	return re.String()
}

// redactTest is an admin-only redaction audit endpoint. It feeds sample
// lines through logproc.Redact and reports which secret shapes (if any)
// still appear in the output. POST body: {"lines": ["..."]}. When no lines
// are given, built-in test cases covering every secret shape are used.
func (s *Server) redactTest(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Lines []string `json:"lines"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	lines := body.Lines
	if len(lines) == 0 {
		lines = defaultRedactTestLines()
	}
	results := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		redacted := logproc.Redact(line)
		leaked := logproc.LeakedShapes(line)
		results = append(results, map[string]any{
			"line":     line,
			"redacted": redacted,
			"leaked":   leaked,
			"safe":     len(leaked) == 0,
		})
	}
	writeJSON(w, map[string]any{"results": results})
}

// defaultRedactTestLines returns one line per secret shape the redactor is
// designed to mask, so the audit endpoint can verify each shape even when
// the caller supplies no custom lines.
func defaultRedactTestLines() []string {
	return []string{
		`login ok token=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abcdefghijk123`,
		`connecting {"password":"s3cr3tPassw0rd","user":"bob"}`,
		`aws key AKIAABCDEFGHIJKLMNOP in use`,
		`Authorization: Bearer sup3rtokenvalue123`,
		`dial postgres://app:hunter2hunter2@db:5432/app`,
		`-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA...\n-----END RSA PRIVATE KEY-----`,
		`GET /health 200 12ms`,
		`user=bob action=login`,
	}
}

// normalizeSchema runs the PRD S6 row normalization: it removes the
// denormalized `container`/`app` columns from the logs table (and equivalent
// columns from metrics, access, and snapshots) so each log row no longer
// repeats the container name and app string. It is opt-in: it refuses to run
// unless CAPSCOPE_ENABLE_NORMALIZE=1 is set. Admin-only.
//
// POST /api/admin/normalize-schema
func (s *Server) normalizeSchema(w http.ResponseWriter, r *http.Request) {
	if err := s.st.NormalizeSchema(r.Context()); err != nil {
		if errors.Is(err, store.ErrInvalidQuery) {
			fail(w, 400, err)
		} else {
			fail(w, 500, err)
		}
		return
	}
	writeJSON(w, map[string]any{"normalized": true})
}
func (s *Server) accessExport(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	if apps, restricted := s.viewerScope(r); restricted && !appInScope(v.Get("app"), apps) {
		http.Error(w, "forbidden: choose an assigned application", http.StatusForbidden)
		return
	}
	rng := 24 * time.Hour
	if d, err := config.ParseDuration(v.Get("range")); err == nil && d > 0 {
		rng = d
	}
	limit, _ := strconv.ParseInt(v.Get("limit"), 10, 64)
	csvHeader(w, "capscope-access.csv")
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"ts", "ts_ms", "container", "app", "ip", "country", "method", "path", "status", "bytes", "referer", "user_agent"})
	// Streamed page by page: the previous single query held up to 100000
	// rows in memory for the whole export.
	err := s.st.EachAccessRowFiltered(r.Context(), v.Get("app"), v.Get("status"),
		time.Now().Add(-rng).UnixMilli(), 0, limit, func(batch []store.AccessRow) error {
			for _, x := range batch {
				if err := cw.Write([]string{
					time.UnixMilli(x.TS).UTC().Format(time.RFC3339), itoa64(x.TS),
					x.Container, x.App, x.IP, x.Country, x.Method, x.Path, strconv.Itoa(x.Status),
					itoa64(x.Bytes), x.Referer, x.UA,
				}); err != nil {
					return err
				}
			}
			return nil
		})
	if err != nil {
		// Headers are already on the wire, so the status cannot change; the
		// client just sees a shorter file. Record why.
		s.log.Warn("access export aborted", "err", err)
		return
	}
	cw.Flush()
}

func (s *Server) logStream(w http.ResponseWriter, r *http.Request) {
	q, err := parseLogQuery(r)
	if err != nil {
		fail(w, 400, err)
		return
	}
	if apps, restricted := s.viewerScope(r); restricted {
		q.AllowedApps = apps
	}
	// Gapless live tail: when the browser's EventSource reconnects it sends
	// Last-Event-ID with the id of the last row it rendered. Filtering hub
	// delivery to id > that value means the reconnect replays no duplicates
	// and misses nothing the subscriber already saw.
	if q.AfterID == 0 {
		if lid := strings.TrimSpace(r.Header.Get("Last-Event-ID")); lid != "" {
			if n, err := strconv.ParseInt(lid, 10, 64); err == nil {
				q.AfterID = n
			}
		}
	}
	_, ok := w.(http.Flusher)
	if !ok {
		fail(w, 500, fmt.Errorf("streaming unsupported"))
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // keep nginx (CapRover) from buffering the stream
	sub, ok := s.hub.Subscribe(q)
	if !ok {
		// Reject rather than accept a stream we will silently degrade:
		// every subscriber owns a row buffer plus this goroutine.
		fail(w, 503, fmt.Errorf("too many live log streams"))
		return
	}
	defer s.hub.Unsubscribe(sub)
	// A client that stops reading (closed laptop, wedged tab, full TCP
	// window) would otherwise block in Fprintf forever, pinning this
	// goroutine and the subscriber's row buffer for the life of the process.
	// The deadline turns that blocked write into an error we return on.
	rc := http.NewResponseController(w)
	writeDeadline := func() { _ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout)) }
	writeDeadline()
	fmt.Fprint(w, ": connected\n\n")
	if err := rc.Flush(); err != nil {
		return
	}
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	var lastDropped int64
	for {
		select {
		case <-r.Context().Done():
			return
		case row := <-sub.C:
			b, _ := json.Marshal(row)
			// id: gives the browser its resume cursor — EventSource echoes it
			// back as Last-Event-ID on the next (auto)reconnect.
			writeDeadline()
			if _, err := fmt.Fprintf(w, "id: %d\n", row.ID); err != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		case <-ping.C:
			writeDeadline()
			var err error
			if d := sub.Dropped.Load(); d != lastDropped {
				lastDropped = d
				_, err = fmt.Fprintf(w, "event: dropped\ndata: %d\n\n", d)
			} else {
				_, err = fmt.Fprint(w, ": ping\n\n")
			}
			if err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		}
	}
}

func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	if apps, restricted := s.viewerScope(r); restricted && !appInScope(v.Get("app"), apps) {
		http.Error(w, "forbidden: choose an assigned application", http.StatusForbidden)
		return
	}
	rng := time.Hour
	if d, err := config.ParseDuration(v.Get("range")); err == nil && d > 0 {
		rng = d
	}
	bucket := rng.Milliseconds() / 300
	if bucket < 5000 {
		bucket = 5000
	}
	since := time.Now().Add(-rng).UnixMilli()
	pts, err := s.st.QueryMetrics(r.Context(), v.Get("app"), v.Get("container"), v.Get("host"), since, 0, bucket)
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"bucket_ms": bucket, "points": pts})
}

// metricsPromQL serves PromQL-compatible metric queries (Phase 6).
// Accepts a simple subset: <metric_name>{app="..."} [range] or raw range vectors.
// Returns data in the same bucketed format as /api/metrics for UI consumption.
func (s *Server) metricsPromQL(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	if apps, restricted := s.viewerScope(r); restricted && !appInScope(v.Get("app"), apps) {
		http.Error(w, "forbidden: choose an assigned application", http.StatusForbidden)
		return
	}
	query := v.Get("query")
	if query == "" {
		fail(w, 400, errors.New("query parameter required"))
		return
	}
	rng := time.Hour
	if d, err := config.ParseDuration(v.Get("range")); err == nil && d > 0 {
		rng = d
	}
	since := time.Now().Add(-rng).UnixMilli()
	// Strip PromQL label matchers for now; the underlying store query uses app filter.
	app := v.Get("app")
	if app == "" {
		// Try to extract app="..." from the query string.
		if start := strings.Index(query, `app="`); start >= 0 {
			start += 5
			end := strings.IndexByte(query[start:], '"')
			if end >= 0 {
				app = query[start : start+end]
			}
		}
	}
	bucket := int64(10000)
	pts, err := s.st.QueryMetrics(r.Context(), app, "", "", since, 0, bucket)
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"query": query, "bucket_ms": bucket, "points": pts})
}

// traces serves the trace query API (Phase 3).
//
//	GET /api/traces?trace_id=…   → full trace with span tree
//	GET /api/traces?service=…    → trace list (Dapper-style)
//	GET /api/traces?error=true   → only traces with error spans
//	GET /api/traces?min_duration=… → traces slower than N ms
func (s *Server) traces(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	traceID := v.Get("trace_id")
	service := v.Get("service")
	if service == "" {
		service = v.Get("app")
	}
	if (traceID == "" || service != "") && !s.requireScopedApp(w, r, service) {
		return
	}
	minDur := v.Get("min_duration")
	showErr := v.Get("error") == "true"

	if traceID != "" {
		spans, err := s.visibleTrace(r, traceID)
		if err != nil {
			fail(w, 500, err)
			return
		}
		// Build a tree: root spans have no parent or parent not in this set.
		spanMap := map[string]*store.Span{}
		for i := range spans {
			spanMap[spans[i].SpanID] = &spans[i]
		}
		var roots []*store.Span
		for i := range spans {
			sp := &spans[i]
			if sp.ParentSpanID == "" || spanMap[sp.ParentSpanID] == nil {
				roots = append(roots, sp)
			}
		}
		writeJSON(w, map[string]any{"trace_id": traceID, "spans": spans, "roots": roots})
		return
	}

	// Trace list: query by service with optional filters.
	spans, err := s.st.QuerySpansByService(r.Context(), service, 100)
	if err != nil {
		fail(w, 500, err)
		return
	}
	// Group by trace_id for the list view.
	type traceEntry struct {
		TraceID   string    `json:"trace_id"`
		Service   string    `json:"service"`
		Name      string    `json:"name"`
		StartTs   int64     `json:"start_ts"`
		Duration  int64     `json:"duration_ms"`
		Status    string    `json:"status"`
		SpanCount int       `json:"span_count"`
		Error     bool      `json:"error"`
	}
	byTrace := map[string]*traceEntry{}
	for _, sp := range spans {
		entry, ok := byTrace[sp.TraceID]
		if !ok {
			entry = &traceEntry{
				TraceID:   sp.TraceID,
				Service:   sp.Service,
				Name:      sp.Name,
				StartTs:   sp.StartTs,
				Duration:  sp.SpanDurationMs(),
				Status:    sp.Status,
				SpanCount: 1,
				Error:     sp.Status == "error",
			}
			byTrace[sp.TraceID] = entry
		} else {
			if sp.StartTs < entry.StartTs {
				entry.StartTs = sp.StartTs
			}
			if d := sp.SpanDurationMs(); d > entry.Duration {
				entry.Duration = d
			}
			if sp.Status == "error" {
				entry.Error = true
			}
			entry.SpanCount++
		}
	}
	var minDurMs int64
	if minDur != "" {
		fmt.Sscanf(minDur, "%d", &minDurMs)
	}
	var out []*traceEntry
	for _, e := range byTrace {
		if minDurMs > 0 && e.Duration < minDurMs {
			continue
		}
		if showErr && !e.Error {
			continue
		}
		out = append(out, e)
	}
	writeJSON(w, map[string]any{"traces": out})
}

// traceByID returns a single trace by trace ID (Phase 3).
func (s *Server) traceByID(w http.ResponseWriter, r *http.Request) {
	traceID := r.PathValue("trace_id")
	if traceID == "" {
		fail(w, 400, errors.New("trace_id required"))
		return
	}
	spans, err := s.visibleTrace(r, traceID)
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"trace_id": traceID, "spans": spans})
}

// incidentsList returns incidents, optionally filtered by state and app.
// Viewers are restricted to their assigned apps (Phase 5).
func (s *Server) incidentsList(w http.ResponseWriter, r *http.Request) {
	if s.incid == nil {
		http.Error(w, "incident management not enabled", http.StatusNotImplemented)
		return
	}
	v := r.URL.Query()
	state := v.Get("state")
	app := v.Get("app")
	limit := 100
	if n, err := strconv.Atoi(v.Get("limit")); err == nil && n > 0 && n <= 500 {
		limit = n
	}
	if apps, restricted := s.viewerScope(r); restricted {
		if app == "" || !appInScope(app, apps) {
			http.Error(w, "forbidden: choose an assigned application", http.StatusForbidden)
			return
		}
	}
	incidents, err := s.incid.ListIncidents(r.Context(), state, app, limit)
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"incidents": incidents})
}

// incidentGet returns a single incident by ID (Phase 5).
func (s *Server) incidentGet(w http.ResponseWriter, r *http.Request) {
	if s.incid == nil {
		http.Error(w, "incident management not enabled", http.StatusNotImplemented)
		return
	}
	id, err := parseID(r)
	if err != nil {
		fail(w, 400, err)
		return
	}
	inc, err := s.incid.GetIncident(r.Context(), id)
	if err != nil {
		fail(w, 404, err)
		return
	}
	if apps, restricted := s.viewerScope(r); restricted && !appInScope(inc.App, apps) {
		http.Error(w, "forbidden: application is not assigned to this user", http.StatusForbidden)
		return
	}
	writeJSON(w, inc)
}

// incidentSetState changes an incident's state (open/ack/resolved). Admin only.
func (s *Server) incidentSetState(w http.ResponseWriter, r *http.Request) {
	if s.incid == nil {
		http.Error(w, "incident management not enabled", http.StatusNotImplemented)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id, err := parseID(r)
	if err != nil {
		fail(w, 400, err)
		return
	}
	var req struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, 400, err)
		return
	}
	switch req.State {
	case incidents.StateOpen, incidents.StateAck, incidents.StateResolved:
	default:
		fail(w, 400, errors.New("state must be open, ack, or resolved"))
		return
	}
	if err := s.incid.UpdateIncidentState(r.Context(), id, req.State); err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"id": id, "state": req.State})
	s.auditLog(r, "incident", "state", strconv.FormatInt(id, 10), map[string]string{"state": req.State})
}

func (s *Server) snapshots(w http.ResponseWriter, r *http.Request) {
	app := r.URL.Query().Get("app")
	if apps, restricted := s.viewerScope(r); restricted && !appInScope(app, apps) {
		http.Error(w, "forbidden: choose an assigned application", http.StatusForbidden)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := s.st.ListSnapshots(r.Context(), app, r.URL.Query().Get("host"), limit)
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"snapshots": list})
}

func (s *Server) snapshot(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		fail(w, 400, err)
		return
	}
	sn, err := s.snapshotEnriched(r.Context(), id)
	if err != nil {
		fail(w, 404, err)
		return
	}
	if !s.requireScopedApp(w, r, sn.App) {
		return
	}
	writeJSON(w, struct {
		store.Snapshot
		Explanation diagnosis.Report `json:"explanation"`
	}{sn, diagnosis.Analyze(sn)})
}

// snapshotEnriched loads a snapshot and attaches the newest deploy before the
// crash (V9), so both the JSON view and the markdown export answer
// "did a deploy just before this crash?". The lookup is best effort.
func (s *Server) snapshotEnriched(ctx context.Context, id int64) (store.Snapshot, error) {
	sn, err := s.st.GetSnapshot(ctx, id)
	if err != nil {
		return sn, err
	}
	if d, derr := s.st.DeployBefore(ctx, sn.App, sn.TS); derr == nil && d.ID != 0 {
		sn.Deploy = &d
	}
	return sn, nil
}

func (s *Server) snapshotExport(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		fail(w, 400, err)
		return
	}
	sn, err := s.snapshotEnriched(r.Context(), id)
	if err != nil {
		fail(w, 404, err)
		return
	}
	if !s.requireScopedApp(w, r, sn.App) {
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="crash-%s-%d.md"`, sn.App, sn.ID))
	fmt.Fprint(w, SnapshotMarkdown(sn))
}

// SnapshotMarkdown renders a snapshot as an incident-handoff document.
func SnapshotMarkdown(sn store.Snapshot) string {
	var b strings.Builder
	t := time.UnixMilli(sn.TS).UTC().Format(time.RFC3339)
	fmt.Fprintf(&b, "# Crash report: %s\n\n", sn.App)
	fmt.Fprintf(&b, "- Time: %s\n- Kind: %s\n- Container: %s\n- Image: %s\n- Exit code: %d\n- OOM killed: %v\n- Restart count: %d\n- Uptime before death: %ds\n",
		t, sn.Kind, sn.Container, sn.Image, sn.ExitCode, sn.OOMKilled, sn.RestartCount, sn.UptimeSec)
	if sn.RestartsWindow >= 2 {
		fmt.Fprintf(&b, "- Deaths in restart window: %d\n", sn.RestartsWindow)
	}
	if sn.MemLimit > 0 {
		fmt.Fprintf(&b, "- Memory limit: %d bytes\n", sn.MemLimit)
	}
	if sn.Error != "" {
		fmt.Fprintf(&b, "- Docker error: %s\n", sn.Error)
	}
	if sn.Deploy != nil {
		gap := sn.TS - sn.Deploy.TS
		fmt.Fprintf(&b, "- Last deploy: %s at %s (%dm before crash)\n", sn.Deploy.Version, time.UnixMilli(sn.Deploy.TS).UTC().Format(time.RFC3339), gap/60000)
	}
	report := diagnosis.Analyze(sn)
	fmt.Fprintf(&b, "\n## Assessment (%s)\n\n%s\n\n", report.Confidence, report.Conclusion)
	for _, fact := range report.Evidence {
		fmt.Fprintf(&b, "- **%s** — %s\n", fact.Source, fact.Detail)
	}
	b.WriteString("\n## Next checks\n\n")
	for _, check := range report.Checks {
		fmt.Fprintf(&b, "- **%s** — %s\n", check.Action, check.Detail)
	}
	fmt.Fprintf(&b, "\n## Captured summary\n\n%s\n", sn.Summary)
	if len(sn.Metrics) > 0 {
		fmt.Fprintf(&b, "\n## Resource trend (last %d samples)\n\n| time (UTC) | cpu %% | memory MiB |\n|---|---|---|\n", len(sn.Metrics))
		for _, m := range sn.Metrics {
			fmt.Fprintf(&b, "| %s | %.1f | %.1f |\n", time.UnixMilli(m.TS).UTC().Format("15:04:05"), m.CPU, float64(m.Mem)/1048576)
		}
	}
	fmt.Fprintf(&b, "\n## Last %d log lines\n\n```\n", len(sn.Logs))
	for _, l := range sn.Logs {
		st := "out"
		if l.Stream == "e" {
			st = "err"
		} else if l.Stream == "combined" {
			st = "combined"
		}
		fmt.Fprintf(&b, "%s %s %s\n", time.UnixMilli(l.TSMs).UTC().Format("15:04:05.000"), st, l.Line)
	}
	b.WriteString("```\n")
	return b.String()
}

// SnapshotBundle renders a self-contained HTML incident bundle for air-gapped
// / sneakernet transfer. It embeds all CSS/JS inline so the file can be opened
// offline without any external dependencies.
// GET /api/snapshots/{id}/bundle
func (s *Server) snapshotBundle(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		fail(w, 400, err)
		return
	}
	sn, err := s.snapshotEnriched(r.Context(), id)
	if err != nil {
		fail(w, 404, err)
		return
	}
	if !s.requireScopedApp(w, r, sn.App) {
		return
	}

	html := buildBundleHTML(sn)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="capscope-incident-%d.html"`, sn.ID))
	fmt.Fprint(w, html)
}

// buildBundleHTML creates a self-contained HTML incident report with embedded
// CSS and minimal JS for offline viewing.
func buildBundleHTML(sn store.Snapshot) string {
	var b strings.Builder
	t := time.UnixMilli(sn.TS).UTC().Format(time.RFC3339)

	idStr := strconv.FormatInt(sn.ID, 10)
	exitCodeStr := strconv.Itoa(sn.ExitCode)
	b.WriteString(fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>CapScope Incident</title>
<style>
body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;line-height:1.6;color:#333;max-width:1200px;margin:0 auto;padding:20px}
h1{font-size:24px;border-bottom:2px solid #eee;padding-bottom:10px}
h2{font-size:18px;margin-top:24px;border-bottom:1px solid #eee;padding-bottom:5px}
.kv{display:flex;flex-wrap:wrap;gap:16px;margin-bottom:20px}
.kv b{min-width:160px;color:#666}
.pre{background:#f6f8fa;border:1px solid #e1e4e8;border-radius:6px;padding:16px;font-family:monospace;font-size:12px;overflow:auto;white-space:pre-wrap}
.chart{margin:20px 0;border:1px solid #e1e4e8;border-radius:6px;padding:16px}
.badge{display:inline-block;padding:4px 8px;border-radius:4px;font-size:12px;font-weight:600}
.badge.oom{background:#fdecea;color:#c53030}
.badge.crash{background:#fdf3d7;color:#b7791f}
.badge.clean_exit{background:#e6fffa;color:#2f855a}
.badge.killed{background:#faf5ff;color:#6b46c1}
.mono{font-family:monospace;font-size:11px}
.small{font-size:12px;color:#666}
</style>
</head>
<body>
<h1>CapScope Incident #%s</h1>
<p class="small">App: <b>%s</b> | Container: <b>%s</b> | Image: <b>%s</b></p>
<p class="small">Time: <b>%s</b> | Kind: <span class="badge %s">%s</b> | Exit code: <b>%s</b></p>
<p class="small">Git commit: <span class="mono">%s</span></p>

<h2>Summary</h2>
<p class="pre">%s</p>

<h2>Last %s log lines</h2>
<pre class="pre">%s</pre>

<h2>Resource trend (last %s samples)</h2>
<div class="chart">
<table>
<thead><tr><th>Time (UTC)</th><th>CPU %%</th><th>Memory MiB</th></tr></thead>
<tbody>%s</tbody>
</table>
</div>

<h2>Evidence</h2>
<p class="small">This file is a self-contained snapshot of the crash at the time of export. It can be opened offline and shared via email, USB, or any file transfer mechanism.</p>
<p class="small">Database ID: <span class="mono">%s</span> | Generated: <span class="mono">%s</span> UTC</p>
</body>
</html>`, idStr, sn.App, sn.Container, sn.Image, t,
		strings.ToLower(sn.Kind), strings.Title(strings.ToLower(sn.Kind)), exitCodeStr,
		sn.GitCommit,
		sn.Summary, strconv.Itoa(len(sn.Logs)), escapeHTML(strings.Join(logLines(sn.Logs), "\n")),
		strconv.Itoa(len(sn.Metrics)), metricsTable(sn.Metrics),
		idStr, time.Now().UTC().Format(time.RFC3339)))
	return b.String()
}

// escapeHTML escapes HTML special characters.
func escapeHTML(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(s, "&", "&amp;"), "<", "&lt;"), ">", "&gt;")
}

// logLines returns log lines as formatted strings.
func logLines(logs []store.LogRow) []string {
	lines := make([]string, 0, len(logs))
	for _, l := range logs {
		st := "out"
		if l.Stream == "e" {
			st = "err"
		} else if l.Stream == "combined" {
			st = "combined"
		}
		lines = append(lines, fmt.Sprintf("%s %s %s",
			time.UnixMilli(l.TSMs).UTC().Format("15:04:05.000"), st, l.Line))
	}
	return lines
}

// metricsTable returns HTML table rows for metric samples.
func metricsTable(mets []store.MetricPoint) string {
	var b strings.Builder
	for _, m := range mets {
		fmt.Fprintf(&b, "<tr><td>%s</td><td>%.1f</td><td>%.1f</td></tr>\n",
			time.UnixMilli(m.TS).UTC().Format("15:04:05"), m.CPU, float64(m.Mem)/1048576)
	}
	return b.String()
}

// --- DockNest parity API handlers ---

// updateCheckHandler returns the latest update check result (P3.3).
func (s *Server) updateCheckHandler(w http.ResponseWriter, r *http.Request) {
	if s.updateCheck == nil {
		writeJSON(w, map[string]any{"update_available": false, "reason": "update check not configured"})
		return
	}
	result := s.updateCheck.LastResult()
	if result == nil {
		// Run a check on demand.
		result = s.updateCheck.Check(r.Context())
	}
	writeJSON(w, result)
}

// hardeningScanHandler returns hardening reports for all containers (P3.2).
func (s *Server) hardeningScanHandler(w http.ResponseWriter, r *http.Request) {
	if s.hardeningScan == nil {
		http.Error(w, "hardening scanner not configured", http.StatusServiceUnavailable)
		return
	}
	reports, err := s.hardeningScan.ScanAll(r.Context())
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"reports": reports})
}

// cleanupPreviewHandler returns reclaimable Docker resources (P3.1).
func (s *Server) cleanupPreviewHandler(w http.ResponseWriter, r *http.Request) {
	if s.cleanupScan == nil {
		http.Error(w, "cleanup scanner not configured", http.StatusServiceUnavailable)
		return
	}
	preview, err := s.cleanupScan.Preview(r.Context())
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, preview)
}

// appBackupListHandler lists all app backups (P0.4).
func (s *Server) appBackupListHandler(w http.ResponseWriter, r *http.Request) {
	if s.appBackup == nil {
		http.Error(w, "app backup not configured", http.StatusServiceUnavailable)
		return
	}
	backups := s.appBackup.ListBackups()
	writeJSON(w, map[string]any{"backups": backups})
}

// appBackupRunHandler runs a backup for a specific app (P0.4).
func (s *Server) appBackupRunHandler(w http.ResponseWriter, r *http.Request) {
	if s.appBackup == nil {
		http.Error(w, "app backup not configured", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		App string `json:"app"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fail(w, 400, err)
		return
	}
	if body.App == "" {
		fail(w, 400, errors.New("app name is required"))
		return
	}
	b, err := s.appBackup.BackupApp(r.Context(), body.App)
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"backup": b})
}

// reportsCreateHandler creates a problem report and returns a pre-filled
// GitHub issue URL (P3.4).
func (s *Server) reportsCreateHandler(w http.ResponseWriter, r *http.Request) {
	var body reports.ProblemReport
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fail(w, 400, err)
		return
	}
	if err := body.Validate(); err != nil {
		fail(w, 400, err)
		return
	}
	url := body.GitHubURL("hacrex/CapScope")
	writeJSON(w, map[string]any{
		"url":  url,
		"body": body.String(),
	})
}

// safeEditApplyHandler applies a safe edit to a container (P2.1).
func (s *Server) safeEditApplyHandler(w http.ResponseWriter, r *http.Request) {
	if s.safeEdit == nil {
		http.Error(w, "safe edit not configured", http.StatusServiceUnavailable)
		return
	}
	var body safeedit.Change
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fail(w, 400, err)
		return
	}
	if body.ContainerID == "" {
		fail(w, 400, errors.New("container_id is required"))
		return
	}
	result, err := s.safeEdit.Apply(r.Context(), body)
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"result": result})
}
