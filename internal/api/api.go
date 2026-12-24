// Package api implements the HTTP API: deny-by-default router, roles,
// sessions, topology, SSE streams, admin tools and settings.
package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"svcmap/internal/auth"
	"svcmap/internal/checker"
	"svcmap/internal/config"
	"svcmap/internal/discovery"
	"svcmap/internal/hub"
	"svcmap/internal/store"
	"svcmap/internal/web"
)

// Role is the minimum role for a route.
type Role int

const (
	RoleNone Role = iota // registration with RoleNone is a startup error
	RolePublic
	RoleAdmin
)

const (
	cookieName    = "svcmap_sess"
	sseMaxClients = 200
)

// App owns the HTTP handler and shared state.
type App struct {
	cfgFn     func() *config.Config
	st        *store.Store
	database  *sql.DB
	sessions  *auth.Sessions
	tokens    *auth.Tokens
	sched     *checker.Scheduler
	disc      *discovery.Manager
	pubHub    *hub.Hub
	adminHub  *hub.Hub
	clientHub *hub.Hub

	sessionLimiter *auth.Limiter // 5/min per IP
	probeLimiter   *auth.Limiter // 10/min per IP
	publicLimiter  *auth.Limiter // general public rate limit
	allowAnyTarget bool
	cookieSecure   bool // Secure flag on session cookie; disable for plain-HTTP debugging

	pubMu      sync.Mutex
	pubPayload []byte // pre-serialized public snapshot for SSE
}

// Params bundles construction dependencies.
type Params struct {
	CfgFn          func() *config.Config
	Store          *store.Store
	DB             *sql.DB
	Sessions       *auth.Sessions
	Tokens         *auth.Tokens
	Scheduler      *checker.Scheduler
	Discovery      *discovery.Manager
	AllowAnyTarget bool
	CookieSecure   bool
}

// New builds the app and registers every route with an explicit role.
func New(p Params) *App {
	a := &App{
		cfgFn:          p.CfgFn,
		st:             p.Store,
		database:       p.DB,
		sessions:       p.Sessions,
		tokens:         p.Tokens,
		sched:          p.Scheduler,
		disc:           p.Discovery,
		pubHub:         hub.New(sseMaxClients),
		adminHub:       hub.New(sseMaxClients),
		clientHub:      hub.New(sseMaxClients),
		sessionLimiter: auth.NewLimiter(5, time.Minute),
		probeLimiter:   auth.NewLimiter(10, time.Minute),
		publicLimiter:  auth.NewLimiter(120, time.Minute),
		allowAnyTarget: p.AllowAnyTarget,
		cookieSecure:   p.CookieSecure,
	}
	return a
}

// Handler returns the root http.Handler with all routes and security headers.
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()

	// Static: public for everyone; admin assets gated inside.
	mux.HandleFunc("/", a.handleStatic) // no Vary: random-path 404s must stay byte-identical to admin 404s

	a.route(mux, "GET /healthz", RolePublic, a.handleHealthz)
	a.route(mux, "GET /api/v1/topology", RolePublic, a.handleTopology)
	a.route(mux, "GET /api/v1/stream", RolePublic, a.handleStream)
	a.route(mux, "POST /api/v1/session", RolePublic, a.handleSessionCreate)
	a.route(mux, "DELETE /api/v1/session", RoleAdmin, a.handleSessionDelete)
	a.route(mux, "GET /api/v1/settings", RoleAdmin, a.handleSettingsGet)
	a.route(mux, "PATCH /api/v1/settings", RoleAdmin, a.handleSettingsPatch)
	a.route(mux, "PATCH /api/v1/nodes/{id}", RoleAdmin, a.handleNodePatch)
	a.route(mux, "POST /api/v1/tools/probe", RoleAdmin, a.handleProbe)
	a.route(mux, "GET /api/v1/export", RoleAdmin, a.handleExport)
	a.route(mux, "GET /api/v1/discovery", RoleAdmin, a.handleDiscoveryStatus)
	a.route(mux, "POST /api/v1/discovery/sync", RoleAdmin, a.handleDiscoverySync)
	a.route(mux, "POST /api/v1/repoll", RoleAdmin, a.handleRepoll)
	// Stage 7: client access tokens (issue/revoke via admin API).
	a.route(mux, "GET /api/v1/access-tokens", RoleAdmin, a.handleListTokens)
	a.route(mux, "POST /api/v1/access-tokens", RoleAdmin, a.handleIssueToken)
	a.route(mux, "DELETE /api/v1/access-tokens/{hash}", RoleAdmin, a.handleRevokeToken)
	// Client views: public role, token-authenticated inside the handlers.
	mux.HandleFunc("GET /c/{token}", a.handleClientTopology)
	mux.HandleFunc("GET /c/{token}/stream", a.handleClientStream)

	return securityHeaders(mux)
}

