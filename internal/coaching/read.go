package coaching

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
)

// ReadRequest is the input to ReadCoachingNote.
type ReadRequest struct {
	ActorID       uuid.UUID
	RecordID      uuid.UUID
	RequestID     uuid.UUID
	EncryptionKey string
}

// ReadResult carries the outcome of a coaching-note read. Body is empty
// when the read was denied or the record was redacted. Callers inspect
// Decision to render a uniform 404-style response (any deny_*) or to
// surface the redaction (allow_redacted).
//
// Envelope fields (Kind, AuthorID, AuthorName, CreatedAt, CorrectsID,
// SubjectID) are populated whenever the decider was able to load the
// timeline_entry — i.e., when the actor has visibility on the record.
// They're safe to read on any allow_* decision. On deny decisions
// where the record itself was found (e.g., deny_consent_missing),
// they may also be populated, but the UI should still treat the
// result as not-found per uniform response shape.
//
// Redaction fields (RedactedAt, RedactedBy, RedactedByName,
// RedactedReasonCategory) are populated only when Redacted is true.
type ReadResult struct {
	Decision audit.Decision
	Outcome  audit.Outcome
	Body     string
	Redacted bool

	// Envelope metadata.
	Kind       string
	AuthorID   uuid.UUID
	AuthorName string
	SubjectID  uuid.UUID
	CreatedAt  time.Time
	CorrectsID uuid.UUID // uuid.Nil when not a correction

	// Redaction metadata (only meaningful when Redacted).
	RedactedAt             time.Time
	RedactedBy             uuid.UUID
	RedactedByName         string
	RedactedReasonCategory string
}

