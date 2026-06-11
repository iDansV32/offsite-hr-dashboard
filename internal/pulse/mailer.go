package pulse

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Mailer is the M3.2a abstraction for "dispatch the contractor's
// invitation URL." ConsoleMailer (this file) is the M3.2a
// implementation — writes the rendered email body to a writer
// (stdout by default). M3.2b will land an SMTP / external provider
// implementation behind the email posture gate; the interface stays
// stable across the swap.
type Mailer interface {
	// Send dispatches a pulse invitation. raw is the URL-safe
	// single-use token (NEVER the digest). url is the full
	// contractor-facing /pulse/{token} URL. The Mailer is
	// responsible for delivery; it returns an error only if
	// delivery fails. Returning nil means the message left this
	// process. (ConsoleMailer trivially succeeds; SMTP would
	// surface the underlying error.)
	Send(ctx context.Context, msg Message) error

	// AllowsPreviewURL reports whether the configured Mailer is
	// suitable for surfacing the contractor URL back to the lead
	// in the API response (the dev-time previewUrl field).
	// ConsoleMailer returns true; the future SMTPMailer returns
	// false. Callers MUST also check the runtime environment is
	// not production before honoring this (see Server-level
	// pulsePreviewURLAllowed).
	AllowsPreviewURL() bool
}

// Message is the data passed to a Mailer. RawToken and ResponseURL
// are both carried so the Mailer can render whichever it prefers;
// the ConsoleMailer renders the URL.
//
// M5.1 slice C — ContractorID + LeadID added as strictly additive
// fields so the EmailMailerAdapter can populate
// email_deliveries.to_person_id + sent_by without changing the
// Mailer interface. Existing callers of pulse.Mailer.Send populate
// them from CreateInvitation's leadID + in.ContractorID; the
// pulse.ConsoleMailer ignores them (its rendering doesn't use ids).
type Message struct {
	InvitationID    uuid.UUID
	ContractorID    uuid.UUID // M5.1 slice C — for email_deliveries.to_person_id
	ContractorName  string
	ContractorEmail string
	LeadID          uuid.UUID // M5.1 slice C — for email_deliveries.sent_by
	LeadName        string
	TemplateName    string
	IntroCopy       string
	EventLabel      string
	EventDate       *time.Time
	ExpiresAt       time.Time
	RawToken        string
	ResponseURL     string
}

// ConsoleMailer is the M3.2a dev / preview Mailer. Writes the rendered
// email body to a writer (stdout by default) and emits a structured
// log line that DOES NOT include the raw token (the URL inside the
// stdout block is the dev delivery channel, but the structured log
// uses a redacted form).
//
// Concurrency: Send is safe for concurrent use; writes to the
// underlying Writer are serialized through a small mutex so the
// per-invitation block stays contiguous on stdout.
type ConsoleMailer struct {
	// Writer is where the rendered email body goes. Defaults to
	// os.Stdout via NewConsoleMailer.
	Writer io.Writer
	// Logger is where the redacted structured event lands. Defaults
	// to slog.Default().
	Logger *slog.Logger

	mu sync.Mutex
}

// NewConsoleMailer constructs a ConsoleMailer with the standard
// defaults (stdout writer, slog default logger).
func NewConsoleMailer() *ConsoleMailer {
	return &ConsoleMailer{
		Writer: os.Stdout,
		Logger: slog.Default(),
	}
}

// AllowsPreviewURL: yes — the lead UI in dev / staging may surface
// the URL back to the operator so they don't have to scrape stdout.
// The Server's pulsePreviewURLAllowed gate ALSO requires
// HR_ENV != production, so prod with a misconfigured ConsoleMailer
// still does not leak the URL through the API response.
func (m *ConsoleMailer) AllowsPreviewURL() bool { return true }