// route registers h with an explicit minimum role (deny-by-default:
// RoleNone is a startup error).
func (a *App) route(mux *http.ServeMux, pattern string, minRole Role, h http.HandlerFunc) {
	if minRole == RoleNone {
		panic("api: route " + pattern + " registered without an explicit role")
	}
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		admin := a.roleOf(r) == RoleAdmin
		if minRole == RoleAdmin && !admin {
			// Byte-identical to any unknown path.
			http.NotFound(w, r)
			return
		}
		if minRole == RolePublic && strings.HasPrefix(r.URL.Path, "/api/v1/") &&
			r.URL.Path != "/api/v1/session" && !a.publicLimiter.Allow(clientIP(r)) {
			http.Error(w, `{"error":"rate limited"}`, http.StatusTooManyRequests)
			return
		}
		if admin {
			w.Header().Set("Cache-Control", "private, no-store")
		} else {
			w.Header().Set("Vary", "Cookie")
		}
		h(w, r)
	})
}

func (a *App) roleOf(r *http.Request) Role {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return RolePublic
	}
	if a.sessions.Valid(c.Value) {
		return RoleAdmin
	}
	return RolePublic
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i > 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func (a *App) handleStatic(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/admin.js", "/admin.css":
		if a.roleOf(r) != RoleAdmin {
			http.NotFound(w, r)
			return
		}
	}
	web.StaticHandler().ServeHTTP(w, r)
}

func (a *App) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte("ok\n"))
}

// handleTopology serves the public slice to anonymous clients and the full
// slice to admins (same endpoint, two DTO structs).
func (a *App) handleTopology(w http.ResponseWriter, r *http.Request) {
	cfg := a.cfgFn()
	states := a.st.Snapshot()
	w.Header().Set("Content-Type", "application/json")
	if a.roleOf(r) == RoleAdmin {
		paused := a.pausedSet()
		hidden := a.hiddenSet()
		topo := buildAdminTopology(cfg, states, paused, hidden)
		topo.Nodes = append(topo.Nodes, a.discoveredAdminNodes(cfg)...)
		_ = json.NewEncoder(w).Encode(topo)
		return
	}
	_ = json.NewEncoder(w).Encode(buildPublicTopology(cfg, states))
}

// handleSessionCreate exchanges an admin token for a session cookie.
func (a *App) handleSessionCreate(w http.ResponseWriter, r *http.Request) {
	if !a.sessionLimiter.Allow(clientIP(r)) {
		http.Error(w, `{"error":"rate limited"}`, http.StatusTooManyRequests)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1024))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	if json.Unmarshal(body, &req) != nil || req.Token == "" || a.tokens == nil || !a.tokens.Matches(req.Token) {
		// Invalid token: 404, no error message, public view.
		http.NotFound(w, r)
		return
	}
	raw, expires, err := a.sessions.Create()
	if err != nil {
		slog.Error("session create", "err", err)
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    raw,
		HttpOnly: true,
		Secure:   a.cookieSecure,
		SameSite: http.SameSiteStrictMode,
		Path:     "/",
		Expires:  expires,
		MaxAge:   int(a.sessions.TTL().Seconds()),
	})
	w.WriteHeader(http.StatusNoContent)
}

// handleSessionDelete logs out and forcibly closes admin SSE streams.
func (a *App) handleSessionDelete(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		a.sessions.Delete(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    "",
		HttpOnly: true,
		Secure:   a.cookieSecure,
		SameSite: http.SameSiteStrictMode,
		Path:     "/",
		MaxAge:   -1,
	})
	a.adminHub.CloseAll()
	w.WriteHeader(http.StatusNoContent)
}

// handleSettingsGet returns merged global settings.
func (a *App) handleSettingsGet(w http.ResponseWriter, _ *http.Request) {
	s := a.effectiveSettings()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"default_interval": s.DefaultInterval.Duration.String(),
		"timeout":          s.Timeout.Duration.String(),
		"degraded_ms":      s.DegradedMS,
		"fail_threshold":   s.FailThreshold,
		"history_points":   s.HistoryPoints,
	})
}

