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

// RequestRedactionRequest is the input to RequestRedaction.
//
// Justification is the lead's plaintext explanation. It is encrypted at
// rest via pgcrypto with EncryptionKey; the v0.5 lead UI never displays
// it back. Only the canonical reason category is shown on the tombstone.
// Justification may be empty when the category is self-explanatory.
type RequestRedactionRequest struct {
	ActorID        uuid.UUID
	RecordID       uuid.UUID // timeline_entries.id being targeted
	RequestID      uuid.UUID // audit request_id, distinct from the inserted redaction_requests.id
	ReasonCategory string    // one of the redaction_reason_category enum values
	Justification  string    // optional plaintext; encrypted at write
	EncryptionKey  string    // required when Justification is non-empty
}

// RequestRedactionResult carries the audit decision and, on allow, the
// id of the inserted redaction_requests row.
type RequestRedactionResult struct {
	Decision           audit.Decision
	RedactionRequestID uuid.UUID
}

// RequestRedaction submits a redaction request on a coaching note the
// lead has visibility on. On allow, the request lives in
// redaction_requests in a "pending" state (no resolution row yet); a
// policy_owner resolves it later via RedactCoachingNote(...) with the
// RedactionRequestID parameter.
//
// Decision logic, all checked inside one advisory-locked transaction so
// duplicate-pending detection is race-free for the same actor:
//  1. Actor.auth_active = true        else DenyInactiveAuth
//  2. Record visible via grant + not redacted else DenyNoGrant / DenyAlreadyRedacted
//  3. No pending request already       else DenyAlreadyPending
//  4. otherwise                        → Allow
//
// Deliberately NOT checked: subject's consent for manual_coaching_note.
// Redaction is a safety/correction action on an existing visible
// record, not new coaching-note collection.
//
// Locking note: pg_advisory_xact_lock(hashtext(record_id)) serializes
// concurrent requests for the same note. In v0.5 only the assigned lead
// has the visibility grant required to request, so cross-actor duplicate
// races are not possible; the lock primarily protects against same-actor
// double-submits (UI double-click, retry, etc.). Multi-role duplicate
// detection would require a SECURITY DEFINER helper to bypass the
// RLS-filtered SELECT below — deferred as future hardening.
func RequestRedaction(
	ctx context.Context,
	pool *pgxpool.Pool,
	req RequestRedactionRequest,
) (*RequestRedactionResult, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}

	var (
		decision           audit.Decision
		redactionRequestID uuid.UUID
		subjectID          uuid.UUID
	)

	err := runTx(ctx, pool, req.ActorID, "request_redaction", req.RequestID, func(tx pgx.Tx) error {
		if err := audit.BindCoachingKey(ctx, tx, req.EncryptionKey); err != nil {
			return err
		}
		// Serialize concurrent submissions for the same note.
		if _, err := tx.Exec(ctx,
			"SELECT pg_advisory_xact_lock(hashtext($1::text))",
			req.RecordID.String(),
		); err != nil {
			return fmt.Errorf("advisory lock: %w", err)
		}

		// 1. Actor auth_active
		var authActive bool
		err := tx.QueryRow(ctx,
			`SELECT auth_active FROM people WHERE id = $1`, req.ActorID,
		).Scan(&authActive)
		if errors.Is(err, pgx.ErrNoRows) {
			decision = audit.DenyInactiveAuth
			return writeRequestAuditRow(ctx, tx, req, decision, subjectID, "denied")
		}
		if err != nil {
			return fmt.Errorf("check actor: %w", err)
		}
		if !authActive {
			decision = audit.DenyInactiveAuth
			return writeRequestAuditRow(ctx, tx, req, decision, subjectID, "denied")
		}

		// 2. Record visible via grant + not already redacted. SELECT runs
		//    under RLS; zero rows = no grant (or record doesn't exist).
		var redactedAtPresent bool
		err = tx.QueryRow(ctx, `
			SELECT subject_person_id, (redacted_at IS NOT NULL)
			FROM timeline_entries
			WHERE id = $1`, req.RecordID,
		).Scan(&subjectID, &redactedAtPresent)
		if errors.Is(err, pgx.ErrNoRows) {
			decision = audit.DenyNoGrant
			return writeRequestAuditRow(ctx, tx, req, decision, subjectID, "denied")
		}
		if err != nil {
			return fmt.Errorf("check timeline_entry: %w", err)
		}
		if redactedAtPresent {
			decision = audit.DenyAlreadyRedacted
			return writeRequestAuditRow(ctx, tx, req, decision, subjectID, "denied")
		}

		// 3. No pending request for this note. RLS-filtered: in v0.5
		//    only the requesting lead has visibility on their own
		//    redaction_requests, which is fine because only one lead
		//    can request per note (grant scope). Multi-role detection
		//    is a future hardening item.
		var hasPending bool
		err = tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM redaction_requests rr
				LEFT JOIN redaction_request_resolutions rrr ON rrr.request_id = rr.id
				WHERE rr.timeline_entry_id = $1
				  AND rr.redacted_at IS NULL
				  AND rrr.id IS NULL
			)`, req.RecordID,
		).Scan(&hasPending)
		if err != nil {
			return fmt.Errorf("check pending: %w", err)
		}
		if hasPending {
			decision = audit.DenyAlreadyPending
			return writeRequestAuditRow(ctx, tx, req, decision, subjectID, "denied")
		}

		// 4. Allow: insert request + audit row atomically.
		decision = audit.Allow
		redactionRequestID = uuid.New()

		// Encrypt justification when present. PR B: the key is bound
		// via app.coaching_key (set_config above) and referenced via
		// current_setting() so the literal value never appears in the
		// SQL statement string a verbose query log could capture.
		insertSQL := `
			INSERT INTO redaction_requests
				(id, timeline_entry_id, requested_by, reason_category, justification)
			VALUES ($1, $2, $3, $4,
				CASE WHEN $5 = '' THEN NULL ELSE pgp_sym_encrypt($5, current_setting('app.coaching_key')) END
			)`
		if _, err := tx.Exec(ctx, insertSQL,
			redactionRequestID, req.RecordID, req.ActorID, req.ReasonCategory,
			req.Justification,
		); err != nil {
			return fmt.Errorf("insert redaction_request: %w", err)
		}

		return writeRequestAuditRow(ctx, tx, req, decision, subjectID, "created")
	})
	if err != nil {
		return nil, fmt.Errorf("coaching: request redaction: %w", err)
	}

	if !decision.IsAllow() {
		return &RequestRedactionResult{Decision: decision}, ErrUniformNotFound
	}
	return &RequestRedactionResult{
		Decision:           decision,
		RedactionRequestID: redactionRequestID,
	}, nil
}

func (r RequestRedactionRequest) validate() error {
	if r.ActorID == uuid.Nil {
		return errors.New("coaching: RequestRedactionRequest.ActorID required")
	}
	if r.RecordID == uuid.Nil {
		return errors.New("coaching: RequestRedactionRequest.RecordID required")
	}
	if r.RequestID == uuid.Nil {
		return errors.New("coaching: RequestRedactionRequest.RequestID required")
	}
	if r.ReasonCategory == "" {
		return errors.New("coaching: RequestRedactionRequest.ReasonCategory required")
	}
	if r.Justification != "" && r.EncryptionKey == "" {
		return errors.New("coaching: EncryptionKey required when Justification is non-empty")
	}
	return nil
}

// writeRequestAuditRow inserts the audit.write_attempts row inside the
// active transaction. record_type='coaching_note' / record_id=the target
// note — the operation is *on* the note, even though the artifact created
// is a redaction_request row. This keeps "all audit events for note X"
// queryable as one record_id.
func writeRequestAuditRow(
	ctx context.Context,
	tx pgx.Tx,
	req RequestRedactionRequest,
	decision audit.Decision,
	subjectID uuid.UUID,
	outcome string,
) error {
	var subjectArg any
	if subjectID != uuid.Nil {
		subjectArg = subjectID
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO audit.write_attempts
			(request_id, actor_id, purpose_name, record_type, record_id,
			 subject_person_id, decision, outcome)
		VALUES ($1, $2, 'request_redaction', 'coaching_note', $3, $4, $5, $6)`,
		req.RequestID, req.ActorID, req.RecordID, subjectArg, decision, outcome,
	)
	if err != nil {
		return fmt.Errorf("insert audit.write_attempts: %w", err)
	}
	return nil
}
