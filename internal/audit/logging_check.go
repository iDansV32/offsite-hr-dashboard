package audit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// logging_check.go — M5.x PR B startup tripwire for Postgres
// verbose query logging.
//
// Doc 2 (threat model) v1.3 "(M5.x PR B) Coaching-note encryption
// key bound as a SQL parameter" identifies verbose query logging
// as the channel through which a bound key would leak. PR B
// already moved the key to a transaction-scoped GUC referenced via
// current_setting() — the literal key no longer appears in any
// SQL statement string. This check is the second line of defense:
// it refuses to boot in production when the connected Postgres
// would log statement parameters anyway, so a regression that
// re-introduces the bug AND a deploy that enables verbose logging
// cannot silently combine.
//
// The check is narrowly scoped to a closed list of GUCs:
//
//   * log_statement                       — 'all' or 'mod' captures DML statement text
//   * log_min_duration_statement          — 0 captures every statement with its parameters
//   * auto_explain.log_parameters         — 'on' captures parameters in EXPLAIN output
//
// It does NOT probe pooler / replication-target / extension-reload
// settings (residual risk owned by the system operator — captured
// in Doc 2). It also assumes auto_explain is OPTIONAL: an absent
// extension is treated as "fine" (no parameter capture from that
// path).
//
// Privilege footprint: the check uses SHOW and SELECT FROM
// pg_extension only. Both are available to the application's
// hr_dashboard_app role with no additional grant.

// ErrVerboseQueryLogging is returned by StartupLoggingCheck when
// the connected Postgres has at least one verbose-logging GUC
// enabled AND the env is production-tagged. Wrap-able via
// errors.Is.
var ErrVerboseQueryLogging = errors.New("audit: production refuses to boot with verbose query logging enabled")

// LoggingProbeResult captures the four GUCs the check inspects.
// AutoExplainLogParameters is only meaningful when AutoExplainLoaded
// is true; the absent-extension case is the common one.
type LoggingProbeResult struct {
	LogStatement             string // 'none' / 'ddl' / 'mod' / 'all' / etc.
	LogMinDurationStatement  string // raw string (typically '-1', '0', or '<ms>ms')
	AutoExplainLoaded        bool
	AutoExplainLogParameters string // 'on' / 'off' (empty when extension not loaded)
}

// ProbeQueryLogging runs the GUC + extension queries against the
// supplied pool and returns the parsed result. Returns an error
// only when the underlying SHOW / SELECT itself fails — an
// unknown GUC (auto_explain not loaded) is NOT an error.
func ProbeQueryLogging(ctx context.Context, pool *pgxpool.Pool) (*LoggingProbeResult, error) {
	out := &LoggingProbeResult{}

	if err := pool.QueryRow(ctx, "SHOW log_statement").Scan(&out.LogStatement); err != nil {
		return nil, fmt.Errorf("audit: SHOW log_statement: %w", err)
	}
	if err := pool.QueryRow(ctx, "SHOW log_min_duration_statement").Scan(&out.LogMinDurationStatement); err != nil {
		return nil, fmt.Errorf("audit: SHOW log_min_duration_statement: %w", err)
	}

	// auto_explain detection: probe SHOW directly. The extension
	// can be loaded via three mechanisms, only the first of which
	// produces a pg_extension row:
	//
	//   1. CREATE EXTENSION auto_explain  (pg_extension row + GUC available)
	//   2. shared_preload_libraries = 'auto_explain'  (GUC available; NO pg_extension row)
	//   3. session_preload_libraries / LOAD            (GUC available; NO pg_extension row)
	//
	// A pre-check against pg_extension would skip cases 2-3 and
	// miss live-dangerous settings. We probe SHOW directly and
	// distinguish "extension not loaded" from a real failure by
	// the Postgres error code: SQLSTATE 42704 (undefined_object)
	// is what `find_option` raises for an unknown GUC. Any other
	// error shape is returned as-is — a connection failure or
	// permission error must be loud, not silently treated as
	// "auto_explain not loaded."
	var logParams string
	err := pool.QueryRow(ctx, "SHOW auto_explain.log_parameters").Scan(&logParams)
	switch {
	case err == nil:
		out.AutoExplainLoaded = true
		out.AutoExplainLogParameters = logParams
	case isUndefinedConfigParam(err):
		// Expected when auto_explain is not loaded into this
		// session (the common case). Leave AutoExplainLoaded =
		// false; Violations() treats it as "no parameter capture
		// possible from that path."
	default:
		return nil, fmt.Errorf("audit: SHOW auto_explain.log_parameters: %w", err)
	}

	return out, nil
}

// isUndefinedConfigParam reports whether err is the Postgres
// "unrecognized configuration parameter" error (SQLSTATE 42704,
// undefined_object). Postgres's GUC machinery raises this when
// the GUC name in a SHOW statement does not exist — which is
// what we expect when auto_explain is not loaded.
func isUndefinedConfigParam(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "42704"
}

// Violations lists every verbose-logging GUC enabled in the
// probe result, with a human-readable description suitable for
// log lines and error messages.
func (r *LoggingProbeResult) Violations() []string {
	var v []string
	switch r.LogStatement {
	case "all", "mod":
		v = append(v, fmt.Sprintf("log_statement = %q (captures DML statement text including any non-GUC-bound key parameters)", r.LogStatement))
	}
	if r.LogMinDurationStatement == "0" {
		v = append(v, "log_min_duration_statement = 0 (logs every statement with its parameters)")
	}
	if r.AutoExplainLoaded && r.AutoExplainLogParameters == "on" {
		v = append(v, "auto_explain.log_parameters = on (captures parameters in EXPLAIN output)")
	}
	return v
}

// StartupLoggingCheck runs ProbeQueryLogging and acts on the
// result:
//
//   - In production (isProd=true): returns ErrVerboseQueryLogging
//     wrapping a descriptive message when any violation is found.
//     Caller is expected to surface the error and refuse to boot.
//   - In non-production: emits each violation as a slog WARN line
//     on the supplied logger and returns nil. The server boots.
//   - When no violations: emits one slog INFO line summarising
//     the probe result and returns nil.
//
// A probe error (e.g., the connection itself is broken) is
// returned as-is and is fatal regardless of env — the caller
// can't proceed if it can't read its own DB settings.
func StartupLoggingCheck(ctx context.Context, pool *pgxpool.Pool, isProd bool, log *slog.Logger) error {
	if log == nil {
		log = slog.Default()
	}
	res, err := ProbeQueryLogging(ctx, pool)
	if err != nil {
		return err
	}
	violations := res.Violations()
	if len(violations) == 0 {
		log.Info("audit.startup_logging_check.clean",
			"log_statement", res.LogStatement,
			"log_min_duration_statement", res.LogMinDurationStatement,
			"auto_explain_loaded", res.AutoExplainLoaded,
		)
		return nil
	}
	if isProd {
		return fmt.Errorf("%w: %v", ErrVerboseQueryLogging, violations)
	}
	for _, v := range violations {
		log.Warn("audit.startup_logging_check.advisory", "violation", v)
	}
	return nil
}
