package pulse

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/email"
)

// EmailMailerAdapter wraps an email.Mailer and exposes it as a
// pulse.Mailer. The adapter is the slice-C bridge between the
// existing pulse.InviteService (which still calls Mailer.Send with a
// pulse.Message) and the new internal/email package (which carries
// its own generic Message + writes email_deliveries).
//
// A3 binding (design §0.A3): pulse.Mailer / pulse.Message /
// pulse.ConsoleMailer stay stable. The adapter renders a pulse.Message
// into an email.Message at Send time, including:
//
//   - Kind = email.KindPulseInvite
//   - CorrelatedRecordType = "pulse_invitations"
//   - CorrelatedRecordID   = msg.InvitationID
//   - TokenDigest          = sha256(msg.RawToken)
//   - RedactedURL          = redactPulseURL(msg.ResponseURL)
//     ("/pulse/[redacted]")
//   - Subject              = "A short check-in from <lead>"
//   - PlainBody            = renderConsoleEmail(msg) — reuses the
//     existing pulse template so the rendered
//     body stays unchanged between
//     ConsoleMailer (direct) and
//     ConsoleMailer-via-adapter.
//
// The adapter never logs the raw token or the raw URL; the inner
// email.Mailer emits its own redacted log line. The redacted URL
// path uses "/pulse/[redacted]" so the existing M3.2a tripwire
// (api.Server's middleware path redactor for the /pulse/{token}
// route) keeps producing matching output.
type EmailMailerAdapter struct {
	// Inner is the underlying email.Mailer. ConsoleMailer in dev /
	// staging; SMTPMailer in production.
	Inner email.Mailer

	// SentBy is the actor recorded on email_deliveries.sent_by.
	// In a real send this is the lead's person id; the adapter
	// can also accept a zero-value SentBy for the dev seed path
	// (email_deliveries permits sent_by IS NULL).
	//
	// Pulse's InviteService.CreateInvitation does not currently
	// thread its actor down to the Mailer — the adapter therefore
	// defaults SentBy to msg.LeadID-via-DB-lookup is not available
	// at this layer. Production wiring sets SentBy explicitly
	// before each call when it has access to the lead id; the
	// per-request override lives in WithSentBy below.
	SentBy uuid.UUID

	// Logger is where the adapter's own structured logs land. The
	// inner email.Mailer also logs (a redacted line at send time);
	// the adapter adds a "translation" line that records the kind
	// + correlation id for traceability.
	Logger *slog.Logger
}

// NewEmailMailerAdapter wraps an email.Mailer for use as a
// pulse.Mailer.
func NewEmailMailerAdapter(inner email.Mailer) *EmailMailerAdapter {
	return &EmailMailerAdapter{
		Inner:  inner,
		Logger: slog.Default(),
	}
}

// WithSentBy returns a copy of the adapter with SentBy bound to the
// given actor id. Pulse callers that have the lead id in scope set
// this just before calling CreateInvitation:
//
//	adapter := pulseAdapter.WithSentBy(leadID)
//	invSvc.Mailer = adapter
//
// In slice C we keep the bind-on-the-Mailer pattern minimal — the
// outer pulse.InviteService doesn't grow a parameter — but the
// pattern is wart-shaped enough that a follow-up slice may push the
// SentBy through pulse.Message instead.
func (a *EmailMailerAdapter) WithSentBy(actor uuid.UUID) *EmailMailerAdapter {
	cp := *a
	cp.SentBy = actor
	return &cp
}

// AllowsPreviewURL forwards to the inner email.Mailer. The Server's
// pulsePreviewURLAllowed gate is the authoritative production check;
// this keeps the adapter transparent.
func (a *EmailMailerAdapter) AllowsPreviewURL() bool {
	if a.Inner == nil {
		return false
	}
	return a.Inner.AllowsPreviewURL()
}

