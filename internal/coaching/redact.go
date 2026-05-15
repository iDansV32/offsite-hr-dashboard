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

// RedactRequest is the input to RedactCoachingNote. Reason is optional;
// when present, it's recorded in the audit row's detail column so the
// rationale lives alongside the access trail.
//
// RedactionRequestID is optional. When set, the redaction transaction
// also writes a redaction_request_resolutions row referencing that
// request, atomically with the redaction UPDATE and the audit row. The
// UNIQUE constraint on resolutions(request_id) makes double-resolution
// fail at the DB layer. When unset, the redaction proceeds without
// resolving any request (the existing direct-redaction path from
// step 6).
//
// When RedactionRequestID is set (resolution path), ResolutionCategory
// is REQUIRED and ResolutionNotes is optional. Notes are encrypted at
// rest with EncryptionKey when present. For the direct-redaction path
// these fields are ignored.
type RedactRequest struct {
	ActorID            uuid.UUID
	RecordID           uuid.UUID
	RequestID          uuid.UUID
	Reason             string
	RedactionRequestID uuid.UUID // optional

	// Used only when RedactionRequestID != uuid.Nil.
	ResolutionCategory string
	ResolutionNotes    string
	EncryptionKey      string
}

// RedactResult carries the audit decision. On deny, the redaction did
// not happen and the caller receives ErrUniformNotFound.
type RedactResult struct {
	Decision audit.Decision
}

// RedactCoachingNote redacts a coaching note (tombstones it: sets
// redacted_at and redacted_by, leaves the encrypted body intact). Only
// policy_owner role can succeed; everyone else gets
// DenyPolicyReviewRequired and a uniform external response.
//
// On allow: the UPDATE and the audit row commit atomically — same
// pattern as the write path. Either both land or neither does. On
// deny: a single audit row commits in its own tx.
//
// Body content is NOT touched. Tombstone at M1 means "hide body via
// display logic and mark redacted"; cryptographic erasure is deferred
// to a retention-policy feature.
func RedactCoachingNote(
	ctx context.Context,
	pool *pgxpool.Pool,
	req RedactRequest,
) (*RedactResult, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}

	decision, subjectID, err := decideRedact(ctx, pool, req)
	if err != nil {
		return nil, fmt.Errorf("coaching: decide redact: %w", err)
	}

	if !decision.IsAllow() {
		if auditErr := recordDeniedRedact(ctx, pool, req, decision, subjectID); auditErr != nil {
			return nil, fmt.Errorf("coaching: audit denied redact: %w", auditErr)
		}
		return &RedactResult{Decision: decision}, ErrUniformNotFound
	}

	if err := applyAuditedRedact(ctx, pool, req, decision, subjectID); err != nil {
		return nil, fmt.Errorf("coaching: apply audited redact: %w", err)
	}
	return &RedactResult{Decision: decision}, nil
}

func (r RedactRequest) validate() error {
	if r.ActorID == uuid.Nil {
		return errors.New("coaching: RedactRequest.ActorID required")
	}
	if r.RecordID == uuid.Nil {
		return errors.New("coaching: RedactRequest.RecordID required")
	}
	if r.RequestID == uuid.Nil {
		return errors.New("coaching: RedactRequest.RequestID required")
	}
	// Resolution-path inputs are validated only when actually used —
	// the direct-redaction path doesn't need a category.
	if r.RedactionRequestID != uuid.Nil {
		if !IsValidResolutionCategory(r.ResolutionCategory) {
			return ErrInvalidCategory
		}
		if r.ResolutionNotes != "" && r.EncryptionKey == "" {
			return errors.New("coaching: EncryptionKey required when ResolutionNotes is set")
		}
	}
	return nil
}

