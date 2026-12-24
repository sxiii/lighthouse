// Package web wires the HTTP server and embedded static assets.
package web

import (
	"embed"
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"svcmap/internal/config"
)

//go:embed static
var staticFS embed.FS

// Server owns the HTTP mux and the config store.
type Server struct {
	store *config.Store
	srv   *http.Server
}

// New builds the server. Routes are registered with an explicit minimum
// role; a route without one would be a startup error (stage 3 enforces it).
func New(addr string, store *config.Store) *Server {
	mux := http.NewServeMux()
	s := &Server{store: store}

	mux.HandleFunc("GET /healthz", s.handleHealthz)

	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	mux.Handle("/", http.FileServer(http.FS(sub)))

	return &Server{
		store: store,
		srv: &http.Server{
			Addr:              addr,
			Handler:           securityHeaders(mux),
			ReadHeaderTimeout: 10 * time.Second,
		},
	}
}

// Handler exposes the http.Handler (used by tests).
func (s *Server) Handler() http.Handler { return s.srv.Handler }

// Run starts the listener and blocks. Returns nil on graceful shutdown.
func (s *Server) Run() error {
	slog.Info("listening", "addr", s.srv.Addr)
	if err := s.srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// Shutdown gracefully stops the server.
func (s *Server) Shutdown(timeout time.Duration) error {
	return s.srv.Close() // replaced with ShutdownContext in later stages if needed
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte("ok\n"))
}

// securityHeaders applies the mandatory header set (CSP without unsafe-inline).
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}
