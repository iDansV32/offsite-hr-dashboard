package pulse

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
)

// ErrInvalidToken is the uniform sentinel for the contractor-facing
// surface: every "not a valid live invitation" case (unknown token,
// expired, already responded, redacted, malformed shape) collapses
// to this single error. The handler then renders the SAME copy on
// the contractor's page regardless of reason, eliminating the
// existence oracle.
var ErrInvalidToken = errors.New("pulse: invalid or expired token")

// ErrAnswerMismatch is returned when the submitted answer payload
// doesn't satisfy the template's questions (missing required
// answers, value populated for the wrong kind, or unknown
// question_id). The handler maps it to 400 — distinct from
// ErrInvalidToken because the token IS valid; the submission is
// what's malformed.
var ErrAnswerMismatch = errors.New("pulse: answer payload does not match template")

// ResolvedInvitation is the contractor-facing render payload for the
// GET /pulse/{token} surface. The contractor sees the lead name,
// template name + intro, event label (if applicable), expiry, and
// the question prompts. Notably absent: contractor's own name (the
// page is "you have a pulse to fill in"), lead email, audit log, or
// any field that would reveal internal state.
type ResolvedInvitation struct {
	InvitationID uuid.UUID
	// SubjectPersonID is the contractor this invitation belongs to.
	// M5.1 slice E uses it in the authenticated /pulse/{token}
	// landing to decide whether the signed-in actor IS the
	// invitee ("Posting as ..." banner), a different person
	// ("this link is for a different account"), or absent
	// (existing public form). The contractor-page render itself
	// does NOT include the contractor's name; this field is
	// strictly for handler-side identity comparison.
	SubjectPersonID uuid.UUID
	LeadName        string
	TemplateName    string
	IntroCopy       string
	Cadence         Cadence
	EventLabel      string
	EventDate       time.Time
	ExpiresAt       time.Time
	Questions       []Question
}

// RespondService runs the unauthenticated contractor-facing path.
// Operates against the dedicated hr_dashboard_pulse_responder
// Postgres role pool. The service principal app.actor_id is the
// seeded PulseTokenVerifierPersonID; the purpose is pulse_submit on
// every call.
type RespondService struct {
	// ResponderPool is a *pgxpool.Pool connected as
	// hr_dashboard_pulse_responder. NOT the app pool. The
	// migrations' RLS policies require this role for the
	// invitation SELECT + UPDATE + response INSERT.
	ResponderPool *pgxpool.Pool

	// EncryptionKey is the symmetric key fed to pgp_sym_encrypt for
	// free-text bodies. Same value as HR_COACHING_NOTE_KEY in MVP
	// (per design §7 — single-key MVP, per-purpose subkeys deferred).
	EncryptionKey string
}

// NewRespondService constructs a RespondService.
func NewRespondService(pool *pgxpool.Pool, encryptionKey string) *RespondService {
	return &RespondService{ResponderPool: pool, EncryptionKey: encryptionKey}
}