// Send translates the pulse.Message into an email.Message and hands
// it to the inner mailer. Returns the inner mailer's error verbatim
// (wrapped so the caller can tell the failure came from the email
// layer).
//
// Logged fields:
//   - delivery_kind = "pulse_invite"
//   - invitation_id (the pulse_invitations.id)
//   - redacted_url
//
// Logged fields explicitly NOT present: RawToken, ResponseURL (the
// unredacted form). The inner email.Mailer emits its own line with
// the same redaction discipline.
func (a *EmailMailerAdapter) Send(ctx context.Context, msg Message) error {
	if a.Inner == nil {
		return errors.New("pulse: EmailMailerAdapter.Inner is nil")
	}
	if msg.ResponseURL == "" {
		return errors.New("pulse: EmailMailerAdapter requires ResponseURL")
	}
	if msg.RawToken == "" {
		return errors.New("pulse: EmailMailerAdapter requires RawToken")
	}
	if msg.InvitationID == uuid.Nil {
		return errors.New("pulse: EmailMailerAdapter requires InvitationID")
	}

	digest := sha256.Sum256([]byte(msg.RawToken))

	// Resolve sender precedence: adapter-level override (via
	// WithSentBy) wins; otherwise fall back to msg.LeadID (M5.1
	// slice C populates this on every pulse.InviteService send).
	sentBy := a.SentBy
	if sentBy == uuid.Nil {
		sentBy = msg.LeadID
	}

	emailMsg := email.Message{
		Kind:                 email.KindPulseInvite,
		ToEmail:              msg.ContractorEmail,
		ToPersonID:           msg.ContractorID,
		Subject:              fmt.Sprintf("A short check-in from %s", msg.LeadName),
		PlainBody:            renderPlainPulseEmail(msg),
		HTMLBody:             renderPulseHTML(msg),
		CorrelatedRecordID:   msg.InvitationID,
		CorrelatedRecordType: "pulse_invitations",
		TokenDigest:          digest[:],
		RedactedURL:          redactPulseURL(msg.ResponseURL),
		SentBy:               sentBy,
	}

	logger := a.Logger
	if logger == nil {
		logger = slog.Default()
	}
	// Adapter-level redacted log; no raw URL, no raw token.
	logger.Info("pulse_email_adapter_send",
		slog.String("invitation_id", msg.InvitationID.String()),
		slog.String("redacted_url", emailMsg.RedactedURL),
		slog.String("inner_mailer", a.Inner.Name()),
		slog.Time("expires_at", msg.ExpiresAt),
	)

	_, err := a.Inner.Send(ctx, emailMsg)
	if err != nil {
		return fmt.Errorf("pulse: adapter send: %w", err)
	}
	return nil
}

func renderPulseHTML(msg Message) string {
	greeting := firstName(msg.ContractorName)
	title := fmt.Sprintf("Hi %s — %s sent you a short pulse.", greeting, msg.LeadName)
	lede := "A lightweight check-in from your lead. Your answers are signed, stored encrypted at rest, and visible to your lead."
	var intro string
	if msg.EventLabel != "" && msg.EventDate != nil {
		intro = fmt.Sprintf("%s sent you a quick reflection on %s (%s).", msg.LeadName, msg.EventLabel, msg.EventDate.Format("2006-01-02"))
		title = fmt.Sprintf("Hi %s — a quick reflection from %s.", greeting, msg.LeadName)
	} else {
		intro = fmt.Sprintf("%s sent you a short check-in (%s).", msg.LeadName, msg.TemplateName)
	}
	if strings.TrimSpace(msg.IntroCopy) != "" {
		intro = intro + " " + strings.TrimSpace(msg.IntroCopy)
	}
	return email.RenderBrandedActionHTML(email.BrandedActionEmail{
		Preheader:      fmt.Sprintf("%s sent you a short pulse check-in.", msg.LeadName),
		BrandInitial:   "O",
		BrandName:      "Offsite HR",
		Kicker:         "Pulse check-in",
		Title:          title,
		Lede:           lede,
		SenderInitials: email.Initials(msg.LeadName),
		SenderName:     fmt.Sprintf("%s sent this pulse", msg.LeadName),
		SenderRole:     "Lead · Offsite HR Dashboard",
		Paragraphs: []string{
			intro,
			"Click the button below to open the pulse. The link is single-use and expires automatically. Non-response is not flagged.",
		},
		CTALabel:      "Open your pulse",
		CTAURL:        msg.ResponseURL,
		ExpiresLabel:  msg.ExpiresAt.UTC().Format("Mon, 02 Jan 2006 · 15:04 UTC"),
		FallbackLabel: "If the button doesn't work, paste this URL",
		RowsTitle:     "What to expect —",
		Rows: []email.BrandedActionRow{
			{Number: "01", Title: "A short signed check-in", Description: "The pulse takes under a minute and is attached to your own Offsite profile."},
			{Number: "02", Title: "Visible to your lead", Description: "Your lead can see your response as part of team pulse history."},
			{Number: "03", Title: "No hidden scoring", Description: "Missing or expired pulses are not treated as positive or negative."},
		},
		SecurityTitle: "Didn't expect this?",
		SecurityBody:  "You can ignore the email. The link expires on its own, and Offsite HR will never ask for a password or verification code by email.",
		Signoff:       "Thanks,",
		SignoffName:   firstName(msg.LeadName),
		FooterBrand:   "Offsite HR",
		FooterBody:    "An internal coaching tool for Offsite teams.",
	})
}

// redactPulseURL produces "/pulse/[redacted]" from a full
// "https://app.example/pulse/{token}" URL. Mirrors the
// pulse.redactResponseURL function exactly (last path segment →
// [redacted]) so the redacted URL stored on email_deliveries lines
// up with the existing M3.2a path-redaction tripwire.
//
// Implemented separately so the adapter stays decoupled from the
// pulse.Mailer-internal helper (and so a static tripwire can grep
// for "/pulse/[redacted]" in adapter output without coupling to
// the pulse.Mailer's helper name).
func redactPulseURL(raw string) string {
	if _, err := url.Parse(raw); err != nil {
		return "/pulse/[redacted]"
	}
	cut := raw
	if i := strings.IndexAny(cut, "?#"); i >= 0 {
		cut = cut[:i]
	}
	idx := strings.LastIndex(cut, "/")
	if idx < 0 || idx == len(cut)-1 {
		return raw
	}
	return cut[:idx+1] + "[redacted]"
}
