// hr_dashboard_scheduler is the M3.7 automatic Fireflies sync
// worker. It runs the existing M3.1a + M3.6 meetings.Sync on a
// fixed interval. The web server is unaffected — page loads
// never call Fireflies; this is the only continuous source of
// new meeting_records.
//
// Design: docs/M3.7-automatic-fireflies-sync-design.md.
//
// Runtime contract:
//   - Single replica per environment (design §9, binding).
//   - Reads HR_FIREFLIES_API_KEY, APP_DATABASE_URL, and the
//     HR_FIREFLIES_SYNC_* env vars. Refuses to boot if the API
//     key or DB URL is missing, or if the interval is below the
//     5-minute floor.
//   - Runs one sync immediately, then ticks on the configured
//     interval until SIGTERM / SIGINT.
//   - All per-cycle errors (sync failure, sweep refusal, Fireflies
//     5xx, auth failure) are LOGGED and the loop continues. The
//     scheduler does NOT exit non-zero on cycle errors — that's
//     a CLI semantic, not a daemon one.
//   - Process-exit non-zero is reserved for boot-time
//     misconfiguration (no key, no DB, bad interval).
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/meetings"
)

func main() {
	if err := run(); err != nil {
		slog.Error("scheduler_boot_failed", slog.String("err", err.Error()))
		os.Exit(1)
	}
}

func run() error {
	// Parse env-driven config. Boot fails closed if anything's
	// missing or invalid. The error message is enough — slog
	// in main() logs the err string.
	cfg, err := LoadConfig(os.Getenv)
	if err != nil {
		return err
	}

	// Logger: JSON in any non-local HR_ENV, text otherwise. Same
	// shape as the web server. The scheduler's structured logs
	// are the v1 ops surface (no Prometheus / metrics endpoint
	// yet — design §13).
	logger := newLogger(os.Getenv("HR_ENV"))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(),
		syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// DB pool. The scheduler writes through the app role
	// (hr_dashboard_app) under purpose=fireflies_ingest, same as
	// the CLI. The migration role's URL is irrelevant here.
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	// Fireflies client. Same constructor the CLI + the web
	// server use. The API key never logs (the client's
	// constructor logs only "configured" / "not configured", not
	// the value).
	client, err := meetings.NewLiveClient(cfg.APIKey)
	if err != nil {
		return err
	}

	// Production runner: hands off to meetings.Sync with the
	// config-derived options. Wrapped behind syncRunner for
	// testability of the loop.
	runner := &productionRunner{
		pool:        pool,
		client:      client,
		logger:      logger,
		actorID:     cfg.ServiceActorID, // uuid.Nil → meetings.Sync uses the default service principal
		maxMeetings: cfg.MaxMeetings,
	}
	sched := &scheduler{
		runner:   runner,
		logger:   logger,
		interval: cfg.Interval,
	}

	logger.Info("scheduler_boot",
		slog.String("interval", cfg.Interval.String()),
		slog.Int("max_meetings", cfg.MaxMeetings),
		slog.String("actor_override", actorIDLogValue(cfg)),
	)
	return sched.RunLoop(ctx)
}

// productionRunner is the syncRunner that hands off to
// meetings.Sync. Kept tiny so the scheduler's loop logic in
// loop.go can be unit-tested with a stub runner.
type productionRunner struct {
	pool        *pgxpool.Pool
	client      meetings.FirefliesClient
	logger      *slog.Logger
	actorID     uuid.UUID // uuid.Nil → meetings.Sync uses the default service principal
	maxMeetings int
}

// RunOnce invokes meetings.Sync once. The returned summary +
// error are the daemon's per-cycle result; whatever happens, the
// loop continues to the next tick (errors are logged).
func (p *productionRunner) RunOnce(ctx context.Context) (meetings.SyncSummary, error) {
	return meetings.Sync(ctx, p.pool, p.client, meetings.SyncOptions{
		ActorID:     p.actorID, // uuid.Nil falls back to the seeded service principal
		Logger:      p.logger,
		MaxMeetings: p.maxMeetings,
		// SweepRefuseRatio left at the meetings package default
		// (0.5). The M3.6 sanity gate is the right shape for
		// scheduled syncs too; if it refuses, we log + continue
		// rather than retrying with a relaxed ratio.
	})
}

// newLogger picks JSON output in production-shaped environments
// and text otherwise. Same shape as the web server's setup.
func newLogger(envName string) *slog.Logger {
	env := strings.ToLower(strings.TrimSpace(envName))
	if env == "production" || env == "prod" || env == "staging" {
		return slog.New(slog.NewJSONHandler(os.Stderr, nil))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, nil))
}

// actorIDLogValue renders the configured actor override for the
// boot log line. Returns "<default-service-principal>" when no
// override is set so the log is unambiguous.
func actorIDLogValue(cfg Config) string {
	if cfg.ServiceActorID == uuid.Nil {
		return "<default-service-principal>"
	}
	return cfg.ServiceActorID.String()
}

// (compile-time check) productionRunner satisfies syncRunner.
var _ syncRunner = (*productionRunner)(nil)

// (compile-time check) error wrapping shape stays sane for the
// boot-time refusal path. main() prints the error directly; this
// var exists only to keep the imports honest if a future refactor
// reaches for errors.Is.
var _ = errors.Is
