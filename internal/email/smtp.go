package email

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/smtp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SMTPConfig is the configuration for an SMTPMailer. Values come
// from env at boot (see NewSMTPMailerFromEnv); tests construct one
// directly with a fake transport via SMTPMailer.Transport.
type SMTPConfig struct {
	Host       string // smtp.example.com
	Port       int    // typically 587 (STARTTLS) or 465 (implicit TLS)
	Username   string // SMTP AUTH username (may be the from-address)
	Password   string // SMTP AUTH password
	FromAddr   string // From: header + SMTP MAIL FROM
	RequireTLS bool   // must be true; SMTPMailer refuses to send when false
}

// validate enforces the production-mode requirements:
//   - Host, Port, Username, Password, FromAddr all non-empty.
//   - RequireTLS=true. Slice C ships with TLS as the only supported
//     posture; sending over plaintext would defeat the @offsite.com
//     audit story.
func (c SMTPConfig) validate() error {
	if c.Host == "" {
		return errors.New("email: SMTP_HOST required")
	}
	if c.Port == 0 {
		return errors.New("email: SMTP_PORT required")
	}
	if c.Username == "" {
		return errors.New("email: SMTP_USERNAME required")
	}
	if c.Password == "" {
		return errors.New("email: SMTP_PASSWORD required")
	}
	if c.FromAddr == "" {
		return errors.New("email: SMTP_FROM_ADDR required")
	}
	if !c.RequireTLS {
		return errors.New("email: SMTP_REQUIRE_TLS must be true (slice C refuses plaintext SMTP)")
	}
	return nil
}

// SMTPTransport is the indirection between SMTPMailer and the net/smtp
// stack. Production wiring uses smtpStdlibTransport (real net/smtp).
// Tests pass a fake implementation that records the call and returns
// the success/failure shape the test wants.
//
// SendMail mirrors net/smtp.SendMail's signature:
//   - addr is "host:port".
//   - tlsConfig is the STARTTLS / implicit-TLS config; the real
//     implementation refuses to dial when this is nil.
//   - auth is the SMTP AUTH credential (or nil for unauthenticated).
//   - from is the MAIL FROM envelope address.
//   - to is the RCPT TO list.
//   - msg is the raw message bytes (headers + CRLF + body).
//
// The transport returns a provider message id (server's queue id,
// e.g. "250 2.0.0 OK ABCDEF"), the response string from the server
// for audit logging, and an error.
type SMTPTransport interface {
	SendMail(ctx context.Context, addr string, tlsConfig *tls.Config, auth smtp.Auth, from string, to []string, msg []byte) (providerMessageID string, providerResponse string, err error)
}

// smtpConversationTimeout bounds the entire SMTP exchange after a
// successful dial. A context with an earlier deadline wins. 60s is
// generous for EHLO/STARTTLS/AUTH/MAIL/RCPT/DATA/QUIT against a
// healthy provider; a conversation slower than that is a stalled
// provider, and the delivery should fail and be retried, not hang.
const smtpConversationTimeout = 60 * time.Second

// smtpStdlibTransport is the production SMTPTransport. Refuses any
// call that arrives without a tlsConfig — the SMTPMailer always
// passes one, but defense in depth is cheap here.
type smtpStdlibTransport struct{}

func (smtpStdlibTransport) SendMail(ctx context.Context, addr string, tlsConfig *tls.Config, auth smtp.Auth, from string, to []string, body []byte) (string, string, error) {
	if tlsConfig == nil {
		return "", "", errors.New("email: smtpStdlibTransport refuses to send without TLS")
	}
	// Manual SMTP exchange so we can REQUIRE STARTTLS rather than
	// rely on net/smtp.SendMail's silent fallback.
	dialer := &smtpDialer{ctx: ctx, timeout: 15 * time.Second}
	conn, err := dialer.dial(addr)
	if err != nil {
		return "", "", fmt.Errorf("email: smtp dial %s: %w", addr, err)
	}
	defer conn.Close()

	// One absolute deadline bounds the whole SMTP conversation (EHLO
	// through QUIT) — net/smtp has no per-command timeouts, so without
	// this a provider that stalls after the greeting pins the sending
	// goroutine, and bulk invite/pulse sends are sequential on the
	// single replica, so one hang stalls the entire batch (REL-003).
	// The queued email_deliveries row is committed before this call,
	// so an expiry lands as an ordinary failed delivery.
	deadline := time.Now().Add(smtpConversationTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return "", "", fmt.Errorf("email: smtp set deadline: %w", err)
	}
	// A bare ctx cancel (no deadline attached) must also unblock
	// pending socket I/O: pull the deadline to now the moment the
	// context is done.
	stopCancelWatch := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stopCancelWatch()

	client, err := smtp.NewClient(conn, splitHost(addr))
	if err != nil {
		return "", "", fmt.Errorf("email: smtp new client: %w", err)
	}
	defer func() { _ = client.Quit() }()

	if ok, _ := client.Extension("STARTTLS"); !ok {
		return "", "", errors.New("email: smtp server does not advertise STARTTLS")
	}
	if err := client.StartTLS(tlsConfig); err != nil {
		return "", "", fmt.Errorf("email: starttls: %w", err)
	}

	if auth != nil {
		if err := client.Auth(auth); err != nil {
			return "", "", fmt.Errorf("email: smtp auth: %w", err)
		}
	}

	if err := client.Mail(from); err != nil {
		return "", "", fmt.Errorf("email: smtp MAIL FROM: %w", err)
	}
	for _, rcpt := range to {
		if err := client.Rcpt(rcpt); err != nil {
			return "", "", fmt.Errorf("email: smtp RCPT TO %s: %w", rcpt, err)
		}
	}

	w, err := client.Data()
	if err != nil {
		return "", "", fmt.Errorf("email: smtp DATA: %w", err)
	}
	if _, err := io.WriteString(w, string(body)); err != nil {
		_ = w.Close()
		return "", "", fmt.Errorf("email: smtp write body: %w", err)
	}
	if err := w.Close(); err != nil {
		// The provider response often lands here (DATA completion).
		return "", err.Error(), fmt.Errorf("email: smtp close DATA: %w", err)
	}
	// net/smtp doesn't surface the post-DATA queue id; we record a
	// short fixed string + the QUIT status as the audit response.
	return "", "250 OK (no queue id)", nil
}

