// Package coaching implements the manual coaching note read and write
// paths for M1. Every read flows through audit.ReadRecord; the write path
// audits to audit.write_attempts and creates envelope + payload + grant
// in a single transaction. Note bodies are encrypted at rest via pgcrypto;
// the symmetric key is supplied at query time as a parameter so it never
// appears in pg_stat_statements or OTel span attributes.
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
// caller-visible error. This is the response-shape rule from Doc 1 and
// the fixture matrix: callers must not be able to distinguish "no grant"
// from "subject doesn't exist."
var ErrUniformNotFound = errors.New("coaching: uniform_not_found")

// WriteRequest is the input to WriteManualCoachingNote.
type WriteRequest struct {
	ActorID        uuid.UUID
	SubjectID      uuid.UUID
	RequestID      uuid.UUID
	Body           string
	Kind           string    // "shared" or "private"
	CorrectsID     uuid.UUID // optional; uuid.Nil for a fresh note
	EncryptionKey  string    // pgcrypto symmetric key; required
}

// WriteResult carries the created record's ID and the audit decision. On
// deny, RecordID is uuid.Nil and the caller receives ErrUniformNotFound.
type WriteResult struct {
	RecordID uuid.UUID
	Decision audit.Decision
}

// WriteManualCoachingNote creates a coaching note (or a correction) and
// the matching visibility grant, with consent + relationship + grant
// pre-checks gated through audit.write_attempts.
//
// On any deny decision, the write is skipped, an audit row is recorded
// with decision + outcome='denied', and ErrUniformNotFound is returned so
// the caller can produce a uniform external response.
//
// On allow, the envelope, payload, and the author's visibility grant are
// inserted in a single transaction. If that transaction fails, an audit
// row is recorded with outcome='create_failed' and the failure is
// returned to the caller.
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
		if auditErr := recordWriteAttempt(ctx, pool, req, decision, "denied", uuid.Nil); auditErr != nil {
			return nil, fmt.Errorf("coaching: audit denied write: %w", auditErr)
		}
		return &WriteResult{Decision: decision}, ErrUniformNotFound
	}

	recordID, applyErr := applyWrite(ctx, pool, req)
	if applyErr != nil {
		if auditErr := recordWriteAttempt(ctx, pool, req, decision, "create_failed", uuid.Nil); auditErr != nil {
			return nil, fmt.Errorf("coaching: audit failed write (apply: %v): %w", applyErr, auditErr)
		}
		return &WriteResult{Decision: decision}, fmt.Errorf("coaching: apply write: %w", applyErr)
	}

	if auditErr := recordWriteAttempt(ctx, pool, req, decision, "created", recordID); auditErr != nil {
		return &WriteResult{Decision: decision, RecordID: recordID}, fmt.Errorf("coaching: audit created write: %w", auditErr)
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

// decideWrite implements the manual_coaching_note decision logic. Checks
// in order: actor auth_active, current lead relationship to subject,
// subject's consent for manual_coaching_note. Each check that fails maps
// to a specific deny code from Doc 3.
func decideWrite(ctx context.Context, pool *pgxpool.Pool, req WriteRequest) (audit.Decision, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Release()

	if err := setActorContext(ctx, conn.Conn(), req.ActorID, "manual_coaching_note", req.RequestID); err != nil {
		return "", err
	}

	// 1. Actor must have auth_active=true.
	var authActive bool
	err = conn.QueryRow(ctx,
		`SELECT auth_active FROM people WHERE id = $1`, req.ActorID,
	).Scan(&authActive)
	if errors.Is(err, pgx.ErrNoRows) {
		return audit.DenyInactiveAuth, nil
	}
	if err != nil {
		return "", fmt.Errorf("check actor: %w", err)
	}
	if !authActive {
		return audit.DenyInactiveAuth, nil
	}

	// 2. Actor must be the subject's current lead. If the actor has no
	//    active relationship as lead of the subject, deny_no_grant.
	var hasRelationship bool
	err = conn.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM relationships
			WHERE lead_id = $1 AND contractor_id = $2
			  AND ended_at IS NULL AND redacted_at IS NULL
		)`, req.ActorID, req.SubjectID,
	).Scan(&hasRelationship)
	if err != nil {
		return "", fmt.Errorf("check relationship: %w", err)
	}
	if !hasRelationship {
		return audit.DenyNoGrant, nil
	}

	// 3. Subject must have active consent for manual_coaching_note.
	var hasConsent bool
	err = conn.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM consents
			WHERE person_id = $1 AND purpose_name = 'manual_coaching_note'
			  AND revoked_at IS NULL AND redacted_at IS NULL
		)`, req.SubjectID,
	).Scan(&hasConsent)
	if err != nil {
		return "", fmt.Errorf("check consent: %w", err)
	}
	if !hasConsent {
		return audit.DenyConsentMissing, nil
	}

	return audit.Allow, nil
}