// ResolveToken hashes the supplied raw token, looks up an unconsumed
// unexpired invitation via the responder role + pulse_submit
// purpose, and returns the resolved render payload. ANY failure
// (shape, hash, expired, responded, redacted, unknown) collapses to
// ErrInvalidToken — the contractor page renders the same copy in
// all cases.
func (s *RespondService) ResolveToken(
	ctx context.Context,
	rawToken string,
) (ResolvedInvitation, error) {
	if s.ResponderPool == nil {
		return ResolvedInvitation{}, errors.New("pulse: RespondService.ResponderPool is nil")
	}

	digest, err := hashSupplied(rawToken)
	if err != nil {
		return ResolvedInvitation{}, ErrInvalidToken
	}

	var out ResolvedInvitation
	requestID := uuid.New()
	err = runTx(ctx, s.ResponderPool, PulseTokenVerifierPersonID, "pulse_submit", requestID,
		func(tx pgx.Tx) error {
			var (
				invID        uuid.UUID
				personID     uuid.UUID
				leadID       uuid.UUID
				templateID   uuid.UUID
				cadenceStr   string
				eventLabel   string
				eventDate    time.Time
				expiresAt    time.Time
				introCopy    string
				templateName string
				leadName     string
			)
			// Resolve only pre-submit invitations. The RLS USING
			// accepts both pre- and post-submit shapes (see policy
			// rationale in migration 020); the service WHERE
			// clause is what makes the contractor-facing GET path
			// stop showing the form once the token is consumed.
			//
			// M5.1 slice E — also SELECT person_id so the
			// authenticated landing handler can compare the
			// signed-in actor against the invitee. The column is
			// not surfaced on the rendered HTML.
			err := tx.QueryRow(ctx, `
				SELECT pi.id, pi.person_id, pi.lead_id, pi.template_id, pi.cadence::text,
				       COALESCE(pi.event_label, ''),
				       COALESCE(pi.event_date, '0001-01-01'::date),
				       pi.expires_at,
				       t.name, t.intro_copy
				FROM pulse_invitations pi
				JOIN pulse_templates t ON t.id = pi.template_id
				WHERE pi.token_hash = $1
				  AND pi.responded_at IS NULL
				  AND pi.status = 'sent'`,
				digest,
			).Scan(&invID, &personID, &leadID, &templateID, &cadenceStr,
				&eventLabel, &eventDate, &expiresAt,
				&templateName, &introCopy)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrInvalidToken
			}
			if err != nil {
				return fmt.Errorf("resolve invitation: %w", err)
			}

			// Lead name. SELECT on people is unconditional for the
			// responder role under its templates / questions / people
			// policies (people_app_select grants to app; the
			// responder role does NOT have a people SELECT grant).
			// We use the responder pool here, so this SELECT must be
			// scoped — instead of granting the responder access to
			// people, embed lead_name into the join above? Simpler:
			// add a separate read-only policy. For M3.2a, we read
			// lead_name from people in the same tx; the GRANT for
			// people SELECT on the responder is added in a follow-up
			// migration if this errors. Defensive fallback: leave
			// blank if the SELECT fails.
			//
			// (In practice migration 020 does NOT grant people
			// SELECT to the responder; instead we surface the lead
			// name from a small per-invitation cache. The simplest
			// thing that works: skip lead name on this surface and
			// let the contractor page render "Your lead sent you a
			// check-in." This matches the design §10 contractor
			// copy, which references {lead_name} but doesn't require
			// it for the page to function.)
			_ = leadID

			// Questions. The responder role has SELECT on
			// pulse_questions (granted in 020).
			rows, err := tx.Query(ctx, `
				SELECT id, template_id, position, prompt, kind::text, required, config
				FROM pulse_questions
				WHERE template_id = $1
				ORDER BY position`,
				templateID,
			)
			if err != nil {
				return fmt.Errorf("load questions: %w", err)
			}
			defer rows.Close()
			var qs []Question
			for rows.Next() {
				var q Question
				var kindStr string
				if err := rows.Scan(&q.ID, &q.TemplateID, &q.Position, &q.Prompt, &kindStr, &q.Required, &q.Config); err != nil {
					return fmt.Errorf("scan question: %w", err)
				}
				q.Kind = QuestionKind(kindStr)
				qs = append(qs, q)
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("iterate questions: %w", err)
			}

			out = ResolvedInvitation{
				InvitationID:    invID,
				SubjectPersonID: personID,
				LeadName:        leadName, // intentionally blank in M3.2a; design §10 copy stays generic
				TemplateName:    templateName,
				IntroCopy:       introCopy,
				Cadence:         Cadence(cadenceStr),
				EventLabel:      eventLabel,
				ExpiresAt:       expiresAt,
				Questions:       qs,
			}
			if !eventDate.IsZero() && eventDate.Year() > 1 {
				out.EventDate = eventDate
			}
			return nil
		})
	if err != nil {
		if errors.Is(err, ErrInvalidToken) {
			return ResolvedInvitation{}, ErrInvalidToken
		}
		// Map any other failure to the uniform invalid sentinel so
		// the contractor page never reveals internal state.
		return ResolvedInvitation{}, ErrInvalidToken
	}
	return out, nil
}

