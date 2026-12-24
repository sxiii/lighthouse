// Command svcmap is the SXIII Service Map single binary:
// config loader/validator, check scheduler, API and embedded web UI.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"svcmap/internal/api"
	"svcmap/internal/auth"
	"svcmap/internal/checker"
	"svcmap/internal/config"
	"svcmap/internal/db"
	"svcmap/internal/discovery"
	"svcmap/internal/store"
)

const usage = `svcmap — SXIII Service Map

usage:
  svcmap [-config path] [-addr host:port]
  svcmap token new          generate an admin token (prints it once, plus its hash)
  svcmap token check <raw>  check whether a raw token matches ADMIN_TOKEN_HASHES from .env
  svcmap healthcheck        probe /healthz of the local instance (Docker HEALTHCHECK)
`

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	// Auto-load .env from the working directory (real environment wins).
	if n, err := config.LoadDotEnv(".env"); err != nil {
		slog.Warn("cannot load .env", "err", err)
	} else if n > 0 {
		slog.Info("loaded .env", "variables", n)
	}

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			os.Exit(runHealthcheck())
		case "token":
			switch {
			case len(os.Args) > 2 && os.Args[2] == "new":
				os.Exit(runTokenNew())
			case len(os.Args) > 3 && os.Args[2] == "check":
				os.Exit(runTokenCheck(os.Args[3]))
			}
			fmt.Fprint(os.Stderr, usage)
			os.Exit(2)
		}
	}

	configPath := envOr("SVCMAP_CONFIG", "services.yaml")
	addr := envOr("SVCMAP_ADDR", ":8080")

	fs := flag.NewFlagSet("svcmap", flag.ExitOnError)
	fs.StringVar(&configPath, "config", configPath, "path to services.yaml")
	fs.StringVar(&addr, "addr", addr, "listen address")
	_ = fs.Parse(os.Args[1:])

	cfgStore, err := config.NewStore(configPath)
	if err != nil {
		slog.Error("cannot load config", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Hot reload: fsnotify watcher + SIGHUP.
	go cfgStore.Watch(ctx)
	go func() {
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		defer signal.Stop(hup)
		for {
			select {
			case <-ctx.Done():
				return
			case <-hup:
				swapped, err := cfgStore.Reload()
				if err != nil {
					slog.Error("SIGHUP reload failed, keeping previous config", "err", err)
				} else if swapped {
					slog.Info("config reloaded via SIGHUP")
				}
			}
		}
	}()

	// SQLite (sessions, settings, discovery cache).
	database, err := db.Open(envOr("SVCMAP_DB", "data/svcmap.db"))
	if err != nil {
		slog.Error("cannot open database", "err", err)
		os.Exit(1)
	}
	defer func() { _ = database.Close() }()

	sessionTTL, err := time.ParseDuration(envOr("SESSION_TTL", "720h"))
	if err != nil {
		slog.Error("invalid SESSION_TTL", "err", err)
		os.Exit(1)
	}
	sessions := auth.NewSessions(database, sessionTTL)

	var tokens *auth.Tokens
	if hashes := os.Getenv("ADMIN_TOKEN_HASHES"); hashes != "" {
		tokens, err = auth.NewTokens(hashes)
		if err != nil {
			slog.Error("invalid ADMIN_TOKEN_HASHES", "err", err)
			os.Exit(1)
		}
	} else {
		slog.Warn("ADMIN_TOKEN_HASHES is empty; admin login disabled (use: svcmap token new)")
	}

	// Monitoring state + check scheduler.
	mon := store.New(cfgStore.Get().Settings.HistoryPoints)
	chk := checker.New(cfgStore.Get, mon, checker.DefaultWorkers)
	go chk.Run(ctx)

	// Auto-discovery (Coolify / Xen Orchestra); optional, never blocking.
	disc := discovery.NewManager(database,
		os.Getenv("COOLIFY_URL"), os.Getenv("COOLIFY_TOKEN"),
		os.Getenv("XO_URL"), os.Getenv("XO_TOKEN"))
	if disc.Enabled() {
		go disc.Run(ctx)
	}

	// Session cookie carries the Secure flag by default (HTTPS-only in browser).
	// Set COOKIE_SECURE=false ONLY for debugging over plain HTTP on a trusted network.
	cookieSecure := true
	if v := os.Getenv("COOKIE_SECURE"); v == "false" || v == "0" || v == "no" {
		cookieSecure = false
		slog.Warn("COOKIE_SECURE=false: session cookie will be sent over plain HTTP; re-enable for production")
	}

	app := api.New(api.Params{
		CfgFn:          cfgStore.Get,
		Store:          mon,
		DB:             database,
		Sessions:       sessions,
		Tokens:         tokens,
		Scheduler:      chk,
		Discovery:      disc,
		AllowAnyTarget: os.Getenv("ALLOW_ANY_TARGET") == "true",
		CookieSecure:   cookieSecure,
	})
	// Discovered services get status-checked alongside configured nodes:
	// HTTP for Coolify URLs, TCP/22 for Xen Orchestra VMs.
	chk.SetExtraProvider(app.DiscoveredProbeNodes)
	go app.RunPublisher(ctx)

	srv := &http.Server{
		Addr:              addr,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	slog.Info("listening", "addr", addr)

	select {
	case <-ctx.Done():
		slog.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			slog.Error("server error", "err", err)
			os.Exit(1)
		}
	}
}

// runTokenNew generates a fresh admin token.
func runTokenNew() int {
	raw, hash, err := auth.NewToken()
	if err != nil {
		slog.Error("token generation failed", "err", err)
		return 1
	}
	fmt.Println("Admin token (shown ONCE, store it now):")
	fmt.Println(raw)
	fmt.Println()
	fmt.Println("Add to ADMIN_TOKEN_HASHES (comma-separated for rotation):")
	fmt.Println(hash)
	return 0
}

// runTokenCheck verifies that a raw token matches ADMIN_TOKEN_HASHES
// (loaded from the environment / .env). Useful when the browser reports
// "Admin token rejected": it tells you which side is wrong.
func runTokenCheck(raw string) int {
	hashes := os.Getenv("ADMIN_TOKEN_HASHES")
	if strings.TrimSpace(hashes) == "" {
		fmt.Println("ADMIN_TOKEN_HASHES is empty (check .env) -> every login will be rejected.")
		return 1
	}
	tokens, err := auth.NewTokens(hashes)
	if err != nil {
		fmt.Println("ADMIN_TOKEN_HASHES is malformed:", err)
		fmt.Println("It must be comma-separated hex SHA-256 hashes (64 chars each),")
		fmt.Println("i.e. the SECOND line printed by 'svcmap token new', not the raw token.")
		return 1
	}
	if tokens.Matches(raw) {
		fmt.Println("OK: this raw token matches ADMIN_TOKEN_HASHES.")
		fmt.Println("Use exactly this token (no quotes/spaces) in the browser: http://host:8080/#k=<token>")
		return 0
	}
	fmt.Println("REJECTED: this raw token does NOT match ADMIN_TOKEN_HASHES.")
	fmt.Println("- The #k= URL takes the RAW token (first line of 'svcmap token new').")
	fmt.Println("- ADMIN_TOKEN_HASHES in .env takes the HASH (second line of 'svcmap token new').")
	fmt.Println("Fix: run 'svcmap token new', put the hash into .env, restart, then use the raw token.")
	return 1
}

// runHealthcheck probes the local /healthz endpoint; used by the Docker
// healthcheck so it works even on a scratch image with no shell or curl.
func runHealthcheck() int {
	addr := envOr("SVCMAP_ADDR", ":8080")
	if addr[0] != ':' {
		addr = "http://" + addr
	} else {
		addr = "http://127.0.0.1" + addr
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(addr + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck failed:", err)
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "healthcheck: unexpected status", resp.StatusCode)
		return 1
	}
	return 0
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