// Send writes the message to Writer between BEGIN / END sentinels and
// emits a structured log event with the token redacted.
func (m *ConsoleMailer) Send(_ context.Context, msg Message) error {
	if msg.ResponseURL == "" {
		return errors.New("pulse: ConsoleMailer.Send requires ResponseURL")
	}

	body := renderConsoleEmail(msg)

	m.mu.Lock()
	defer m.mu.Unlock()

	_, _ = io.WriteString(m.Writer, body)

	// Redacted log: never include RawToken, never include the
	// unredacted ResponseURL. The Server's request log middleware
	// is already responsible for path-redaction on the response
	// side; this is the egress side.
	logger := m.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Info("pulse_invitation_email_rendered",
		slog.String("invitation_id", msg.InvitationID.String()),
		slog.String("template_name", msg.TemplateName),
		slog.String("contractor_email", msg.ContractorEmail),
		slog.String("response_url_redacted", redactResponseURL(msg.ResponseURL)),
		slog.Time("expires_at", msg.ExpiresAt),
	)
	return nil
}

// renderConsoleEmail produces a small, plain-text email body. No
// HTML. No tracking pixel. No unsubscribe link (this is per-
// invitation, not a marketing list).
func renderConsoleEmail(msg Message) string {
	var b strings.Builder
	b.WriteString("----- BEGIN PULSE INVITATION EMAIL -----\n")
	fmt.Fprintf(&b, "To: %s\n", msg.ContractorEmail)
	fmt.Fprintf(&b, "From: %s (via HR Coaching Dashboard)\n", msg.LeadName)
	fmt.Fprintf(&b, "Subject: A short check-in from %s\n", msg.LeadName)
	b.WriteString("\n")
	b.WriteString(renderPlainPulseEmail(msg))
	b.WriteString("\n")
	b.WriteString("(M3.2a dev delivery: this email body was rendered to the\n")
	b.WriteString("server's stdout. M3.2b will route it through a real email\n")
	b.WriteString("provider once posture is signed off.)\n")
	b.WriteString("----- END PULSE INVITATION EMAIL -----\n")
	return b.String()
}

func renderPlainPulseEmail(msg Message) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Hi %s,\n\n", firstName(msg.ContractorName))
	if msg.EventLabel != "" && msg.EventDate != nil {
		fmt.Fprintf(&b, "%s sent you a quick reflection on: %s (%s).\n",
			msg.LeadName, msg.EventLabel, msg.EventDate.Format("2006-01-02"))
	} else {
		fmt.Fprintf(&b, "%s sent you a short check-in (%s).\n",
			msg.LeadName, msg.TemplateName)
	}
	b.WriteString("\n")
	b.WriteString(msg.IntroCopy)
	b.WriteString("\n\n")
	fmt.Fprintf(&b, "Open your pulse: %s\n", msg.ResponseURL)
	fmt.Fprintf(&b, "This link expires on %s.\n", msg.ExpiresAt.UTC().Format(time.RFC1123))
	b.WriteString("\nIf you didn't expect this pulse, you can ignore it.\n")
	return b.String()
}

// redactResponseURL keeps the scheme + host + path prefix but replaces
// the token segment with [redacted]. Used in the structured log line
// so a log aggregator never sees the raw token even from this side.
//
// We deliberately do the redaction via string manipulation rather
// than url.URL.String() because the latter percent-encodes [ and ]
// (and the goal is human-readable log lines, not navigable URLs).
func redactResponseURL(raw string) string {
	if _, err := url.Parse(raw); err != nil {
		return "[unparseable]"
	}
	// Find the last path segment (i.e., the bit after the final "/").
	// Anything that looks like a query string trims off first.
	cut := raw
	if i := strings.IndexAny(cut, "?#"); i >= 0 {
		cut = cut[:i]
	}
	idx := strings.LastIndex(cut, "/")
	if idx < 0 || idx == len(cut)-1 {
		return raw // no terminating segment to redact
	}
	return cut[:idx+1] + "[redacted]"
}

func firstName(full string) string {
	full = strings.TrimSpace(full)
	if full == "" {
		return "there"
	}
	parts := strings.Fields(full)
	if len(parts) == 0 {
		return "there"
	}
	return parts[0]
}
