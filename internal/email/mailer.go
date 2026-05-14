// Package email is the generic outbound-email plumbing for the HR
// dashboard. It is intentionally NOT pulse-specific: pulse + the
// future invite service both render their own subject + body and
// hand the rendered Message to a single Mailer.
//
// Slice C (M5.1) scope:
//   - Message + Kind types (kept narrow; the renderer lives in the
//     calling package).
//   - Mailer interface (Send + AllowsPreviewURL + Name).
//   - DeliveryWriter — the email_deliveries store. Insert-then-update
//     pattern (queued → sent | failed). Captures token DIGEST and
//     redacted URL only; raw tokens NEVER persist.
//   - ConsoleMailer — dev / preview. Writes a readable block to a
//     writer, writes an email_deliveries row, and emits a redacted
//     structured log line.
//   - SMTPMailer — production-shaped. STARTTLS required; refuses to
//     send over a non-TLS connection. Preview URL disabled.
//   - StartupCheck — production gate that refuses ConsoleMailer
//     when HR_ENV=production. Server wiring calls this on boot.
//
// What slice C deliberately does NOT do:
//   - Tear up pulse.Mailer / pulse.Message / pulse.ConsoleMailer.
//     The A3 binding (design §0.A3) requires pulse to stay stable;
//     a separate pulse.EmailMailerAdapter (in internal/pulse) wraps
//     an email.Mailer and adapts the pulse.Message shape at Send
//     time. The collapse is deferred to a later slice.
//   - Ship the renderer for either pulse_invite or account_invite
//     bodies. Pulse keeps its existing renderConsoleEmail; the
//     account_invite renderer lands with slice D.
//   - Build the bounce-handling / async-status pipeline. status =
//     'bounced' is reserved for a future webhook slice.
package email

import (
	"context"

	"github.com/google/uuid"
)

// Kind enumerates the email kinds the system sends. Mirrors the
// email_delivery_kind enum in migration 035. The mailer records this
// on email_deliveries.kind; the renderer in the calling package picks
// the template.
type Kind string

const (
	KindPulseInvite   Kind = "pulse_invite"
	KindAccountInvite Kind = "account_invite"
)

// Message is the canonical payload for any outbound email. The
// rendering (subject + body) is the caller's responsibility — the
// Mailer only puts bytes on the wire and writes the email_deliveries
// audit row.
//
// CorrelatedRecordID + CorrelatedRecordType point at the source row
// that motivated the send: pulse_invitations.id (record_type =
// "pulse_invitations") or account_invites.id (record_type =
// "account_invites"). The email_deliveries.ed_known_record_type
// CHECK bounds the valid values.
//
// TokenDigest is sha256(raw_token), 32 bytes when present. The raw
// token never lives in this struct; the caller computes the digest
// from the token it just minted, hands the digest to the Mailer, and
// embeds the raw token only in the rendered email body (or the
// returned PreviewURL in dev). RedactedURL is the post-redaction
// form ("/pulse/[redacted]", "/invite/[redacted]") used in logs.
type Message struct {
	Kind Kind

	ToEmail    string
	ToPersonID uuid.UUID

	Subject   string
	PlainBody string // required
	HTMLBody  string // optional

	CorrelatedRecordID   uuid.UUID
	CorrelatedRecordType string // e.g. "pulse_invitations", "account_invites"

	TokenDigest []byte // sha256(raw_token); 32 bytes; may be empty for future no-token sends
	RedactedURL string // "/pulse/[redacted]" or similar; used in logs + email_deliveries

	// SentBy is the actor who initiated the send. The
	// email_deliveries.sent_by column carries this; RLS uses it
	// for the inviter / lead self-view branch.
	SentBy uuid.UUID
}

// Mailer is the abstract outbound transport. ConsoleMailer +
// SMTPMailer implement it; a future ProviderMailer (Postmark, SES)
// would do the same.
//
// Send returns the email_deliveries.id of the row it wrote — callers
// can use that id for follow-on retry or status-check paths. An
// error means the synchronous provider call failed; the
// email_deliveries row is still written with status='failed' so the
// failure is recorded.
type Mailer interface {
	Send(ctx context.Context, msg Message) (deliveryID uuid.UUID, err error)
	AllowsPreviewURL() bool
	Name() string // "console", "smtp", "postmark", ...
}
