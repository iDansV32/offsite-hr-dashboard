package pulse

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
)

// ErrNotFound is the uniform-shape error a lead receives when the
// requested invitation / response is not visible to them. The HTTP
// boundary maps it to 404. Per the design v1.1 §10, denies never
// reveal whether the row exists.
var ErrNotFound = errors.New("pulse: not found or access denied")

// ReadService is the lead-side audited read surface.
type ReadService struct {
	// AppPool is the hr_dashboard_app pool. List queries run under
	// purpose=pulse_view (no per-row audit, mirrors meeting list).
	// Per-content reads run under pulse_view_content + audit.ReadRecord.
	AppPool *pgxpool.Pool

	// EncryptionKey is the symmetric key for pgp_sym_decrypt on
	// value_encrypted bodies. Same value used by the responder for
	// pgp_sym_encrypt on submit.
	EncryptionKey string
}

// NewReadService constructs a ReadService.
func NewReadService(appPool *pgxpool.Pool, encryptionKey string) *ReadService {
	return &ReadService{AppPool: appPool, EncryptionKey: encryptionKey}
}

// ListInvitationsForContractor lists all pulse invitations a lead has
// visibility on for a given contractor, ordered most-recent first.
// Each row carries the cleartext metadata + a HasFreeText flag per
// answer (so the UI knows to surface the audited "view free text"
// affordance). Free-text bodies are NOT decrypted here.
//
// No per-row audit: mirrors the meetings list / sources list shape.
// (Pulse responses ARE per-record audited at content-read time via
// ReadFreeText.)
func (s *ReadService) ListInvitationsForContractor(
	ctx context.Context,
	leadID, contractorID uuid.UUID,
) ([]InvitationView, error) {
	if s.AppPool == nil {
		return nil, errors.New("pulse: ReadService.AppPool is nil")
	}
	if leadID == uuid.Nil || contractorID == uuid.Nil {
		return nil, errors.New("pulse: ListInvitationsForContractor requires leadID + contractorID")
	}

	var out []InvitationView
	requestID := uuid.New()
	err := runTx(ctx, s.AppPool, leadID, "pulse_view", requestID, func(tx pgx.Tx) error {
		// Build the invitation list. RLS pulse_invitations_lead_select
		// constrains to invitations whose contractor is in this
		// lead's active roster.
		rows, err := tx.Query(ctx, `
			SELECT pi.id, pi.person_id, pi.lead_id, pi.template_id,
			       pi.cadence::text,
			       COALESCE(pi.event_label, ''),
			       COALESCE(pi.event_date, '0001-01-01'::date),
			       pi.sent_at, pi.expires_at, pi.responded_at, pi.status::text,
			       t.name
			FROM pulse_invitations pi
			JOIN pulse_templates t ON t.id = pi.template_id
			WHERE pi.person_id = $1
			ORDER BY pi.sent_at DESC`,
			contractorID,
		)
		if err != nil {
			return fmt.Errorf("list invitations: %w", err)
		}
		var invs []InvitationView
		for rows.Next() {
			var v InvitationView
			var eventDate time.Time
			if err := rows.Scan(&v.ID, &v.ContractorID, &v.LeadID, &v.TemplateID,
				&v.Cadence,
				&v.EventLabel, &eventDate,
				&v.SentAt, &v.ExpiresAt, &v.RespondedAt, &v.Status,
				&v.TemplateName); err != nil {
				rows.Close()
				return fmt.Errorf("scan invitation: %w", err)
			}
			if !eventDate.IsZero() && eventDate.Year() > 1 {
				v.EventDate = eventDate
			}
			invs = append(invs, v)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate invitations: %w", err)
		}

		// For each responded invitation, load the per-question
		// answer metadata (no decrypted body — that flows through
		// the audited per-content endpoint).
		for i := range invs {
			ans, err := loadAnswersMetadata(ctx, tx, invs[i].ID)
			if err != nil {
				return err
			}
			invs[i].Answers = ans
		}
		out = invs
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// loadAnswersMetadata returns the per-question answer rows for an
// invitation, with cleartext values populated and HasFreeText set
// based on whether value_encrypted is non-NULL. The free-text body
// itself stays in the DB; the lead reads it via ReadFreeText.
func loadAnswersMetadata(
	ctx context.Context,
	tx pgx.Tx,
	invitationID uuid.UUID,
) ([]AnswerView, error) {
	rows, err := tx.Query(ctx, `
		SELECT r.id, q.id, q.prompt, q.kind::text, q.position,
		       r.value_int, r.value_bool,
		       (r.value_encrypted IS NOT NULL) AS has_free_text,
		       r.submitted_at,
		       r.redacted_at IS NOT NULL AS redacted
		FROM pulse_responses r
		JOIN pulse_questions q ON q.id = r.question_id
		WHERE r.invitation_id = $1
		ORDER BY q.position`, invitationID)
	if err != nil {
		return nil, fmt.Errorf("load answers: %w", err)
	}
	defer rows.Close()
	var out []AnswerView
	for rows.Next() {
		var a AnswerView
		var kindStr string
		var position int
		if err := rows.Scan(&a.ID, &a.QuestionID, &a.QuestionPrompt, &kindStr, &position,
			&a.IntValue, &a.BoolValue, &a.HasFreeText, &a.SubmittedAt, &a.Redacted); err != nil {
			return nil, fmt.Errorf("scan answer: %w", err)
		}
		_ = position // ORDER BY q.position already handles ordering
		a.QuestionKind = QuestionKind(kindStr)
		out = append(out, a)
	}
	return out, rows.Err()
}

// ReadFreeText performs an audited decryption of a single free-text
// response. Lands two audit rows (authorization + delivery) via
// audit.ReadRecord with purpose=pulse_view_content and
// record_type='pulse'.
//
// Returns the verbatim text; the lead UI shows it under an expanded
// chip. ErrNotFound for any deny.
func (s *ReadService) ReadFreeText(
	ctx context.Context,
	leadID, responseID uuid.UUID,
) (string, audit.Decision, error) {
	if s.AppPool == nil {
		return "", "", errors.New("pulse: ReadService.AppPool is nil")
	}
	if s.EncryptionKey == "" {
		return "", "", errors.New("pulse: ReadService.EncryptionKey is empty")
	}
	if leadID == uuid.Nil || responseID == uuid.Nil {
		return "", "", errors.New("pulse: ReadFreeText requires leadID + responseID")
	}

	var (
		invitationID uuid.UUID
		subjectID    uuid.UUID
		bodyHolder   string
		found        bool
	)

	decider := func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) {
		// Resolve the parent invitation under the same purpose; if
		// the row isn't visible to the lead (cross-contractor or
		// no active relationship), the decider denies.
		err := runTx(ctx, s.AppPool, leadID, "pulse_view_content", uuid.New(), func(tx pgx.Tx) error {
			err := tx.QueryRow(ctx, `
				SELECT r.invitation_id, pi.person_id
				FROM pulse_responses r
				JOIN pulse_invitations pi ON pi.id = r.invitation_id
				WHERE r.id = $1 AND r.value_encrypted IS NOT NULL AND r.redacted_at IS NULL`,
				responseID,
			).Scan(&invitationID, &subjectID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			found = true
			return nil
		})
		if err != nil {
			return "", audit.DeciderExtras{}, err
		}
		if !found {
			return audit.DenyNoGrant, audit.DeciderExtras{}, nil
		}
		// SubjectID is the contractor; record_id stays as the
		// response id we passed in (the specific row decrypted),
		// so the audit row points at the per-body target rather
		// than the invitation envelope.
		extras := audit.DeciderExtras{
			SubjectID: subjectID,
		}
		_ = invitationID
		return audit.Allow, extras, nil
	}

	fetcher := func(ctx context.Context) (audit.Outcome, []byte, error) {
		// Decrypt under the same role + purpose context. The RLS
		// SELECT predicate on pulse_responses (lead_select_content)
		// requires an active relationship; we've already proven
		// that in the decider, but the SELECT here is the wall.
		err := runTx(ctx, s.AppPool, leadID, "pulse_view_content", uuid.New(), func(tx pgx.Tx) error {
			if err := audit.BindCoachingKey(ctx, tx, s.EncryptionKey); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `
				SELECT pgp_sym_decrypt(value_encrypted, current_setting('app.coaching_key'))
				FROM pulse_responses
				WHERE id = $1 AND value_encrypted IS NOT NULL AND redacted_at IS NULL`,
				responseID,
			).Scan(&bodyHolder)
		})
		if err != nil {
			return audit.Failed, nil, fmt.Errorf("decrypt: %w", err)
		}
		return audit.Delivered, []byte(bodyHolder), nil
	}

	req := audit.ReadRequest{
		ActorID:     leadID,
		PurposeName: "pulse_view_content",
		RequestID:   uuid.New(),
		// 'pulse_response' is the original Phase 0 record_type enum
		// value reserved for this exact purpose; we reuse it rather
		// than adding a new enum value (see migration 019 comment).
		RecordType: "pulse_response",
		RecordID:   responseID,
	}
	res, err := audit.ReadRecord(ctx, s.AppPool, req, decider, fetcher)
	if err != nil {
		return "", "", err
	}
	if res.Decision != audit.Allow {
		return "", res.Decision, ErrNotFound
	}
	return string(res.Payload), res.Decision, nil
}

// LoadMetrics computes the descriptive (Amendment 4) metrics view
// for a contractor. Internally uses pulse_view; free-text fields in
// the output come from per-response audited reads via ReadFreeText
// (so each free-text entry surfaces its own audit row).
func (s *ReadService) LoadMetrics(
	ctx context.Context,
	leadID, contractorID uuid.UUID,
) (Metrics, error) {
	invs, err := s.ListInvitationsForContractor(ctx, leadID, contractorID)
	if err != nil {
		return Metrics{}, err
	}

	now := time.Now().UTC()
	windowDays := 90
	windowStart := now.Add(-time.Duration(windowDays) * 24 * time.Hour)

	rate := ResponseRate{WindowDays: windowDays}
	var trend []TrendPoint
	var weekly []InvitationView
	var events []InvitationView

	for _, inv := range invs {
		if inv.SentAt.After(windowStart) || inv.SentAt.Equal(windowStart) {
			rate.Sent++
			if inv.RespondedAt != nil {
				rate.Responded++
			}
		}
		if inv.Cadence == CadenceEventBased {
			events = append(events, inv)
		} else {
			weekly = append(weekly, inv)
		}
	}

	// Trend: most recent 8 RESPONDED weekly/monthly invitations,
	// chronologically ordered (oldest first).
	sort.Slice(weekly, func(i, j int) bool { return weekly[i].SentAt.After(weekly[j].SentAt) })
	for _, inv := range weekly {
		if inv.RespondedAt == nil {
			continue
		}
		avg, has := averageLikert(inv.Answers)
		if !has {
			continue
		}
		trend = append(trend, TrendPoint{
			InvitationID:  inv.ID,
			SubmittedAt:   *inv.RespondedAt,
			AverageRating: avg,
		})
		if len(trend) >= 8 {
			break
		}
	}
	// Reverse so oldest first.
	for i, j := 0, len(trend)-1; i < j; i, j = i+1, j-1 {
		trend[i], trend[j] = trend[j], trend[i]
	}

	// Latest average rating + latest free-text from the most recent
	// responded weekly/monthly invitation.
	var latestAvg *float64
	var latestFree []FreeTextEntry
	for _, inv := range weekly {
		if inv.RespondedAt == nil {
			continue
		}
		if avg, ok := averageLikert(inv.Answers); ok {
			la := avg
			latestAvg = &la
		}
		entries, err := s.fetchFreeTextEntries(ctx, leadID, inv.Answers)
		if err != nil {
			return Metrics{}, err
		}
		latestFree = entries
		break
	}

	// Event feedback: each event-based responded invitation's
	// free-text answers, dated by event_date.
	var eventEntries []EventFeedbackEntry
	for _, inv := range events {
		if inv.RespondedAt == nil {
			continue
		}
		entries, err := s.fetchFreeTextEntries(ctx, leadID, inv.Answers)
		if err != nil {
			return Metrics{}, err
		}
		eventEntries = append(eventEntries, EventFeedbackEntry{
			InvitationID: inv.ID,
			EventLabel:   inv.EventLabel,
			EventDate:    inv.EventDate,
			SubmittedAt:  *inv.RespondedAt,
			FreeText:     entries,
		})
	}
	sort.Slice(eventEntries, func(i, j int) bool {
		return eventEntries[i].SubmittedAt.After(eventEntries[j].SubmittedAt)
	})

	return Metrics{
		LatestAverageRating: latestAvg,
		ResponseRate:        rate,
		TrendSeries:         trend,
		LatestFreeText:      latestFree,
		EventFeedback:       eventEntries,
	}, nil
}

// fetchFreeTextEntries reads every non-redacted free-text answer in
// the given list under purpose=pulse_view_content, landing one audit
// row pair per body decrypted. Returns entries in the question's
// position order (already ordered by ListInvitationsForContractor).
func (s *ReadService) fetchFreeTextEntries(
	ctx context.Context,
	leadID uuid.UUID,
	answers []AnswerView,
) ([]FreeTextEntry, error) {
	var out []FreeTextEntry
	for _, a := range answers {
		if a.QuestionKind != QuestionKindFreeText || !a.HasFreeText || a.Redacted {
			continue
		}
		body, _, err := s.ReadFreeText(ctx, leadID, a.ID)
		if err != nil {
			// A single decrypt failure shouldn't blow up the whole
			// metrics fetch — log and skip. (The audit row still
			// landed inside ReadFreeText.)
			continue
		}
		out = append(out, FreeTextEntry{
			AnswerID:       a.ID,
			QuestionPrompt: a.QuestionPrompt,
			Body:           body,
			SubmittedAt:    a.SubmittedAt,
		})
	}
	return out, nil
}

// averageLikert returns the mean of all populated likert_1_5 answer
// values in the list (ignoring nil / non-likert / redacted). The
// second return is false if there are no likert answers — in which
// case the caller omits LatestAverageRating from the metrics view.
func averageLikert(answers []AnswerView) (float64, bool) {
	var sum, n int
	for _, a := range answers {
		if a.QuestionKind != QuestionKindLikert1to5 || a.IntValue == nil || a.Redacted {
			continue
		}
		sum += *a.IntValue
		n++
	}
	if n == 0 {
		return 0, false
	}
	return float64(sum) / float64(n), true
}
