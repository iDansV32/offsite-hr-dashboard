package pulse

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrInvalidInvitationInput is returned for shape problems caught by
// the service-level validation (missing event fields, unknown
// template, lead not assigned to the contractor surfaced uniformly
// as not-found). The API maps it to 400 except for the
// not-assigned case, which collapses to 404.
var ErrInvalidInvitationInput = errors.New("pulse: invalid invitation input")

// ErrNotAssignedContractor is returned when the lead has no active
// relationship to the contractor. The API caller maps this to a
// uniform 404 so the lead cannot probe the contractor list via the
// pulse send endpoint.
var ErrNotAssignedContractor = errors.New("pulse: contractor not in lead's active roster")

// InviteService is the lead-side pulse-send service. Wraps the
// pulse_invitations INSERT in a tx bound to (actor=lead,
// purpose=pulse_send), hashes a freshly generated token, and hands
// the raw URL off to the configured Mailer in the same call (failing
// the whole thing if delivery fails — so we never persist an
// invitation we couldn't deliver, which would silently expire).
type InviteService struct {
	// AppPool is the hr_dashboard_app pool; the RLS policy
	// pulse_invitations_lead_insert gates writes under
	// purpose=pulse_send.
	AppPool *pgxpool.Pool

	// Mailer dispatches the contractor URL. ConsoleMailer in M3.2a;
	// SMTPMailer in M3.2b.
	Mailer Mailer

	// BaseURL is the public origin under which the responder surface
	// is served, e.g. "http://127.0.0.1:8090" for local dev. The
	// constructed contractor URL is BaseURL + "/pulse/" + rawToken.
	// MUST NOT have a trailing slash; the service trims one
	// defensively.
	BaseURL string

	// AllowPreviewURL is the runtime gate on whether the service
	// returns the contractor URL back to the caller in the API
	// response. The Server is responsible for setting this false
	// in production (HR_ENV=production/prod) regardless of the
	// Mailer wired; see Server.pulsePreviewURLAllowed.
	AllowPreviewURL bool

	// DefaultExpiries is the cadence -> default invitation lifetime
	// map. Service default: weekly=7d, monthly=14d, event_based=30d.
	// Tests may override.
	DefaultExpiries map[Cadence]time.Duration
}

// NewInviteService returns an InviteService with default expiries.
func NewInviteService(appPool *pgxpool.Pool, mailer Mailer, baseURL string, allowPreviewURL bool) *InviteService {
	return &InviteService{
		AppPool:         appPool,
		Mailer:          mailer,
		BaseURL:         strings.TrimRight(baseURL, "/"),
		AllowPreviewURL: allowPreviewURL,
		DefaultExpiries: map[Cadence]time.Duration{
			CadenceWeekly:     7 * 24 * time.Hour,
			CadenceMonthly:    14 * 24 * time.Hour,
			CadenceEventBased: 30 * 24 * time.Hour,
		},
	}
}

