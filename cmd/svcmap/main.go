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
	"syscall"
	"time"

	"svcmap/internal/checker"
	"svcmap/internal/config"
	"svcmap/internal/store"
	"svcmap/internal/web"
)

const usage = `svcmap — SXIII Service Map

usage:
  svcmap [-config path] [-addr host:port]
  svcmap healthcheck        probe /healthz of the local instance (Docker HEALTHCHECK)
`

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(runHealthcheck())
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

	// Monitoring state + check scheduler.
	mon := store.New(cfgStore.Get().Settings.HistoryPoints)
	chk := checker.New(cfgStore.Get, mon, checker.DefaultWorkers)
	go chk.Run(ctx)

	srv := web.New(addr, cfgStore)
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Run() }()

	select {
	case <-ctx.Done():
		slog.Info("shutting down")
	case err := <-errCh:
		if err != nil {
			slog.Error("server error", "err", err)
			os.Exit(1)
		}
	}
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