// handleSettingsPatch persists global overrides in SQLite.
func (a *App) handleSettingsPatch(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
		return
	}
	var patch map[string]json.RawMessage
	if json.Unmarshal(body, &patch) != nil {
		http.Error(w, `{"error":"bad json"}`, http.StatusBadRequest)
		return
	}
	for key, raw := range patch {
		switch key {
		case "default_interval", "timeout":
			var s string
			if json.Unmarshal(raw, &s) != nil {
				http.Error(w, `{"error":`+strconv.Quote(key)+` must be a duration string}`, http.StatusBadRequest)
				return
			}
			if _, err := time.ParseDuration(s); err != nil || s == "" {
				http.Error(w, `{"error":"invalid duration for `+key+`"}`, http.StatusBadRequest)
				return
			}
			a.setSetting(key, s)
		case "degraded_ms", "fail_threshold", "history_points":
			var n int
			if json.Unmarshal(raw, &n) != nil || n < 0 {
				http.Error(w, `{"error":`+strconv.Quote(key)+` must be a non-negative integer}`, http.StatusBadRequest)
				return
			}
			if (key == "fail_threshold" || key == "history_points") && n < 1 {
				http.Error(w, `{"error":`+strconv.Quote(key)+` must be >= 1}`, http.StatusBadRequest)
				return
			}
			a.setSetting(key, strconv.Itoa(n))
		default:
			http.Error(w, `{"error":"unknown setting `+key+`"}`, http.StatusBadRequest)
			return
		}
	}
	a.handleSettingsGet(w, r)
}

// handleNodePatch adjusts a node: interval, pause, hide.
func (a *App) handleNodePatch(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
		return
	}
	var patch struct {
		Interval *string `json:"interval"`
		Pause    *bool   `json:"pause"`
		Hide     *bool   `json:"hide"`
	}
	if json.Unmarshal(body, &patch) != nil {
		http.Error(w, `{"error":"bad json"}`, http.StatusBadRequest)
		return
	}
	found := false
	for i := range a.cfgFn().Nodes {
		if a.cfgFn().Nodes[i].ID == id {
			found = true
			break
		}
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	if patch.Interval != nil {
		d, err := time.ParseDuration(*patch.Interval)
		if err != nil || d <= 0 {
			http.Error(w, `{"error":"invalid interval"}`, http.StatusBadRequest)
			return
		}
		a.setSetting("node."+id+".interval", d.String())
	}
	if patch.Pause != nil {
		if a.sched != nil {
			a.sched.SetPaused(id, *patch.Pause)
		}
		a.setSetting("node."+id+".pause", strconv.FormatBool(*patch.Pause))
	}
	if patch.Hide != nil {
		a.setSetting("node."+id+".hidden", strconv.FormatBool(*patch.Hide))
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleProbe runs a manual probe (never written to history) with SSRF
// protection and a 10/min rate limit.
func (a *App) handleProbe(w http.ResponseWriter, r *http.Request) {
	if !a.probeLimiter.Allow(clientIP(r)) {
		http.Error(w, `{"error":"rate limited"}`, http.StatusTooManyRequests)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
		return
	}
	var req struct {
		Target string `json:"target"`
		Type   string `json:"type"`
	}
	if json.Unmarshal(body, &req) != nil {
		http.Error(w, `{"error":"bad json"}`, http.StatusBadRequest)
		return
	}
	switch req.Type {
	case "http", "tcp", "icmp":
	default:
		http.Error(w, `{"error":"type must be http, tcp or icmp"}`, http.StatusBadRequest)
		return
	}
	if req.Target == "" {
		http.Error(w, `{"error":"target is required"}`, http.StatusBadRequest)
		return
	}
	if err := a.checkTargetAllowed(req.Target); err != nil {
		http.Error(w, `{"error":`+strconv.Quote(err.Error())+`}`, http.StatusForbidden)
		return
	}

	ep := &config.Endpoint{Check: config.Check{Type: req.Type}}
	switch req.Type {
	case "http":
		target := req.Target
		if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
			target = "http://" + target
		}
		ep.URL = target
	default:
		ep.Address = req.Target
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	res := checker.ProbeEndpoint(ctx, ep, 5*time.Second)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":         res.OK,
		"latency_ms": res.Latency.Milliseconds(),
	})
}

