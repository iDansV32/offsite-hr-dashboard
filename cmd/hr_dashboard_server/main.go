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
	"offsite.com/hr-dashboard/internal/pulse"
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

	// M3.2a — wire the pulse plumbing if a responder pool is
	// configured. Without a responder pool, the contractor
	// /pulse/{token} surface returns 503 by design; the lead-side
	// /api/pulse/... routes return 500 (misconfigured deploy).
	if responderURL := os.Getenv("PULSE_RESPONDER_DATABASE_URL"); responderURL != "" {
		responderPool, err := pgxpool.New(ctx, responderURL)
		if err != nil {
			return err
		}
		defer responderPool.Close()

		// ConsoleMailer is the M3.2a dev / preview channel. M3.2b
		// (real SMTP / provider) will switch this for the gated
		// implementation behind the email posture file.
		mailer := pulse.NewConsoleMailer()

		// AllowPreviewURL is a placeholder; the Server toggles it
		// per-request from pulsePreviewURLAllowed() before each
		// CreateInvitation call.
		//
		// Public base URL: same fallback the Server applies for
		// local dev (when HR_DASHBOARD_PUBLIC_URL is empty we
		// build URLs against the listen address). Prod runs are
		// blocked at NewServer if PublicBaseURL is unset.
		baseURL := cfg.PublicBaseURL
		if baseURL == "" {
			baseURL = "http://" + cfg.Addr
		}
		inviteSvc := pulse.NewInviteService(pool, mailer, baseURL, false)
		readSvc := pulse.NewReadService(pool, cfg.EncryptionKey)
		respondSvc := pulse.NewRespondService(responderPool, cfg.EncryptionKey)
		server = server.WithPulse(inviteSvc, readSvc, respondSvc, mailer)
		slog.Info("pulse: wired", "mailer", "ConsoleMailer", "public_base_url", cfg.PublicBaseURL)
	} else {
		slog.Info("pulse: NOT wired (PULSE_RESPONDER_DATABASE_URL is empty)")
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