// decideRedact runs the redaction decision logic in a transaction with
// tx-scoped actor context and purpose=note_redact. This satisfies the
// policy_owner SELECT policy so the decider can load the target record
// to extract subject_person_id and check the redaction state.
//
// Decisions:
//  1. Actor.auth_active = true                 else DenyInactiveAuth
//  2. Actor.role = policy_owner                else DenyPolicyReviewRequired
//     (covers lead and admin attempts; both surface the same code per
//     the fixture matrix)
//  3. Record exists (visible under policy_owner SELECT) else DenyNoGrant
//  4. Record not already redacted              else DenyPolicyReviewRequired
//  5. otherwise                                → Allow
func decideRedact(
	ctx context.Context,
	pool *pgxpool.Pool,
	req RedactRequest,
) (audit.Decision, uuid.UUID, error) {
	var (
		decision  audit.Decision
		subjectID uuid.UUID
	)
	err := runTx(ctx, pool, req.ActorID, "note_redact", req.RequestID, func(tx pgx.Tx) error {
		var (
			authActive bool
			role       string
		)
		err := tx.QueryRow(ctx,
			`SELECT auth_active, role::text FROM people WHERE id = $1`, req.ActorID,
		).Scan(&authActive, &role)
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
		if role != "policy_owner" {
			decision = audit.DenyPolicyReviewRequired
			return nil
		}

		var alreadyRedacted bool
		err = tx.QueryRow(ctx, `
			SELECT subject_person_id, (redacted_at IS NOT NULL)
			FROM timeline_entries
			WHERE id = $1`, req.RecordID,
		).Scan(&subjectID, &alreadyRedacted)
		if errors.Is(err, pgx.ErrNoRows) {
			// Record doesn't exist OR isn't visible to the policy_owner
			// (shouldn't happen with the policy_owner SELECT policy, but
			// either way: deny via uniform shape).
			decision = audit.DenyNoGrant
			return nil
		}
		if err != nil {
			return fmt.Errorf("check timeline_entry: %w", err)
		}
		if alreadyRedacted {
			// Double-redaction is a no-op the caller probably didn't
			// mean. Surface as deny_policy_review_required so the audit
			// trail captures the attempt without changing state.
			decision = audit.DenyPolicyReviewRequired
			return nil
		}

		// M2.2a: a policy_owner cannot approve their own submitted
		// request. Mirrored at the DB layer by the WITH CHECK clause on
		// redaction_request_resolutions (migration 013). Service check
		// produces the clean deny audit row before the INSERT is
		// attempted.
		if req.RedactionRequestID != uuid.Nil {
			var sameRequester bool
			err := tx.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM redaction_requests
					WHERE id = $1 AND requested_by = $2
				)`, req.RedactionRequestID, req.ActorID,
			).Scan(&sameRequester)
			if err != nil {
				return fmt.Errorf("check self-review: %w", err)
			}
			if sameRequester {
				decision = audit.DenyPolicyReviewRequired
				return nil
			}
		}

		decision = audit.Allow
		return nil
	})
	if err != nil {
		return "", uuid.Nil, err
	}
	return decision, subjectID, nil
}

// applyAuditedRedact commits the redaction UPDATE and the audit row
// atomically. If the UPDATE fails (e.g., RLS policy rejects because
// the actor isn't policy_owner — defense in depth against decider/policy
// drift), the whole tx rolls back and no audit row is left claiming a
// redaction that didn't happen.
func applyAuditedRedact(
	ctx context.Context,
	pool *pgxpool.Pool,
	req RedactRequest,
	decision audit.Decision,
	subjectID uuid.UUID,
) error {
	return runTx(ctx, pool, req.ActorID, "note_redact", req.RequestID, func(tx pgx.Tx) error {
		if err := audit.BindCoachingKey(ctx, tx, req.EncryptionKey); err != nil {
			return err
		}
		ct, err := tx.Exec(ctx, `
			UPDATE timeline_entries
			SET redacted_at = NOW(), redacted_by = $2
			WHERE id = $1`,
			req.RecordID, req.ActorID,
		)
		if err != nil {
			return fmt.Errorf("redact UPDATE: %w", err)
		}
		if ct.RowsAffected() != 1 {
			return fmt.Errorf("redact UPDATE affected %d rows; want 1", ct.RowsAffected())
		}

		var detailArg any
		if req.Reason != "" {
			detailArg = req.Reason
		}

		_, err = tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type, record_id,
				 subject_person_id, decision, outcome, detail)
			VALUES ($1, $2, 'note_redact', 'coaching_note', $3, $4, $5, 'redacted', $6)`,
			req.RequestID, req.ActorID, req.RecordID, subjectID, decision, detailArg,
		)
		if err != nil {
			return fmt.Errorf("insert audit.write_attempts: %w", err)
		}

		// If this redaction resolves a pending request, write the
		// resolution row atomically. The UNIQUE constraint on
		// resolutions(request_id) catches double-resolves; the
		// resolution_category enum guards against bogus values; the
		// WITH CHECK on the INSERT policy stops a policy_owner from
		// resolving their own submitted request (M2.2a).
		if req.RedactionRequestID != uuid.Nil {
			var notesArg any
			if req.ResolutionNotes != "" {
				notesArg = req.ResolutionNotes
			}
			_, err = tx.Exec(ctx, `
				INSERT INTO redaction_request_resolutions
					(request_id, resolved_by, outcome,
					 resolution_category,
					 notes_encrypted)
				VALUES ($1, $2, 'redacted',
				        $3,
				        CASE WHEN $4::text IS NULL THEN NULL
				             ELSE pgp_sym_encrypt($4::text, current_setting('app.coaching_key')) END)`,
				req.RedactionRequestID, req.ActorID,
				req.ResolutionCategory,
				notesArg,
			)
			if err != nil {
				return fmt.Errorf("insert resolution: %w", err)
			}
		}
		return nil
	})
}

func recordDeniedRedact(
	ctx context.Context,
	pool *pgxpool.Pool,
	req RedactRequest,
	decision audit.Decision,
	subjectID uuid.UUID,
) error {
	return runTx(ctx, pool, req.ActorID, "note_redact", req.RequestID, func(tx pgx.Tx) error {
		var subjectArg any
		if subjectID != uuid.Nil {
			subjectArg = subjectID
		}
		var detailArg any
		if req.Reason != "" {
			detailArg = req.Reason
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type, record_id,
				 subject_person_id, decision, outcome, detail)
			VALUES ($1, $2, 'note_redact', 'coaching_note', $3, $4, $5, 'denied', $6)`,
			req.RequestID, req.ActorID, req.RecordID, subjectArg, decision, detailArg,
		)
		return err
	})
}