// CreateInvitation issues a single-use token, stores its sha256
// digest on a new pulse_invitations row, and dispatches the raw
// URL to the Mailer. Returns CreateInvitationResult; PreviewURL is
// populated only when AllowPreviewURL is true AND
// Mailer.AllowsPreviewURL() is true.
func (s *InviteService) CreateInvitation(
	ctx context.Context,
	leadID uuid.UUID,
	in CreateInvitationInput,
) (CreateInvitationResult, error) {
	if s.AppPool == nil {
		return CreateInvitationResult{}, errors.New("pulse: InviteService.AppPool is nil")
	}
	if s.Mailer == nil {
		return CreateInvitationResult{}, errors.New("pulse: InviteService.Mailer is nil")
	}
	if s.BaseURL == "" {
		return CreateInvitationResult{}, errors.New("pulse: InviteService.BaseURL is empty")
	}
	if leadID == uuid.Nil || in.ContractorID == uuid.Nil || in.TemplateID == uuid.Nil {
		return CreateInvitationResult{}, fmt.Errorf("%w: leadID, ContractorID, TemplateID required", ErrInvalidInvitationInput)
	}

	rawToken, digest, err := newRawToken()
	if err != nil {
		return CreateInvitationResult{}, fmt.Errorf("pulse: generate token: %w", err)
	}

	now := time.Now().UTC()
	var (
		out          CreateInvitationResult
		mailerMsg    Message
		expiry       time.Duration
		eventLabelDB any
		eventDateDB  any
	)

	// M5.1 slice E — accept a caller-supplied request_id so the
	// bulk pulse fan-out can stamp all N recipients with one batch
	// id. Falls back to a fresh uuid when zero (existing M3.2a
	// behaviour).
	requestID := in.RequestID
	if requestID == uuid.Nil {
		requestID = uuid.New()
	}
	err = runTx(ctx, s.AppPool, leadID, "pulse_send", requestID, func(tx pgx.Tx) error {
		// Load the template + contractor + lead in the same tx so
		// the policy join (relationship to contractor) is evaluated
		// against the same snapshot the INSERT will use.
		var (
			tmpl        Template
			contractor  string
			contractorE string
			leadName    string
		)
		err := tx.QueryRow(ctx, `
			SELECT id, name, version, cadence::text, active, intro_copy, created_at
			FROM pulse_templates WHERE id = $1`, in.TemplateID,
		).Scan(&tmpl.ID, &tmpl.Name, &tmpl.Version, &tmpl.Cadence,
			&tmpl.Active, &tmpl.IntroCopy, &tmpl.CreatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: template not found", ErrInvalidInvitationInput)
		}
		if err != nil {
			return fmt.Errorf("load template: %w", err)
		}
		if !tmpl.Active {
			return fmt.Errorf("%w: template inactive", ErrInvalidInvitationInput)
		}

		// Validate the event fields against the template cadence.
		// Amendment 5: event_based requires both event_label +
		// event_date; non-event cadences must have neither.
		eventLabelTrim := strings.TrimSpace(in.EventLabel)
		switch tmpl.Cadence {
		case CadenceEventBased:
			if eventLabelTrim == "" {
				return fmt.Errorf("%w: event_based template requires event_label", ErrInvalidInvitationInput)
			}
			if in.EventDate.IsZero() {
				return fmt.Errorf("%w: event_based template requires event_date", ErrInvalidInvitationInput)
			}
			eventLabelDB = eventLabelTrim
			eventDateDB = in.EventDate
		default:
			if eventLabelTrim != "" || !in.EventDate.IsZero() {
				return fmt.Errorf("%w: non-event template must have no event_label/event_date", ErrInvalidInvitationInput)
			}
			eventLabelDB = nil
			eventDateDB = nil
		}

		// Load contractor + lead names (for the mailer payload). The
		// RLS people_app_select policy is permissive so this is
		// safe; the actual visibility gate is the relationship
		// EXISTS in the INSERT WITH CHECK.
		err = tx.QueryRow(ctx,
			`SELECT display_name, COALESCE(email, '') FROM people WHERE id = $1`,
			in.ContractorID,
		).Scan(&contractor, &contractorE)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: contractor not found", ErrInvalidInvitationInput)
		}
		if err != nil {
			return fmt.Errorf("load contractor: %w", err)
		}
		err = tx.QueryRow(ctx,
			`SELECT display_name FROM people WHERE id = $1`, leadID,
		).Scan(&leadName)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: lead not found", ErrInvalidInvitationInput)
		}
		if err != nil {
			return fmt.Errorf("load lead: %w", err)
		}

		expiry = s.DefaultExpiries[tmpl.Cadence]
		if expiry == 0 {
			expiry = 7 * 24 * time.Hour // safety default
		}
		expiresAt := now.Add(expiry)

		// Insert the invitation. RLS WITH CHECK confirms (lead
		// actor + relationship + active template); a relationship
		// gap surfaces as a "RLS check failed" error which we map
		// to ErrNotAssignedContractor below.
		var inv Invitation
		err = tx.QueryRow(ctx, `
			INSERT INTO pulse_invitations
				(person_id, lead_id, template_id, cadence,
				 event_label, event_date,
				 token_hash, sent_at, expires_at, status)
			VALUES ($1, $2, $3, $4::pulse_cadence,
			        $5, $6,
			        $7, $8, $9, 'sent')
			RETURNING id, person_id, lead_id, template_id,
			          cadence::text,
			          COALESCE(event_label, ''),
			          COALESCE(event_date, '0001-01-01'::date),
			          sent_at, expires_at, responded_at, status::text`,
			in.ContractorID, leadID, in.TemplateID, string(tmpl.Cadence),
			eventLabelDB, eventDateDB,
			digest, now, expiresAt,
		).Scan(&inv.ID, &inv.ContractorID, &inv.LeadID, &inv.TemplateID,
			&inv.Cadence,
			&inv.EventLabel, &inv.EventDate,
			&inv.SentAt, &inv.ExpiresAt, &inv.RespondedAt, &inv.Status)
		if err != nil {
			// Map the RLS / CHECK failures into typed errors. RLS
			// WITH CHECK violation surfaces as a 42501 / generic
			// "new row violates row-level security policy" message;
			// we treat it as "contractor not in this lead's roster"
			// (the only WITH CHECK that can plausibly fail at this
			// point for a well-shaped input).
			if isRLSViolation(err) {
				return ErrNotAssignedContractor
			}
			return fmt.Errorf("insert invitation: %w", err)
		}
		out.Invitation = inv

		// Build the contractor-facing URL. Path is /pulse/{token}.
		// We url.PathEscape to be safe even though the token is
		// already URL-safe base64.
		contractorURL := s.BaseURL + "/pulse/" + url.PathEscape(rawToken)

		var eventDatePtr *time.Time
		if !in.EventDate.IsZero() {
			et := in.EventDate
			eventDatePtr = &et
		}
		mailerMsg = Message{
			InvitationID:    inv.ID,
			ContractorID:    in.ContractorID,
			ContractorName:  contractor,
			ContractorEmail: contractorE,
			LeadID:          leadID,
			LeadName:        leadName,
			TemplateName:    tmpl.Name,
			IntroCopy:       tmpl.IntroCopy,
			EventLabel:      eventLabelTrim,
			EventDate:       eventDatePtr,
			ExpiresAt:       inv.ExpiresAt,
			RawToken:        rawToken,
			ResponseURL:     contractorURL,
		}

		// Hand off to the mailer inside the tx. If delivery fails,
		// the tx rolls back and the invitation is never persisted —
		// preventing silent "sent but undeliverable" rows.
		if err := s.Mailer.Send(ctx, mailerMsg); err != nil {
			return fmt.Errorf("mailer send: %w", err)
		}
		return nil
	})
	if err != nil {
		return CreateInvitationResult{}, err
	}

	if s.AllowPreviewURL && s.Mailer.AllowsPreviewURL() {
		out.PreviewURL = mailerMsg.ResponseURL
	}
	return out, nil
}

// isRLSViolation matches the "new row violates row-level security
// policy" error code from pgx. We rely on the SQLSTATE rather than
// the message string so wording changes in pg don't break us.
func isRLSViolation(err error) bool {
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		// 42501 = insufficient_privilege (RLS WITH CHECK violation
		// surfaces this in PG 16).
		return pgErr.SQLState() == "42501"
	}
	return false
}