// handleExport dumps the current config as YAML.
func (a *App) handleExport(w http.ResponseWriter, _ *http.Request) {
	out, err := yamlMarshal(a.cfgFn())
	if err != nil {
		slog.Error("export", "err", err)
		http.Error(w, `{"error":"export failed"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	_, _ = w.Write(out)
}

// checkTargetAllowed implements SSRF protection: only RFC1918 addresses and
// domains present in the config are allowed (unless allow_any_target).
func (a *App) checkTargetAllowed(target string) error {
	if a.allowAnyTarget {
		return nil
	}
	host := target
	if u, err := url.Parse(target); err == nil && u.Host != "" {
		host = u.Hostname()
	} else if h, _, err := net.SplitHostPort(target); err == nil {
		host = h
	}
	if ip := net.ParseIP(host); ip != nil {
		if !isRFC1918(ip) {
			return errors.New("target is outside allowed ranges (RFC1918 only)")
		}
		return nil
	}
	// Configured domains: any host suffix match.
	cfg := a.cfgFn()
	domainOK := func(h string) bool {
		h = strings.ToLower(strings.TrimSuffix(h, "."))
		for i := range cfg.Nodes {
			for _, ep := range []*config.Endpoint{cfg.Nodes[i].External, cfg.Nodes[i].Internal} {
				if ep == nil {
					continue
				}
				for _, raw := range []string{ep.URL, ep.Address} {
					if raw == "" {
						continue
					}
					if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
						if strings.HasSuffix(h, "."+strings.ToLower(u.Hostname())) || h == strings.ToLower(u.Hostname()) {
							return true
						}
					}
				}
			}
		}
		return false
	}
	if domainOK(host) {
		return nil
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return errors.New("target host does not resolve")
	}
	for _, ip := range ips {
		if !isRFC1918(ip) {
			return errors.New("target is outside allowed ranges (RFC1918 only)")
		}
	}
	return nil
}

func isRFC1918(ip net.IP) bool {
	return ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast()
}

// effectiveSettings merges SQLite overrides onto the YAML settings.
func (a *App) effectiveSettings() config.Settings {
	s := a.cfgFn().Settings
	if v, ok := a.getSetting("default_interval"); ok {
		if d, err := time.ParseDuration(v); err == nil {
			s.DefaultInterval = config.Duration{Duration: d}
		}
	}
	if v, ok := a.getSetting("timeout"); ok {
		if d, err := time.ParseDuration(v); err == nil {
			s.Timeout = config.Duration{Duration: d}
		}
	}
	if v, ok := a.getSetting("degraded_ms"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			s.DegradedMS = n
		}
	}
	if v, ok := a.getSetting("fail_threshold"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			s.FailThreshold = n
		}
	}
	if v, ok := a.getSetting("history_points"); ok {
		if n, err := strconv.Atoi(v); err == nil {
			s.HistoryPoints = n
		}
	}
	return s
}

func (a *App) getSetting(key string) (string, bool) {
	var v string
	err := a.database.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if err != nil {
		return "", false
	}
	return v, true
}

func (a *App) setSetting(key, value string) {
	_, err := a.database.Exec(
		`INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value)
	if err != nil {
		slog.Error("set setting", "key", key, "err", err)
	}
}

func (a *App) pausedSet() map[string]bool {
	out := map[string]bool{}
	for i := range a.cfgFn().Nodes {
		id := a.cfgFn().Nodes[i].ID
		if v, ok := a.getSetting("node." + id + ".pause"); ok && v == "true" {
			out[id] = true
		}
		if a.sched != nil && a.sched.IsPaused(id) {
			out[id] = true
		}
	}
	return out
}

func (a *App) hiddenSet() map[string]bool {
	out := map[string]bool{}
	for i := range a.cfgFn().Nodes {
		id := a.cfgFn().Nodes[i].ID
		if v, ok := a.getSetting("node." + id + ".hidden"); ok && v == "true" {
			out[id] = true
		}
	}
	return out
}

// PublicSnapshot returns the pre-serialized public topology payload.
func (a *App) PublicSnapshot() []byte {
	a.pubMu.Lock()
	defer a.pubMu.Unlock()
	return a.pubPayload
}

// SetPublicSnapshot stores the pre-serialized public snapshot.
func (a *App) SetPublicSnapshot(b []byte) {
	a.pubMu.Lock()
	a.pubPayload = b
	a.pubMu.Unlock()
}

// PublicHubs exposes the hubs (used by tests).
func (a *App) PublicHubs() (*hub.Hub, *hub.Hub) { return a.pubHub, a.adminHub }