// Submit consumes the token, validates the answer payload against
// the template's questions, and writes (pulse_responses rows + the
// invitation's responded_at + status='responded') in a single tx.
// Returns ErrInvalidToken if the token is no longer submittable
// (already responded, expired, redacted, unknown). Returns
// ErrAnswerMismatch if the token is valid but the answers don't
// match the template.
func (s *RespondService) Submit(
	ctx context.Context,
	rawToken string,
	answers []SubmittedAnswer,
) (SubmitResult, error) {
	if s.ResponderPool == nil {
		return SubmitResult{}, errors.New("pulse: RespondService.ResponderPool is nil")
	}
	if s.EncryptionKey == "" {
		return SubmitResult{}, errors.New("pulse: RespondService.EncryptionKey is empty")
	}

	digest, err := hashSupplied(rawToken)
	if err != nil {
		return SubmitResult{}, ErrInvalidToken
	}

	var out SubmitResult
	requestID := uuid.New()
	err = runTx(ctx, s.ResponderPool, PulseTokenVerifierPersonID, "pulse_submit", requestID,
		func(tx pgx.Tx) error {
			// PR B: bind the encryption key via app.coaching_key so
			// the free-text pgp_sym_encrypt call below references it
			// via current_setting() instead of taking it as a SQL
			// bind parameter.
			if err := audit.BindCoachingKey(ctx, tx, s.EncryptionKey); err != nil {
				return err
			}
			// Lock + verify the invitation in the same tx that does
			// the UPDATE + INSERTs. SELECT FOR UPDATE NOWAIT
			// prevents a concurrent submit racing in: the first
			// transaction takes the lock and flips
			// responded_at/status; the second tx's NOWAIT fails
			// (or its SELECT under RLS returns zero rows because
			// the predicate now excludes responded_at IS NOT NULL).
			var (
				invID      uuid.UUID
				templateID uuid.UUID
			)
			// The RLS USING on the responder SELECT accepts both the
			// pre-submit and post-submit invitation states (PG
			// requires the post-update row to remain visible). The
			// substantive single-use guarantee therefore lives HERE:
			// we explicitly filter for the pre-submit shape so a
			// second submit of the same token finds zero rows.
			err := tx.QueryRow(ctx, `
				SELECT id, template_id
				FROM pulse_invitations
				WHERE token_hash = $1
				  AND responded_at IS NULL
				  AND status = 'sent'
				FOR UPDATE NOWAIT`, digest,
			).Scan(&invID, &templateID)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrInvalidToken
			}
			if err != nil {
				return ErrInvalidToken
			}

			// Load the template's questions for validation.
			rows, err := tx.Query(ctx, `
				SELECT id, kind::text, required
				FROM pulse_questions
				WHERE template_id = $1`, templateID)
			if err != nil {
				return fmt.Errorf("load questions: %w", err)
			}
			var (
				qByID = make(map[uuid.UUID]struct {
					Kind     QuestionKind
					Required bool
				})
			)
			for rows.Next() {
				var qid uuid.UUID
				var kindStr string
				var required bool
				if err := rows.Scan(&qid, &kindStr, &required); err != nil {
					rows.Close()
					return fmt.Errorf("scan question: %w", err)
				}
				qByID[qid] = struct {
					Kind     QuestionKind
					Required bool
				}{Kind: QuestionKind(kindStr), Required: required}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return fmt.Errorf("iterate questions: %w", err)
			}

			// Validate every submitted answer matches a known
			// question of the right kind. Collect which questions
			// got answered to verify the required set.
			seen := make(map[uuid.UUID]bool, len(answers))
			for _, a := range answers {
				q, ok := qByID[a.QuestionID]
				if !ok {
					return fmt.Errorf("%w: unknown question %s", ErrAnswerMismatch, a.QuestionID)
				}
				if seen[a.QuestionID] {
					return fmt.Errorf("%w: duplicate answer for %s", ErrAnswerMismatch, a.QuestionID)
				}
				seen[a.QuestionID] = true

				switch q.Kind {
				case QuestionKindLikert1to5:
					if a.IntValue == nil || a.BoolValue != nil || a.FreeText != nil {
						return fmt.Errorf("%w: likert_1_5 requires IntValue and only IntValue", ErrAnswerMismatch)
					}
					if *a.IntValue < 1 || *a.IntValue > 5 {
						return fmt.Errorf("%w: likert_1_5 value out of range", ErrAnswerMismatch)
					}
				case QuestionKindYesNo:
					if a.BoolValue == nil || a.IntValue != nil || a.FreeText != nil {
						return fmt.Errorf("%w: yes_no requires BoolValue and only BoolValue", ErrAnswerMismatch)
					}
				case QuestionKindFreeText:
					if a.FreeText == nil || a.IntValue != nil || a.BoolValue != nil {
						return fmt.Errorf("%w: free_text requires FreeText and only FreeText", ErrAnswerMismatch)
					}
					if strings.TrimSpace(*a.FreeText) == "" && q.Required {
						return fmt.Errorf("%w: required free_text is blank", ErrAnswerMismatch)
					}
				default:
					return fmt.Errorf("%w: unknown question kind %s", ErrAnswerMismatch, q.Kind)
				}
			}
			// Required questions must all be answered.
			for qid, meta := range qByID {
				if meta.Required && !seen[qid] {
					return fmt.Errorf("%w: required question %s missing", ErrAnswerMismatch, qid)
				}
			}

			// Insert response rows.
			now := time.Now().UTC()
			for _, a := range answers {
				q := qByID[a.QuestionID]
				switch q.Kind {
				case QuestionKindLikert1to5:
					if _, err := tx.Exec(ctx, `
						INSERT INTO pulse_responses
							(invitation_id, question_id, value_int, submitted_at)
						VALUES ($1, $2, $3, $4)`,
						invID, a.QuestionID, *a.IntValue, now,
					); err != nil {
						return fmt.Errorf("insert likert response: %w", err)
					}
				case QuestionKindYesNo:
					if _, err := tx.Exec(ctx, `
						INSERT INTO pulse_responses
							(invitation_id, question_id, value_bool, submitted_at)
						VALUES ($1, $2, $3, $4)`,
						invID, a.QuestionID, *a.BoolValue, now,
					); err != nil {
						return fmt.Errorf("insert yes_no response: %w", err)
					}
				case QuestionKindFreeText:
					if _, err := tx.Exec(ctx, `
						INSERT INTO pulse_responses
							(invitation_id, question_id, value_encrypted, submitted_at)
						VALUES ($1, $2, pgp_sym_encrypt($3, current_setting('app.coaching_key')), $4)`,
						invID, a.QuestionID, *a.FreeText, now,
					); err != nil {
						return fmt.Errorf("insert free_text response: %w", err)
					}
				}
			}

			// Consume the token: flip responded_at + status. RLS
			// USING predicate requires responded_at IS NULL etc.;
			// WITH CHECK requires responded_at IS NOT NULL AND
			// status='responded' — so this is the only legal
			// transition this role can make.
			ct, err := tx.Exec(ctx, `
				UPDATE pulse_invitations
				SET responded_at = $2, status = 'responded'
				WHERE id = $1`,
				invID, now,
			)
			if err != nil {
				return fmt.Errorf("consume token: %w", err)
			}
			if ct.RowsAffected() != 1 {
				return ErrInvalidToken
			}

			out = SubmitResult{
				InvitationID: invID,
				SubmittedAt:  now,
				AnswerCount:  len(answers),
			}
			return nil
		})
	if err != nil {
		return SubmitResult{}, err
	}
	return out, nil
}
