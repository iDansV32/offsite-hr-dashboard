// Package coaching implements the manual coaching note read and write
// paths for M1. Every read flows through audit.ReadRecord; the write path
// commits the data and the write-attempt audit row in a single transaction
// so a coaching note cannot exist without its matching audit row. Note
// bodies are encrypted at rest via pgcrypto; the symmetric key is supplied
// at query time as a parameter so it never appears in pg_stat_statements
// or OTel span attributes.
//
// All actor context (app.actor_id, app.purpose, app.request_id) is bound
// via transaction-scoped set_config calls inside explicit transactions.
// Session-scoped settings are deliberately avoided so pooled connections
// cannot leak one operation's context into another.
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

// ErrUniformNotFound is returned by both Write and Read when the operation
// is denied for any reason. The caller surfaces a uniform 404-style
// response; the true reason is recorded in the audit log, not in the
// caller-visible error. Response-shape rule from Doc 1 and the fixture
// matrix: callers cannot distinguish "no grant" from "subject doesn't
// exist."
var ErrUniformNotFound = errors.New("coaching: uniform_not_found")

// WriteRequest is the input to WriteManualCoachingNote.
type WriteRequest struct {
	ActorID       uuid.UUID
	SubjectID     uuid.UUID
	RequestID     uuid.UUID
	Body          string
	Kind          string    // "shared" or "private"
	CorrectsID    uuid.UUID // optional; uuid.Nil for a fresh note
	EncryptionKey string    // pgcrypto symmetric key; required
}

// WriteResult carries the created record's ID and the audit decision. On
// deny, RecordID is uuid.Nil and the caller receives ErrUniformNotFound.
type WriteResult struct {
	RecordID uuid.UUID
	Decision audit.Decision
}

// WriteManualCoachingNote creates a coaching note (or a correction) with
// the matching visibility grant, gated by consent + relationship + auth
// checks and audited to audit.write_attempts.
//
// Behavior summary:
//   - decideWrite opens a tx, sets tx-scoped context, runs the pre-checks.
//   - On deny: a single audit row commits in its own tx; the caller
//     receives ErrUniformNotFound and a Decision describing why.
//   - On allow: a single tx commits the timeline_entry, coaching_note,
//     visibility_grant, AND the audit row with outcome='created'. If
//     any of those inserts fails (RLS, constraint, etc.), the whole tx
//     rolls back — no orphaned data without audit.
func WriteManualCoachingNote(
	ctx context.Context,
	pool *pgxpool.Pool,
	req WriteRequest,
) (*WriteResult, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}

	decision, err := decideWrite(ctx, pool, req)
	if err != nil {
		return nil, fmt.Errorf("coaching: decide write: %w", err)
	}

	if !decision.IsAllow() {
		if auditErr := recordDeniedWrite(ctx, pool, req, decision); auditErr != nil {
			return nil, fmt.Errorf("coaching: audit denied write: %w", auditErr)
		}
		return &WriteResult{Decision: decision}, ErrUniformNotFound
	}

	recordID, err := applyAuditedWrite(ctx, pool, req, decision)
	if err != nil {
		return nil, fmt.Errorf("coaching: apply audited write: %w", err)
	}
	return &WriteResult{Decision: decision, RecordID: recordID}, nil
}

func (r WriteRequest) validate() error {
	if r.ActorID == uuid.Nil {
		return errors.New("coaching: WriteRequest.ActorID required")
	}
	if r.SubjectID == uuid.Nil {
		return errors.New("coaching: WriteRequest.SubjectID required")
	}
	if r.RequestID == uuid.Nil {
		return errors.New("coaching: WriteRequest.RequestID required")
	}
	if r.Kind != "shared" && r.Kind != "private" {
		return fmt.Errorf("coaching: WriteRequest.Kind must be shared or private, got %q", r.Kind)
	}
	if r.Body == "" {
		return errors.New("coaching: WriteRequest.Body required")
	}
	if r.EncryptionKey == "" {
		return errors.New("coaching: WriteRequest.EncryptionKey required")
	}
	return nil
}

// decideWrite implements the manual_coaching_note decision logic inside
// a read-only transaction with tx-scoped actor context. Checks in order:
//  1. Actor.auth_active = true                  else DenyInactiveAuth
//  2. Actor is the subject's current lead       else DenyNoGrant
//  3. Subject has active manual_coaching_note   else DenyConsentMissing
//     consent
func decideWrite(ctx context.Context, pool *pgxpool.Pool, req WriteRequest) (audit.Decision, error) {
	var decision audit.Decision
	err := runReadOnlyTx(ctx, pool, req.ActorID, "manual_coaching_note", req.RequestID, func(tx pgx.Tx) error {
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

		var hasRelationship bool
		err = tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM relationships
				WHERE lead_id = $1 AND contractor_id = $2
				  AND ended_at IS NULL AND redacted_at IS NULL
			)`, req.ActorID, req.SubjectID,
		).Scan(&hasRelationship)
		if err != nil {
			return fmt.Errorf("check relationship: %w", err)
		}
		if !hasRelationship {
			decision = audit.DenyNoGrant
			return nil
		}

		var hasConsent bool
		err = tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM consents
				WHERE person_id = $1 AND purpose_name = 'manual_coaching_note'
				  AND revoked_at IS NULL AND redacted_at IS NULL
			)`, req.SubjectID,
		).Scan(&hasConsent)
		if err != nil {
			return fmt.Errorf("check consent: %w", err)
		}
		if !hasConsent {
			decision = audit.DenyConsentMissing
			return nil
		}

		decision = audit.Allow
		return nil
	})
	if err != nil {
		return "", err
	}
	return decision, nil
}