// SMTPMailer is the production mailer. AllowsPreviewURL returns
// false. Send writes the queued email_deliveries row, hands the
// rendered message to the transport, then flips the row to
// sent/failed based on the transport outcome.
//
// Slice C ships SMTPMailer as a thin, working skeleton; production
// rollout requires the m5-email-posture.md file to be signed off
// (deferred to a later slice, per design §5.5).
type SMTPMailer struct {
	Pool      *pgxpool.Pool
	Config    SMTPConfig
	Logger    *slog.Logger
	Transport SMTPTransport // nil → smtpStdlibTransport
}

// NewSMTPMailer constructs an SMTPMailer with the given config. The
// config is validated up-front so misconfigured deploys fail at
// boot rather than at first Send.
func NewSMTPMailer(pool *pgxpool.Pool, cfg SMTPConfig) (*SMTPMailer, error) {
	if pool == nil {
		return nil, errors.New("email: SMTPMailer requires a non-nil pool")
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &SMTPMailer{
		Pool:      pool,
		Config:    cfg,
		Logger:    slog.Default(),
		Transport: smtpStdlibTransport{},
	}, nil
}

// Name reports the mailer identity recorded in
// email_deliveries.mailer_name.
func (m *SMTPMailer) Name() string { return "smtp" }

// AllowsPreviewURL — no. Production cannot leak the raw URL via the
// API response even with a misconfigured deployment.
func (m *SMTPMailer) AllowsPreviewURL() bool { return false }

// Send writes the queued email_deliveries row, hands the rendered
// message to the transport, and flips the row to sent/failed. The
// caller passes the rendered PlainBody (and optionally HTMLBody);
// SMTPMailer doesn't re-render.
//
// Failure shape: a transport error returns the email_deliveries.id
// alongside a non-nil error. The row is left at status='failed' so
// the caller's retry path (e.g. POST /api/invites/{id}/email-retry)
// can find it.
func (m *SMTPMailer) Send(ctx context.Context, msg Message) (uuid.UUID, error) {
	if msg.PlainBody == "" {
		return uuid.Nil, errors.New("email: SMTPMailer.Send requires PlainBody")
	}
	if msg.ToEmail == "" {
		return uuid.Nil, errors.New("email: SMTPMailer.Send requires ToEmail")
	}
	if m.Pool == nil {
		return uuid.Nil, errors.New("email: SMTPMailer.Pool is nil")
	}
	if err := m.Config.validate(); err != nil {
		return uuid.Nil, err
	}

	conn, err := m.Pool.Acquire(ctx)
	if err != nil {
		return uuid.Nil, fmt.Errorf("email: SMTPMailer acquire conn: %w", err)
	}
	defer conn.Release()

	tx, err := conn.Begin(ctx)
	if err != nil {
		return uuid.Nil, fmt.Errorf("email: SMTPMailer begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var actorIDStr string
	if msg.SentBy != uuid.Nil {
		actorIDStr = msg.SentBy.String()
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('app.actor_id',   $1, true)`, actorIDStr); err != nil {
		return uuid.Nil, fmt.Errorf("email: SMTPMailer bind app.actor_id: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('app.purpose',    'email_deliveries_view', true)`); err != nil {
		return uuid.Nil, fmt.Errorf("email: SMTPMailer bind app.purpose: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('app.request_id', $1, true)`, uuid.New().String()); err != nil {
		return uuid.Nil, fmt.Errorf("email: SMTPMailer bind app.request_id: %w", err)
	}

	deliveryID, err := writeQueued(ctx, tx, msg, m.Name())
	if err != nil {
		return uuid.Nil, err
	}

	// Commit the queued row BEFORE the synchronous SMTP call so
	// the audit row is durable even if the transport call hangs
	// or crashes the process. The follow-on UPDATE happens in a
	// fresh tx after the transport returns.
	if err := tx.Commit(ctx); err != nil {
		return deliveryID, fmt.Errorf("email: SMTPMailer commit queued: %w", err)
	}

	wire := renderRFC5322(msg, m.Config.FromAddr)
	addr := fmt.Sprintf("%s:%d", m.Config.Host, m.Config.Port)
	auth := smtp.PlainAuth("", m.Config.Username, m.Config.Password, m.Config.Host)
	tlsCfg := &tls.Config{ServerName: m.Config.Host, MinVersion: tls.VersionTLS12}

	transport := m.Transport
	if transport == nil {
		transport = smtpStdlibTransport{}
	}

	pmsgID, presp, sendErr := transport.SendMail(ctx, addr, tlsCfg, auth, m.Config.FromAddr, []string{msg.ToEmail}, []byte(wire))

	// Flip the row to sent or failed in a fresh tx (so a Commit
	// failure on the queued insert above never leaves us writing
	// to a rolled-back delivery id).
	statusTx, err := conn.Begin(ctx)
	if err != nil {
		return deliveryID, fmt.Errorf("email: SMTPMailer begin status tx: %w (send err: %v)", err, sendErr)
	}
	defer func() { _ = statusTx.Rollback(ctx) }()
	if _, err := statusTx.Exec(ctx, `SELECT set_config('app.actor_id', $1, true)`, actorIDStr); err != nil {
		return deliveryID, fmt.Errorf("email: SMTPMailer status bind actor: %w", err)
	}
	if _, err := statusTx.Exec(ctx, `SELECT set_config('app.purpose', 'email_deliveries_view', true)`); err != nil {
		return deliveryID, fmt.Errorf("email: SMTPMailer status bind purpose: %w", err)
	}
	if _, err := statusTx.Exec(ctx, `SELECT set_config('app.request_id', $1, true)`, uuid.New().String()); err != nil {
		return deliveryID, fmt.Errorf("email: SMTPMailer status bind request_id: %w", err)
	}

	logger := m.Logger
	if logger == nil {
		logger = slog.Default()
	}

	if sendErr != nil {
		if err := markFailed(ctx, statusTx, deliveryID, sendErr.Error()); err != nil {
			return deliveryID, fmt.Errorf("email: SMTPMailer mark failed: %w (send err: %v)", err, sendErr)
		}
		if err := statusTx.Commit(ctx); err != nil {
			return deliveryID, fmt.Errorf("email: SMTPMailer commit failed status: %w (send err: %v)", err, sendErr)
		}
		logger.Warn("email_send_via_smtp_failed",
			slog.String("delivery_id", deliveryID.String()),
			slog.String("kind", string(msg.Kind)),
			slog.String("to_email", msg.ToEmail),
			slog.String("redacted_url", msg.RedactedURL),
			slog.String("provider_response", truncate(sendErr.Error(), 200)),
		)
		return deliveryID, fmt.Errorf("email: SMTPMailer send: %w", sendErr)
	}

	if err := markSent(ctx, statusTx, deliveryID, pmsgID); err != nil {
		return deliveryID, fmt.Errorf("email: SMTPMailer mark sent: %w", err)
	}
	if err := statusTx.Commit(ctx); err != nil {
		return deliveryID, fmt.Errorf("email: SMTPMailer commit sent status: %w", err)
	}

	logger.Info("email_sent_via_smtp",
		slog.String("delivery_id", deliveryID.String()),
		slog.String("kind", string(msg.Kind)),
		slog.String("to_email", msg.ToEmail),
		slog.String("redacted_url", msg.RedactedURL),
		slog.String("provider_message_id", pmsgID),
		slog.String("provider_response", truncate(presp, 200)),
	)
	return deliveryID, nil
}

// renderRFC5322 produces a minimal RFC 5322 message: headers (From,
// To, Subject, MIME-Version, Content-Type), a blank line, then the
// plain body. HTMLBody support is reserved for a later slice (would
// require multipart/alternative).
func renderRFC5322(msg Message, fromAddr string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", fromAddr)
	fmt.Fprintf(&b, "To: %s\r\n", msg.ToEmail)
	fmt.Fprintf(&b, "Subject: %s\r\n", msg.Subject)
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("\r\n")
	// Normalise body line endings to CRLF for SMTP.
	body := strings.ReplaceAll(msg.PlainBody, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\n", "\r\n")
	b.WriteString(body)
	if !strings.HasSuffix(body, "\r\n") {
		b.WriteString("\r\n")
	}
	return b.String()
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

func splitHost(addr string) string {
	if i := strings.LastIndex(addr, ":"); i > 0 {
		return addr[:i]
	}
	return addr
}
