package coaching

import (
	"context"
	"errors"
	"fmt"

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
type ReadResult struct {
	Decision audit.Decision
	Outcome  audit.Outcome
	Body     string
	Redacted bool
}

// ReadCoachingNote performs a single audited read of a coaching note.
//
// All sensitive reads of coaching notes MUST go through this function;
// there is no unaudited helper that returns decrypted body bytes. The
// implementation routes through audit.ReadRecord, so the two-event audit
// model (authorization + delivery) lands automatically.
//
// Decider logic for the timeline_view purpose:
//   1. Actor.auth_active = true                  else DenyInactiveAuth
//   2. Visibility grant exists for (actor, record) else DenyNoGrant
//      (enforced implicitly: the timeline_entries SELECT under RLS
//      returns zero rows when no grant exists)
//   3. Subject still has active manual_coaching_note consent
//                                                 else DenyConsentMissing
//      (the consent gate is on the *creation* purpose, not the read
//      purpose: revoking consent over collected data invalidates future
//      reads of that data per Doc 3 N-shared-B fixture row)
//   4. Record is redacted                         → AllowRedacted
//   5. otherwise                                  → Allow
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

	// Closure-captured state populated by the decider; the fetcher reads
	// these to know whether to decrypt or return a redaction placeholder.
	var (
		subjectID uuid.UUID
		redacted  bool
		found     bool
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

			// SELECT on timeline_entries; RLS limits to rows the actor has
			// an active grant for. Zero rows = no grant (or record doesn't
			// exist; indistinguishable by design — both produce DenyNoGrant).
			var redactedAt *string
			err = tx.QueryRow(ctx, `
				SELECT subject_person_id, (redacted_at IS NOT NULL)::text
				FROM timeline_entries
				WHERE id = $1`, req.RecordID,
			).Scan(&subjectID, &redactedAt)
			if errors.Is(err, pgx.ErrNoRows) {
				decision = audit.DenyNoGrant
				return nil
			}
			if err != nil {
				return fmt.Errorf("check timeline_entry: %w", err)
			}
			found = true
			redacted = (redactedAt != nil && *redactedAt == "true")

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
			return tx.QueryRow(ctx, `
				SELECT pgp_sym_decrypt(body, $2)
				FROM coaching_notes
				WHERE timeline_entry_id = $1`,
				req.RecordID, req.EncryptionKey,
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
		Decision: result.Decision,
		Outcome:  result.Outcome,
		Redacted: redacted,
	}
	if result.Decision.IsAllow() && !redacted {
		out.Body = string(result.Payload)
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
