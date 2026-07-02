package email

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ConsoleMailer is the dev / preview mailer. Writes a readable email
// block to a writer (stdout by default), inserts an email_deliveries
// row in status='queued', and flips that row to 'sent' immediately.
// The structured log line is redacted: it never includes a raw token
// (the mailer doesn't carry one — only the digest) and uses
// RedactedURL only.
//
// ConsoleMailer is for non-production environments. The startup gate
// (StartupCheck) refuses to allow ConsoleMailer when HR_ENV is
// production; the server boot path invokes that gate before wiring.
type ConsoleMailer struct {
	// Pool is the hr_dashboard_app pool. Each Send opens its own
	// connection + tx on this pool and binds app.actor_id from
	// msg.SentBy before writing email_deliveries. The mailer is
	// intentionally tx-internal — it never reuses a caller's tx
	// because the existing pulse.Mailer interface is fire-and-
	// forget (no tx parameter); the SMTPMailer follows the same
	// posture in slice C so the adapter shape is uniform.
	Pool *pgxpool.Pool

	// Writer is where the rendered email block goes. Defaults to
	// os.Stdout via NewConsoleMailer.
	Writer io.Writer

	// Logger is where the redacted structured event lands.
	Logger *slog.Logger

	mu sync.Mutex
}

// NewConsoleMailer constructs a ConsoleMailer with default writer
// (stdout) and default logger.
func NewConsoleMailer(pool *pgxpool.Pool) *ConsoleMailer {
	return &ConsoleMailer{
		Pool:   pool,
		Writer: os.Stdout,
		Logger: slog.Default(),
	}
}

// Name reports the mailer identity recorded in
// email_deliveries.mailer_name.
func (m *ConsoleMailer) Name() string { return "console" }

// AllowsPreviewURL — yes; this is the dev preview channel. The
// API-level gate (api.Server.pulsePreviewURLAllowed) also requires
// HR_ENV != production, so prod with a misconfigured ConsoleMailer
// still cannot leak the URL via the API response.
func (m *ConsoleMailer) AllowsPreviewURL() bool { return true }

// Send writes the email block to Writer, records an email_deliveries
// row in status='queued', flips it to 'sent' on success, and emits
// a redacted structured log line. Returns the email_deliveries.id.
//
// Send is a single self-contained transaction. The mailer binds
// app.actor_id = msg.SentBy (or empty when zero) so the RLS
// email_deliveries_insert WITH CHECK passes. A caller that needs to
// associate the send with a different actor should set msg.SentBy
// accordingly before calling Send.
func (m *ConsoleMailer) Send(ctx context.Context, msg Message) (uuid.UUID, error) {
	if msg.PlainBody == "" {
		return uuid.Nil, errors.New("email: ConsoleMailer.Send requires PlainBody")
	}
	if m.Pool == nil {
		return uuid.Nil, errors.New("email: ConsoleMailer.Pool is nil")
	}

	conn, err := m.Pool.Acquire(ctx)
	if err != nil {
		return uuid.Nil, fmt.Errorf("email: ConsoleMailer acquire conn: %w", err)
	}
	defer conn.Release()

	tx, err := conn.Begin(ctx)
	if err != nil {
		return uuid.Nil, fmt.Errorf("email: ConsoleMailer begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Bind actor context. When SentBy is zero, leave actor_id
	// empty — the RLS predicate's "OR sent_by IS NULL" branch will
	// cover that case (the row is inserted with sent_by NULL). The
	// purpose is informational; the email_deliveries_insert policy
	// does not gate on it.
	var actorIDStr string
	if msg.SentBy != uuid.Nil {
		actorIDStr = msg.SentBy.String()
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('app.actor_id',   $1, true)`, actorIDStr); err != nil {
		return uuid.Nil, fmt.Errorf("email: ConsoleMailer bind app.actor_id: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('app.purpose',    'email_deliveries_view', true)`); err != nil {
		return uuid.Nil, fmt.Errorf("email: ConsoleMailer bind app.purpose: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('app.request_id', $1, true)`, uuid.New().String()); err != nil {
		return uuid.Nil, fmt.Errorf("email: ConsoleMailer bind app.request_id: %w", err)
	}

	deliveryID, err := writeQueued(ctx, tx, msg, m.Name())
	if err != nil {
		return uuid.Nil, err
	}

	// Write the dev block to the writer. Serialized so concurrent
	// Send calls don't interleave stdout output.
	m.mu.Lock()
	_, writeErr := io.WriteString(m.Writer, renderDevBlock(msg, deliveryID))
	m.mu.Unlock()
	if writeErr != nil {
		if markErr := markFailed(ctx, tx, deliveryID, "ConsoleMailer writer: "+writeErr.Error()); markErr != nil {
			return deliveryID, fmt.Errorf("email: ConsoleMailer writer failed: %w (also: %v)", writeErr, markErr)
		}
		if commitErr := tx.Commit(ctx); commitErr != nil {
			return deliveryID, fmt.Errorf("email: ConsoleMailer commit after writer failure: %w", commitErr)
		}
		return deliveryID, fmt.Errorf("email: ConsoleMailer writer: %w", writeErr)
	}

	if err := markSent(ctx, tx, deliveryID, ""); err != nil {
		return deliveryID, err
	}

	if err := tx.Commit(ctx); err != nil {
		return deliveryID, fmt.Errorf("email: ConsoleMailer commit: %w", err)
	}

	// Redacted structured log: never the raw token, never the
	// unredacted URL.
	logger := m.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Info("email_sent_via_console",
		slog.String("delivery_id", deliveryID.String()),
		slog.String("kind", string(msg.Kind)),
		slog.String("to_email", LogSafeAddress(msg.ToEmail)),
		slog.String("subject", msg.Subject),
		slog.String("redacted_url", msg.RedactedURL),
		slog.String("correlated_record_type", msg.CorrelatedRecordType),
		slog.String("correlated_record_id", msg.CorrelatedRecordID.String()),
	)
	return deliveryID, nil
}

// renderDevBlock produces the stdout block ConsoleMailer emits. The
// block is enclosed in BEGIN / END sentinels so a dev operator can
// grep the server log for one specific delivery. The PlainBody is
// the rendered email the caller built; ConsoleMailer doesn't
// re-render it.
func renderDevBlock(msg Message, deliveryID uuid.UUID) string {
	return fmt.Sprintf(
		"----- BEGIN EMAIL (%s, delivery=%s) -----\nTo: %s\nSubject: %s\nKind: %s\n\n%s\n----- END EMAIL (delivery=%s) -----\n",
		msg.Kind, deliveryID, msg.ToEmail, msg.Subject, msg.Kind, msg.PlainBody, deliveryID)
}
