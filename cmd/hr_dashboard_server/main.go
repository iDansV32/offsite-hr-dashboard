// hr_dashboard_server runs the HTTP API for the HR dashboard.
//
// Step 8 (SSO): stdlib net/http, Google-Workspace OAuth + session
// cookies for production, dev-auth header for local. See
// internal/api/server.go for the startup invariants — the server
// refuses to start with DEV_AUTH_ENABLED=true while HR_ENV=production,
// and with neither dev-auth nor OAuth configured.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/api"
)

func main() {
	if err := run(); err != nil {
		slog.Error("server exited", "err", err)
		os.Exit(1)
	}
}

// configureLogging swaps slog.Default for a JSON handler in
// production-tagged environments (so logs are machine-parseable by an
// aggregator) and keeps the default text handler locally (so they're
// readable in a terminal). Called once, before any logging happens.
func configureLogging(env string) {
	switch env {
	case "production", "prod", "staging":
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
			Level: slog.LevelInfo,
		})))
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	configureLogging(os.Getenv("HR_ENV"))

	cfg := api.EnvConfig()
	if cfg.AppDBURL == "" {
		return errors.New("APP_DATABASE_URL is required")
	}

	pool, err := pgxpool.New(ctx, cfg.AppDBURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	server, err := api.NewServer(pool, cfg)
	if err != nil {
		return err
	}

	httpServer := &http.Server{
		Addr:              cfg.Addr,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	slog.Info("hr_dashboard_server listening", "addr", cfg.Addr)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
