// Package pulse implements the M3.2a Pulse MVP service.
//
// Scope (M3.2a only):
//   - Schema-backed template / question / invitation / response model.
//   - Lead-side create-invitation path (purpose=pulse_send). Issues a
//     single-use 256-bit token, stores sha256(token) at rest, hands
//     the raw URL to the configured Mailer.
//   - Token-validating contractor submit path (purpose=pulse_submit).
//     Runs as the seeded pulse-token-verifier service principal under
//     a dedicated Postgres role (hr_dashboard_pulse_responder).
//     Single-use: submit consumes the token by flipping
//     responded_at and status='responded' in the same transaction as
//     the response inserts.
//   - Audited lead reads: list-style metric view (purpose=pulse_view,
//     no per-row audit) and per-content free-text body decryption
//     (purpose=pulse_view_content, audited via audit.ReadRecord).
//   - ConsoleMailer — the M3.2a dev / preview "email" channel.
//     Writes the rendered email body to a writer (stdout by default);
//     real SMTP / external provider lives in M3.2b behind the email
//     posture gate.
//
// Five amendments from docs/M3.2-pulse-design.md v1.1 are binding:
//  1. Free-text bodies are visible to the assigned lead as
//     contractor-submitted text only — never converted into a score,
//     sentiment, risk label, or hidden coaching conclusion.
//  2. Tokens are single-use. Multi-use behaviour requires a
//     separate written amendment.
//  3. ConsoleMailer / dev preview URLs are unblocked by this slice;
//     real SMTP / provider integration (M3.2b) remains gated on the
//     email posture file.
//  4. Profile metrics are descriptive only — exhaustive list lives
//     in LoadMetrics. No benchmark / ranking / percentile / health
//     score / performance label / sentiment / risk surface anywhere.
//  5. Event-based invitations require an event_label + event_date,
//     enforced both at the service-input layer and via a DB-level
//     CHECK on pulse_invitations.
package pulse

import (
	"time"

	"github.com/google/uuid"
)

// PulseTokenVerifierPersonID is the deterministic UUID of the service
// principal seeded by migration 020. The /pulse/{token} handler binds
// this as app.actor_id when resolving tokens via the
// hr_dashboard_pulse_responder Postgres role.
var PulseTokenVerifierPersonID = uuid.MustParse("5e7e1ce0-0000-0000-0000-000000000002")

// Cadence maps to the pulse_cadence enum.
type Cadence string

const (
	CadenceWeekly     Cadence = "weekly"
	CadenceMonthly    Cadence = "monthly"
	CadenceEventBased Cadence = "event_based"
)

// QuestionKind maps to the pulse_question_kind enum.
type QuestionKind string

const (
	QuestionKindLikert1to5 QuestionKind = "likert_1_5"
	QuestionKindFreeText   QuestionKind = "free_text"
	QuestionKindYesNo      QuestionKind = "yes_no"
)

// InvitationStatus maps to the pulse_invitation_status enum.
type InvitationStatus string

const (
	StatusSent      InvitationStatus = "sent"
	StatusResponded InvitationStatus = "responded"
	StatusExpired   InvitationStatus = "expired"
	StatusRevoked   InvitationStatus = "revoked"
)

// Template is the lead-side template definition (one of the seeded
// rows in MVP). Authoring UI is deferred.
type Template struct {
	ID         uuid.UUID
	Name       string
	Version    int
	Cadence    Cadence
	Active     bool
	IntroCopy  string
	CreatedAt  time.Time
}

// Question is one question on a template, ordered by Position.
type Question struct {
	ID         uuid.UUID
	TemplateID uuid.UUID
	Position   int
	Prompt     string
	Kind       QuestionKind
	Required   bool
	// Config is the raw JSONB blob (e.g. likert scale labels). The
	// service returns it as raw bytes; the UI renders / interprets.
	Config []byte
}

// CreateInvitationInput is the lead-supplied payload for a new pulse
// invitation. Amendment 5: when Cadence is CadenceEventBased, both
// EventLabel and EventDate are required.
type CreateInvitationInput struct {
	ContractorID  uuid.UUID
	TemplateID    uuid.UUID
	// EventLabel + EventDate are required iff the template's cadence
	// is event_based. The service validates the pair against the
	// template at write time; a DB-level CHECK is the defence-in-depth
	// wall.
	EventLabel string
	EventDate  time.Time

	// RequestID is an optional override for the audit-layer
	// request id (M5.1 slice E). When zero, CreateInvitation mints
	// a fresh uuid (preserves M3.2a behaviour). When set, the
	// caller supplies it — used by the bulk pulse fan-out so all
	// N per-recipient sends share a single batchId returned to the
	// client. The id is bound on each per-recipient tx via
	// set_config('app.request_id', ...); no DB row joins on it
	// today (per design §7.3 — batch identity is observational).
	RequestID uuid.UUID
}