// applyWrite inserts envelope + payload + grant in a single transaction.
// All three INSERTs run under the actor's transaction context so the RLS
// INSERT policies see consistent app.actor_id/app.purpose/app.request_id.
func applyWrite(ctx context.Context, pool *pgxpool.Pool, req WriteRequest) (uuid.UUID, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	defer conn.Release()

	tx, err := conn.Begin(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := setActorContextTx(ctx, tx, req.ActorID, "manual_coaching_note", req.RequestID); err != nil {
		return uuid.Nil, err
	}

	var correctsArg any
	if req.CorrectsID != uuid.Nil {
		correctsArg = req.CorrectsID
	}

	// Generate the UUID client-side so we can INSERT without RETURNING.
	// RETURNING triggers the SELECT policy on the new row, which requires
	// an active visibility_grant — but no grant has been created yet
	// (the grant INSERT comes after this one). Client-side ID avoids the
	// chicken-and-egg.
	entryID := uuid.New()
	_, err = tx.Exec(ctx, `
		INSERT INTO timeline_entries
			(id, kind, subject_person_id, author_id, corrects_id)
		VALUES ($1, 'coaching_note', $2, $3, $4)`,
		entryID, req.SubjectID, req.ActorID, correctsArg,
	)
	if err != nil {
		return uuid.Nil, fmt.Errorf("insert timeline_entry: %w", err)
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO coaching_notes (timeline_entry_id, kind, body)
		VALUES ($1, $2, pgp_sym_encrypt($3, $4))`,
		entryID, req.Kind, req.Body, req.EncryptionKey,
	)
	if err != nil {
		return uuid.Nil, fmt.Errorf("insert coaching_note: %w", err)
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO visibility_grants
			(record_type, record_id, grantee_person_id, granted_by)
		VALUES ('coaching_note', $1, $2, $2)`,
		entryID, req.ActorID,
	)
	if err != nil {
		return uuid.Nil, fmt.Errorf("insert visibility_grant: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, fmt.Errorf("commit: %w", err)
	}

	return entryID, nil
}

// recordWriteAttempt writes a single audit row to audit.write_attempts.
// Commits in its own short transaction so the audit trail survives any
// later failure in the request lifecycle.
func recordWriteAttempt(
	ctx context.Context,
	pool *pgxpool.Pool,
	req WriteRequest,
	decision audit.Decision,
	outcome string,
	recordID uuid.UUID,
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

	if err := setActorContextTx(ctx, tx, req.ActorID, "manual_coaching_note", req.RequestID); err != nil {
		return err
	}

	var recordArg any
	if recordID != uuid.Nil {
		recordArg = recordID
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO audit.write_attempts
			(request_id, actor_id, purpose_name, record_type, record_id,
			 subject_person_id, decision, outcome)
		VALUES ($1, $2, 'manual_coaching_note', 'coaching_note', $3, $4, $5, $6)`,
		req.RequestID, req.ActorID, recordArg, req.SubjectID, decision, outcome,
	)
	if err != nil {
		return fmt.Errorf("insert write_attempt: %w", err)
	}

	return tx.Commit(ctx)
}

// setActorContext binds app.actor_id, app.purpose, app.request_id on the
// connection's *current* transaction. Used inside Acquire/QueryRow paths
// that don't open a Tx — pgx pool connections have an implicit per-query
// tx for set_config(..., true) to bind to, but we need a real Tx for the
// pre-check queries to share context. Use setActorContextTx for explicit
// transactions.
func setActorContext(ctx context.Context, conn *pgx.Conn, actor uuid.UUID, purpose string, request uuid.UUID) error {
	for _, kv := range []struct{ name, value string }{
		{"app.actor_id", actor.String()},
		{"app.purpose", purpose},
		{"app.request_id", request.String()},
	} {
		// set_config without is_local=true (third arg false) makes the
		// setting session-scoped, which is what we want for pre-check
		// reads that span multiple queries on the same connection.
		if _, err := conn.Exec(ctx, "SELECT set_config($1, $2, false)", kv.name, kv.value); err != nil {
			return fmt.Errorf("set %s: %w", kv.name, err)
		}
	}
	return nil
}

func setActorContextTx(ctx context.Context, tx pgx.Tx, actor uuid.UUID, purpose string, request uuid.UUID) error {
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
