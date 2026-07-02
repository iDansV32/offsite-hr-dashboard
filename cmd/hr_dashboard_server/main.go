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
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/api"
	"offsite.com/hr-dashboard/internal/audit"
	"offsite.com/hr-dashboard/internal/email"
	"offsite.com/hr-dashboard/internal/invites"
	"offsite.com/hr-dashboard/internal/llm"
	"offsite.com/hr-dashboard/internal/meetings"
	"offsite.com/hr-dashboard/internal/pulse"
)

func main() {
	if err := run(); err != nil {
		slog.Error("server exited", "err", err)
		os.Exit(1)
	}
}

// isProductionEnv delegates to api.IsProductionEnv so this command's
// boot path shares the single fail-closed definition (which normalises
// casing and whitespace) instead of re-implementing the comparison.
func isProductionEnv(env string) bool {
	return api.IsProductionEnv(env)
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

	// PR B: refuse to boot in production with Postgres verbose
	// query logging enabled. Non-prod runs the same probe and
	// emits an advisory line. Doc 2 v1.3 / Doc 1 hardening
	// guarantees pin the rationale: a regression that re-binds
	// HR_COACHING_NOTE_KEY as a SQL parameter must not combine
	// with a deploy that logs statement parameters.
	if err := audit.StartupLoggingCheck(ctx, pool, isProductionEnv(cfg.Env), slog.Default()); err != nil {
		return fmt.Errorf("startup logging check: %w", err)
	}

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

		// PR B review revision: the responder pool ALSO binds
		// HR_COACHING_NOTE_KEY (via pulse.RespondService.Submit,
		// when a contractor's free-text answer is encrypted). If
		// PULSE_RESPONDER_DATABASE_URL points at a different
		// Postgres instance, or the same instance with different
		// logging settings configured at the role level
		// (ALTER ROLE ... SET log_statement = 'all'), the key
		// could still leak via the responder side even though
		// the app pool's check passed. Run the same probe here.
		if err := audit.StartupLoggingCheck(ctx, responderPool, isProductionEnv(cfg.Env), slog.Default()); err != nil {
			return fmt.Errorf("startup logging check (responder pool): %w", err)
		}

		// M5.1 slice C — choose the mailer transport. Posture:
		//   * Production-tagged HR_ENV + SMTP env present:
		//     SMTPMailer wrapped in pulse.EmailMailerAdapter.
		//   * Non-production + SMTP env present: SMTPMailer
		//     wrapped in pulse.EmailMailerAdapter (lets staging
		//     deploys rehearse real send).
		//   * Otherwise: pulse.ConsoleMailer (the existing
		//     M3.2a dev surface — A3 binding keeps this stable).
		//
		// email.StartupCheck refuses to allow a ConsoleMailer-
		// backed adapter in HR_ENV=production; the previous
		// fallback would happily run pulse.ConsoleMailer in
		// production, so the new gate is a net upgrade.
		var (
			pulseMailer pulse.Mailer
			mailerLabel string
		)
		if email.SMTPEnvConfigured() {
			smtpCfg, smtpErr := email.SMTPConfigFromEnv()
			if smtpErr != nil {
				return fmt.Errorf("email: SMTP env: %w", smtpErr)
			}
			smtpMailer, smtpErr := email.NewSMTPMailer(pool, smtpCfg)
			if smtpErr != nil {
				return fmt.Errorf("email: NewSMTPMailer: %w", smtpErr)
			}
			pulseMailer = pulse.NewEmailMailerAdapter(smtpMailer)
			mailerLabel = "SMTPMailer(via adapter)"
		} else {
			pulseMailer = pulse.NewConsoleMailer()
			mailerLabel = "pulse.ConsoleMailer"
		}

		// Production gate. The email.StartupCheck path takes an
		// email.Mailer, so we feed it a probe: if the chosen
		// adapter is backed by SMTP it always passes; if it is
		// the legacy pulse.ConsoleMailer in production, refuse.
		//
		// The check is deliberately wired against the env, not
		// against api.Server.env, so a misconfigured deploy
		// fails before the API server even constructs its router.
		if isProductionEnv(cfg.Env) && mailerLabel == "pulse.ConsoleMailer" {
			return fmt.Errorf("email: refusing to start with pulse.ConsoleMailer while HR_ENV=%q (M5.1 slice C: production requires SMTP env)", cfg.Env)
		}

		// AllowPreviewURL is a placeholder; the Server toggles it
		// per-request from pulsePreviewURLAllowed() before each
		// CreateInvitation call.
		baseURL := cfg.PublicBaseURL
		if baseURL == "" {
			baseURL = "http://" + cfg.Addr
		}
		inviteSvc := pulse.NewInviteService(pool, pulseMailer, baseURL, false)
		readSvc := pulse.NewReadService(pool, cfg.EncryptionKey)
		respondSvc := pulse.NewRespondService(responderPool, cfg.EncryptionKey)
		server = server.WithPulse(inviteSvc, readSvc, respondSvc, pulseMailer)
		slog.Info("pulse: wired", "mailer", mailerLabel, "public_base_url", cfg.PublicBaseURL)
	} else {
		slog.Info("pulse: NOT wired (PULSE_RESPONDER_DATABASE_URL is empty)")
	}

	// M5.1 slice D — account invite service. Pick the inner
	// email.Mailer using the same posture as the pulse mailer
	// (SMTP when env is configured; ConsoleMailer otherwise).
	// The invite service uses email.Mailer DIRECTLY — there is no
	// pulse-shaped adapter for account invites; the renderer
	// lives in internal/invites.
	{
		var (
			inviteMailer email.Mailer
			label        string
		)
		if email.SMTPEnvConfigured() {
			smtpCfg, smtpErr := email.SMTPConfigFromEnv()
			if smtpErr != nil {
				return fmt.Errorf("email: SMTP env (invites): %w", smtpErr)
			}
			sm, smtpErr := email.NewSMTPMailer(pool, smtpCfg)
			if smtpErr != nil {
				return fmt.Errorf("email: NewSMTPMailer (invites): %w", smtpErr)
			}
			inviteMailer = sm
			label = "email.SMTPMailer"
		} else {
			inviteMailer = email.NewConsoleMailer(pool)
			label = "email.ConsoleMailer"
		}
		if err := email.StartupCheck(cfg.Env, inviteMailer); err != nil {
			return err
		}
		baseURL := cfg.PublicBaseURL
		if baseURL == "" {
			baseURL = "http://" + cfg.Addr
		}
		inviteService := invites.NewService(pool, inviteMailer, baseURL)
		server = server.WithInvites(inviteService)
		slog.Info("invites: wired", "mailer", label, "public_base_url", cfg.PublicBaseURL)
	}

	// M3.4.1 Stage 3 — wire the Fireflies live client when an API
	// key is configured. Without HR_FIREFLIES_API_KEY the
	// transcript endpoint refuses (uniform 404). Same env var the
	// hr_dashboard_fireflies_sync CLI reads; one secret, two
	// consumers. The Fireflies posture gate (M3.0a) is a separate
	// runtime check inside the handler — even with the client
	// wired, the endpoint refuses when the posture isn't
	// configured per the deploy's env.
	if ffKey := os.Getenv("HR_FIREFLIES_API_KEY"); ffKey != "" {
		ffClient, err := meetings.NewLiveClient(ffKey)
		if err != nil {
			slog.Error("fireflies: client init failed", "err", err)
		} else {
			server = server.WithFirefliesClient(ffClient)
			slog.Info("fireflies: live client wired")
		}
	} else {
		slog.Info("fireflies: NOT wired (HR_FIREFLIES_API_KEY is empty)")
	}

	// M3.4.1 Stage 4 — wire the Moonshot/Kimi LLM client when
	// configured. Without KIMI_API_KEY the lead-prep endpoints
	// refuse (uniform 404). The LLM posture gate (M3.0a) is a
	// separate runtime check; even with the client wired, the
	// endpoints refuse when the posture isn't configured via
	// M3_POSTURE_LLM_PATH/MODEL_ID.
	//
	// Provider/modelID identity:
	//   provider = "moonshot" (hardcoded — the KIMI_* env names
	//             encode the vendor choice)
	//   modelID  = KIMI_MODEL (must match the posture file's
	//             model_id field and M3_POSTURE_LLM_MODEL_ID)
	// Init-time validation: NewMoonshotClient requires KIMI_API_KEY
	// + KIMI_API_BASE; init failure logs but doesn't fail the
	// boot (the deploy may be running with only Fireflies, Stage
	// 1-3 surfaces operate fine without the LLM).
	if kKey := os.Getenv("KIMI_API_KEY"); kKey != "" {
		kBase := os.Getenv("KIMI_API_BASE")
		kModel := os.Getenv("KIMI_MODEL")
		var kTimeout int
		if v := os.Getenv("KIMI_TIMEOUT_S"); v != "" {
			if t, err := time.ParseDuration(v + "s"); err == nil {
				kTimeout = int(t.Seconds())
			}
		}
		llmClient, err := llm.NewMoonshotClient(kKey, kBase, kTimeout)
		switch {
		case err != nil:
			slog.Error("llm: moonshot client init failed", "err", err)
		case kModel == "":
			slog.Error("llm: KIMI_MODEL is required when KIMI_API_KEY is set")
		default:
			server = server.WithLLM(llmClient, "moonshot", kModel)
			slog.Info("llm: moonshot client wired", "model", kModel)
		}
	} else {
		slog.Info("llm: NOT wired (KIMI_API_KEY is empty)")
	}

	httpServer := newHTTPServer(cfg.Addr, server.Handler())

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

// newHTTPServer builds the process's http.Server with explicit
// timeouts so slow or stalled clients cannot pin request goroutines
// indefinitely (REL-001).
//
// WriteTimeout MUST stay >= 300s: the lead-prep generation handler
// calls the LLM synchronously with a budget up to ~240s
// (KIMI_TIMEOUT_SECONDS; .env.example documents raising it for
// 200+-sentence transcripts), and Cloud Run's own request ceiling is
// 300s (deploy/cloudrun/service.yaml timeoutSeconds). Lowering this
// below the LLM budget kills lead-prep generation mid-request.
func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      300 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}