// Invitation is the lead-visible shape of a pulse_invitations row.
// Tokens are NEVER part of this struct — they're handed off to the
// Mailer and never re-surfaced in lead-facing reads.
type Invitation struct {
	ID            uuid.UUID
	ContractorID  uuid.UUID
	LeadID        uuid.UUID
	TemplateID    uuid.UUID
	Cadence       Cadence
	EventLabel    string
	EventDate     time.Time
	SentAt        time.Time
	ExpiresAt     time.Time
	RespondedAt   *time.Time
	Status        InvitationStatus
	Redacted      bool
}

// CreateInvitationResult is what InviteService.CreateInvitation
// returns. PreviewURL is non-empty only in non-production environments
// AND when the configured Mailer is the ConsoleMailer (Amendment 3 +
// the M3.2a.5 token-leak hardening pass).
type CreateInvitationResult struct {
	Invitation Invitation
	// PreviewURL is the contractor-facing /pulse/{token} URL. Set only
	// when the API caller is allowed to receive it (non-production,
	// ConsoleMailer wired). Empty in all other cases — the contractor
	// receives the URL via the configured Mailer instead.
	PreviewURL string
}

// SubmittedAnswer is one piece of a contractor's submit payload.
// Exactly one of IntValue / BoolValue / FreeText is populated; the
// service validates it against the question's kind.
type SubmittedAnswer struct {
	QuestionID uuid.UUID
	IntValue   *int    // likert_1_5
	BoolValue  *bool   // yes_no
	FreeText   *string // free_text
}

// SubmitResult is what RespondService.Submit returns. SubmittedAt
// is the timestamp the responded_at column was set to (and the
// submitted_at on the response rows).
type SubmitResult struct {
	InvitationID uuid.UUID
	SubmittedAt  time.Time
	AnswerCount  int
}

// AnswerView is the read-side per-question shape for a lead reading
// an invitation's responses. FreeTextPlaintext is empty under
// purpose=pulse_view (metric / list view); the audited
// pulse_view_content path populates it for one row at a time.
type AnswerView struct {
	ID             uuid.UUID
	QuestionID     uuid.UUID
	QuestionPrompt string
	QuestionKind   QuestionKind
	IntValue       *int
	BoolValue      *bool
	// HasFreeText is true when the underlying row has a non-NULL
	// value_encrypted blob. The lead can request the verbatim text
	// via the pulse_view_content endpoint, which audits the read.
	HasFreeText       bool
	FreeTextPlaintext string
	SubmittedAt       time.Time
	Redacted          bool
}

// InvitationView is the lead-facing list / detail shape. The
// contractor's free-text answers are previewed only after an
// audited content read.
type InvitationView struct {
	Invitation
	TemplateName string
	Answers      []AnswerView
}

// Metrics is the EXHAUSTIVE descriptive metrics shape returned to the
// lead UI by LoadMetrics (Amendment 4). Any field added here that
// crosses from descriptive into evaluative requires a separate
// amendment to the design doc; a tripwire test on the API JSON shape
// asserts the field list at the HTTP boundary.
//
// Fields:
//   - LatestAverageRating: mean of the most recent responded
//     invitation's likert answers, one decimal. Nil when no
//     responded invitations exist or none have likert answers.
//   - ResponseRate: a participation indicator over the last 90 days
//     (Responded / Sent). Never displayed as a coloured threshold;
//     never weighted as a performance signal.
//   - TrendSeries: chronologically ordered list (oldest first) of
//     each invitation's average likert score. Used to draw a
//     sparkline. Up to 8 entries. No moving average / smoothing.
//   - LatestFreeText: verbatim free-text answers from the most
//     recent responded invitation (already decrypted via
//     pulse_view_content). Empty when there is no responded
//     invitation or it had no free-text answers.
//   - EventFeedback: event-based responded invitations, separated
//     so they don't pollute the weekly trend.
//
// Fields explicitly NOT present here (Amendment 4):
//   - HealthScore / EngagementScore / WellbeingScore.
//   - RiskLabel / Sentiment / Tone.
//   - PerformanceLabel / Rank / Percentile.
//   - Benchmark / CohortAverage / TeamAverage.
//   - Any field implying a verdict.
type Metrics struct {
	LatestAverageRating *float64
	ResponseRate        ResponseRate
	TrendSeries         []TrendPoint
	LatestFreeText      []FreeTextEntry
	EventFeedback       []EventFeedbackEntry
}

// ResponseRate is the participation indicator. Numerator and
// Denominator are surfaced separately so the UI can render the raw
// "6/8" rather than a percentage (which invites colour-banding).
type ResponseRate struct {
	Responded int
	Sent      int
	WindowDays int
}

// TrendPoint is one observation in the trend series.
type TrendPoint struct {
	InvitationID  uuid.UUID
	SubmittedAt   time.Time
	AverageRating float64
}

// FreeTextEntry is one verbatim free-text answer in the latest-
// submitted invitation. Audited reads only.
type FreeTextEntry struct {
	AnswerID       uuid.UUID
	QuestionPrompt string
	Body           string
	SubmittedAt    time.Time
}

// EventFeedbackEntry is one event-based invitation's verbatim free-
// text answers. EventLabel + EventDate come from the invitation row.
type EventFeedbackEntry struct {
	InvitationID uuid.UUID
	EventLabel   string
	EventDate    time.Time
	SubmittedAt  time.Time
	FreeText     []FreeTextEntry
}