// ReadCoachingNote performs a single audited read of a coaching note.
//
// All sensitive reads of coaching notes MUST go through this function;
// there is no unaudited helper that returns decrypted body bytes. The
// implementation routes through audit.ReadRecord, so the two-event audit
// model (authorization + delivery) lands automatically.
//
// Decider logic for the timeline_view purpose:
//  1. Actor.auth_active = true                  else DenyInactiveAuth
//  2. Visibility grant exists for (actor, record) else DenyNoGrant
//     (enforced implicitly: the timeline_entries SELECT under RLS
//     returns zero rows when no grant exists)
//  3. Subject still has active manual_coaching_note consent
//     else DenyConsentMissing
//     (the consent gate is on the *creation* purpose, not the read
//     purpose: revoking consent over collected data invalidates future
//     reads of that data per Doc 3 N-shared-B fixture row)
//  4. Record is redacted                         → AllowRedacted
//  5. otherwise                                  → Allow
//
// Decider runs inside a tx with tx-scoped actor context; same for the
// fetcher. The fetcher's decryption call binds the encryption key as a
// query parameter so it stays out of pg_stat_statements.
func ReadCoachingNote(
	ctx context.Context,
	pool *pgxpool.Pool,
	req ReadRequest,
) (*ReadResult, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}

	// Closure-captured state populated by the decider. Two roles:
	//   * fetcher reads `redacted` to skip decryption when redacted.
	//   * the result assembly at the bottom of this function copies
	//     these into ReadResult so the handler doesn't have to issue
	//     a second metadata query.
	var (
		subjectID        uuid.UUID
		redacted         bool
		found            bool
		kind             string
		authorID         uuid.UUID
		authorName       string
		createdAt        time.Time
		correctsID       uuid.UUID
		redactedAt       time.Time
		redactedBy       uuid.UUID
		redactedByName   string
		redactedCategory string
	)

	auditReq := audit.ReadRequest{
		ActorID:     req.ActorID,
		PurposeName: "timeline_view",
		RequestID:   req.RequestID,
		RecordType:  "coaching_note",
		RecordID:    req.RecordID,
	}

	decide := func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) {
		var decision audit.Decision
		err := runTx(ctx, pool, req.ActorID, "timeline_view", req.RequestID, func(tx pgx.Tx) error {
			var authActive bool
			err := tx.QueryRow(ctx,
				`SELECT auth_active FROM people WHERE id = $1`, req.ActorID,
			).Scan(&authActive)
			if errors.Is(err, pgx.ErrNoRows) {
				decision = audit.DenyInactiveAuth
				return nil
			}
			if err != nil {
				return fmt.Errorf("check actor: %w", err)
			}
			if !authActive {
				decision = audit.DenyInactiveAuth
				return nil
			}

			// SELECT on timeline_entries (joined to coaching_notes for
			// kind; subquery to redaction_request_resolutions for the
			// resolved reason category). RLS limits to rows the actor
			// has an active grant for. Zero rows = no grant (or record
			// doesn't exist; indistinguishable by design — both produce
			// DenyNoGrant).
			//
			// This one query subsumes what used to be two: the decider's
			// older "subject_person_id + redacted" probe AND the timeline
			// handler's per-note envelope-metadata query. Folded together
			// in step 7.5 cleanup.
			var (
				redactedAtN       *time.Time
				redactedByN       *uuid.UUID
				correctsIDN       *uuid.UUID
				redactedCategoryN *string
			)
			err = tx.QueryRow(ctx, `
				SELECT te.subject_person_id, cn.kind::text, te.author_id,
				       te.created_at, te.corrects_id,
				       te.redacted_at, te.redacted_by,
				       (
				           SELECT rr.reason_category::text
				           FROM redaction_requests rr
				           JOIN redaction_request_resolutions rrr ON rrr.request_id = rr.id
				           WHERE rr.timeline_entry_id = te.id
				             AND rrr.outcome = 'redacted'
				           ORDER BY rrr.resolved_at DESC
				           LIMIT 1
				       )
				FROM timeline_entries te
				JOIN coaching_notes cn ON cn.timeline_entry_id = te.id
				WHERE te.id = $1`, req.RecordID,
			).Scan(&subjectID, &kind, &authorID, &createdAt, &correctsIDN,
				&redactedAtN, &redactedByN, &redactedCategoryN)
			if errors.Is(err, pgx.ErrNoRows) {
				decision = audit.DenyNoGrant
				return nil
			}
			if err != nil {
				return fmt.Errorf("check timeline_entry: %w", err)
			}
			found = true
			if correctsIDN != nil {
				correctsID = *correctsIDN
			}
			if redactedAtN != nil {
				redacted = true
				redactedAt = *redactedAtN
				if redactedByN != nil {
					redactedBy = *redactedByN
				}
				if redactedCategoryN != nil {
					redactedCategory = *redactedCategoryN
				}
			}

			// Author display name; cheap. Same connection.
			if err := tx.QueryRow(ctx,
				`SELECT display_name FROM people WHERE id = $1`, authorID,
			).Scan(&authorName); err != nil {
				authorName = "(unknown)"
			}
			if redacted && redactedBy != uuid.Nil {
				if err := tx.QueryRow(ctx,
					`SELECT display_name FROM people WHERE id = $1`, redactedBy,
				).Scan(&redactedByName); err != nil {
					redactedByName = "(unknown reviewer)"
				}
			}

			var hasConsent bool
			err = tx.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM consents
					WHERE person_id = $1 AND purpose_name = 'manual_coaching_note'
					  AND revoked_at IS NULL AND redacted_at IS NULL
				)`, subjectID,
			).Scan(&hasConsent)
			if err != nil {
				return fmt.Errorf("check consent: %w", err)
			}
			if !hasConsent {
				decision = audit.DenyConsentMissing
				return nil
			}

			if redacted {
				decision = audit.AllowRedacted
				return nil
			}
			decision = audit.Allow
			return nil
		})
		if err != nil {
			return "", audit.DeciderExtras{}, err
		}

		extras := audit.DeciderExtras{}
		if subjectID != uuid.Nil {
			extras.SubjectID = subjectID
		}
		return decision, extras, nil
	}

	fetch := func(ctx context.Context) (audit.Outcome, []byte, error) {
		if !found {
			return audit.Failed, nil, errors.New("coaching: fetcher invoked without record info")
		}
		if redacted {
			return audit.Delivered, []byte("[redacted]"), nil
		}

		var body string
		err := runTx(ctx, pool, req.ActorID, "timeline_view", req.RequestID, func(tx pgx.Tx) error {
			if err := audit.BindCoachingKey(ctx, tx, req.EncryptionKey); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `
				SELECT pgp_sym_decrypt(body, current_setting('app.coaching_key'))
				FROM coaching_notes
				WHERE timeline_entry_id = $1`,
				req.RecordID,
			).Scan(&body)
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return audit.Failed, nil, errors.New("coaching: payload missing for visible envelope")
		}
		if err != nil {
			return audit.Failed, nil, fmt.Errorf("decrypt body: %w", err)
		}
		return audit.Delivered, []byte(body), nil
	}

	result, err := audit.ReadRecord(ctx, pool, auditReq, decide, fetch)
	if err != nil && result == nil {
		return nil, err
	}

	out := &ReadResult{
		Decision:   result.Decision,
		Outcome:    result.Outcome,
		Redacted:   redacted,
		Kind:       kind,
		AuthorID:   authorID,
		AuthorName: authorName,
		SubjectID:  subjectID,
		CreatedAt:  createdAt,
		CorrectsID: correctsID,
	}
	if result.Decision.IsAllow() && !redacted {
		out.Body = string(result.Payload)
	}
	if redacted {
		out.RedactedAt = redactedAt
		out.RedactedBy = redactedBy
		out.RedactedByName = redactedByName
		out.RedactedReasonCategory = redactedCategory
	}

	if !result.Decision.IsAllow() {
		return out, ErrUniformNotFound
	}
	return out, err
}

func (r ReadRequest) validate() error {
	if r.ActorID == uuid.Nil {
		return errors.New("coaching: ReadRequest.ActorID required")
	}
	if r.RecordID == uuid.Nil {
		return errors.New("coaching: ReadRequest.RecordID required")
	}
	if r.RequestID == uuid.Nil {
		return errors.New("coaching: ReadRequest.RequestID required")
	}
	if r.EncryptionKey == "" {
		return errors.New("coaching: ReadRequest.EncryptionKey required")
	}
	return nil
}