// applyAuditedWrite inserts envelope + payload + grant + audit row in a
// single transaction. If any insert fails, the whole transaction rolls
// back — no data exists without its matching audit row, and no audit row
// claims a write that didn't happen.
//
// Order of inserts:
//  1. timeline_entries  (author check on row)
//  2. visibility_grants (policy invokes policy_helpers.is_authored_by_current_actor;
//     that SECURITY DEFINER function bypasses RLS to verify authorship,
//     which is how we eliminate the chicken-and-egg without an author
//     SELECT bypass)
//  3. coaching_notes    (RLS-checked via timeline_entries, which is now
//     visible via the grant just inserted)
//  4. audit.write_attempts (outcome=created)
func applyAuditedWrite(
	ctx context.Context,
	pool *pgxpool.Pool,
	req WriteRequest,
	decision audit.Decision,
) (uuid.UUID, error) {
	var recordID uuid.UUID
	err := runReadWriteTx(ctx, pool, req.ActorID, "manual_coaching_note", req.RequestID, func(tx pgx.Tx) error {
		// PR B: bind the encryption key into the tx via set_config
		// so the pgp_sym_encrypt call below references it via
		// current_setting() instead of receiving it as a SQL bind
		// parameter. Keeps the key out of any verbose query log.
		if err := audit.BindCoachingKey(ctx, tx, req.EncryptionKey); err != nil {
			return err
		}

		var correctsArg any
		if req.CorrectsID != uuid.Nil {
			correctsArg = req.CorrectsID
		}

		entryID := uuid.New()
		_, err := tx.Exec(ctx, `
			INSERT INTO timeline_entries
				(id, kind, subject_person_id, author_id, corrects_id)
			VALUES ($1, 'coaching_note', $2, $3, $4)`,
			entryID, req.SubjectID, req.ActorID, correctsArg,
		)
		if err != nil {
			return fmt.Errorf("insert timeline_entry: %w", err)
		}

		_, err = tx.Exec(ctx, `
			INSERT INTO visibility_grants
				(record_type, record_id, grantee_person_id, granted_by)
			VALUES ('coaching_note', $1, $2, $2)`,
			entryID, req.ActorID,
		)
		if err != nil {
			return fmt.Errorf("insert visibility_grant: %w", err)
		}

		_, err = tx.Exec(ctx, `
			INSERT INTO coaching_notes (timeline_entry_id, kind, body)
			VALUES ($1, $2, pgp_sym_encrypt($3, current_setting('app.coaching_key')))`,
			entryID, req.Kind, req.Body,
		)
		if err != nil {
			return fmt.Errorf("insert coaching_note: %w", err)
		}

		_, err = tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type, record_id,
				 subject_person_id, decision, outcome)
			VALUES ($1, $2, 'manual_coaching_note', 'coaching_note', $3, $4, $5, 'created')`,
			req.RequestID, req.ActorID, entryID, req.SubjectID, decision,
		)
		if err != nil {
			return fmt.Errorf("insert audit.write_attempts: %w", err)
		}

		recordID = entryID
		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	return recordID, nil
}

// recordDeniedWrite writes a single audit row in its own committed
// transaction for the deny case. Tx-scoped context only.
func recordDeniedWrite(
	ctx context.Context,
	pool *pgxpool.Pool,
	req WriteRequest,
	decision audit.Decision,
) error {
	return runReadWriteTx(ctx, pool, req.ActorID, "manual_coaching_note", req.RequestID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type, record_id,
				 subject_person_id, decision, outcome)
			VALUES ($1, $2, 'manual_coaching_note', 'coaching_note', NULL, $3, $4, 'denied')`,
			req.RequestID, req.ActorID, req.SubjectID, decision,
		)
		return err
	})
}

// runReadOnlyTx and runReadWriteTx both open a transaction, bind the
// actor context with set_config(..., true) (transaction-scoped), invoke
// fn, and commit (or rollback on error). The only difference is intent —
// the read-only variant exists to make call sites self-documenting and
// to give us a hook if we later want to mark the tx READ ONLY.

func runReadOnlyTx(
	ctx context.Context,
	pool *pgxpool.Pool,
	actor uuid.UUID,
	purpose string,
	request uuid.UUID,
	fn func(tx pgx.Tx) error,
) error {
	return runTx(ctx, pool, actor, purpose, request, fn)
}

func runReadWriteTx(
	ctx context.Context,
	pool *pgxpool.Pool,
	actor uuid.UUID,
	purpose string,
	request uuid.UUID,
	fn func(tx pgx.Tx) error,
) error {
	return runTx(ctx, pool, actor, purpose, request, fn)
}

func runTx(
	ctx context.Context,
	pool *pgxpool.Pool,
	actor uuid.UUID,
	purpose string,
	request uuid.UUID,
	fn func(tx pgx.Tx) error,
) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()

	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := bindActorContext(ctx, tx, actor, purpose, request); err != nil {
		return err
	}

	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// bindActorContext sets app.actor_id, app.purpose, app.request_id as
// transaction-scoped settings. Uses set_config(..., true), the
// parameterized equivalent of SET LOCAL. Settings die when the
// transaction commits or rolls back, so pooled connections cannot leak
// context to subsequent operations.
func bindActorContext(ctx context.Context, tx pgx.Tx, actor uuid.UUID, purpose string, request uuid.UUID) error {
	for _, kv := range []struct{ name, value string }{
		{"app.actor_id", actor.String()},
		{"app.purpose", purpose},
		{"app.request_id", request.String()},
	} {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", kv.name, kv.value); err != nil {
			return fmt.Errorf("set %s: %w", kv.name, err)
		}
	}
	return nil
}
