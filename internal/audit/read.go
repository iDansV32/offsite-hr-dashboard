// Package audit implements the audited read primitive used by every
// privilege-gated read in the HR dashboard.
//
// The contract is the two-event model from Doc 3:
//
//  1. A read_authorization_decision row commits BEFORE any data is fetched.
//     It records who is reading, why, what, and the decision (an allow_* or
//     deny_* code). It commits in its own short transaction so the audit
//     trail survives any failure in the read that follows.
//
//  2. If the decision is an allow_* variant, a read_delivery_result row
//     commits AFTER the fetch completes or fails, in another short
//     transaction. Its outcome is one of: delivered, failed, partial,
//     timeout, cancelled. Denied reads do not produce delivery rows — they
//     never attempted to fetch.
//
// Both rows share request_id. The unique index on
// read_delivery_results.request_id enforces "at most one terminal delivery
// per authorized request" at the database layer.
//
// Callers supply two closures: a Decider that returns the authorization
// outcome, and a Fetcher invoked only when the decision is an allow. The
// audit package is generic over what is being read; it does not know about
// coaching notes, pulse responses, packets, or anything else. That keeps
// the audited path identical regardless of record kind.
package audit

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrEmptyOutcome is returned (joined with any fetcher error) when a Fetcher
// returns the zero Outcome value. The audit row is still written as Failed —
// the invariant "every allow has exactly one delivery event" holds — but the
// caller is told that the fetcher's contract was violated and the recorded
// outcome may not reflect reality.
var ErrEmptyOutcome = errors.New("audit: fetcher returned empty outcome; recorded as failed")

// Decision is one of the canonical decision codes from
// docs/hr-dashboard-access-control-fixture-matrix.md §"Audit Decision
// Codes". Adding a new code requires a written amendment to Doc 3 AND a
// matching entry added to the audit_decision Postgres enum.
type Decision string

const (
	Allow                     Decision = "allow"
	AllowRedacted             Decision = "allow_redacted"
	AllowBreakGlass           Decision = "allow_break_glass"
	AllowRedactedBreakGlass   Decision = "allow_redacted_break_glass"
	AllowSubjectAuditView     Decision = "allow_subject_audit_view"
	DenyNoGrant               Decision = "deny_no_grant"
	DenyInactiveAuth          Decision = "deny_inactive_auth"
	DenyNoBreakGlass          Decision = "deny_no_break_glass"
	DenyBreakGlassReadOnly    Decision = "deny_break_glass_read_only"
	DenyPurposeInvalidForKind Decision = "deny_purpose_invalid_for_kind"
	DenyPolicyReviewRequired  Decision = "deny_policy_review_required"
	DenyConsentMissing        Decision = "deny_consent_missing"
	// Added in step 7.1 for the redaction-request flow:
	DenyAlreadyPending  Decision = "deny_already_pending"
	DenyAlreadyRedacted Decision = "deny_already_redacted"
)

// IsAllow reports whether this decision should result in a fetch + delivery
// event. Matches the audit_decision enum naming convention exactly.
func (d Decision) IsAllow() bool {
	return strings.HasPrefix(string(d), "allow")
}

// Outcome is the terminal state of an allowed read's retrieval, recorded in
// the delivery event.
type Outcome string

const (
	Delivered Outcome = "delivered"
	Failed    Outcome = "failed"
	Partial   Outcome = "partial"
	Timeout   Outcome = "timeout"
	Cancelled Outcome = "cancelled"
)

// ReadRequest is the context for one audited read attempt.
type ReadRequest struct {
	ActorID       uuid.UUID
	PurposeName   string
	RequestID     uuid.UUID
	RecordType    string    // one of the record_type enum values
	RecordID      uuid.UUID // the record being read
	SubjectID     uuid.UUID // who the record is about; uuid.Nil if not applicable
	Justification string    // optional; populated for break-glass purposes
}

// DeciderExtras carries metadata a Decider discovers while computing the
// decision and that should land on the audit row. Fields are optional;
// non-zero values override the corresponding fields on the ReadRequest
// before audit rows are written. Lets a decider that has to look the
// record up to decide (e.g., to read its subject) propagate that into
// audit without the caller having to know the subject up front.
//
// RecordID is useful when the caller can only identify the target
// indirectly — e.g., the redaction-review read knows the
// redaction_request id at the API boundary but the audit semantics
// want to point at the underlying coaching note's timeline_entry id.
// The decider does the resolve, and the audit rows pick up the
// authoritative pointer.
type DeciderExtras struct {
	SubjectID uuid.UUID // overrides ReadRequest.SubjectID when non-nil
	RecordID  uuid.UUID // overrides ReadRequest.RecordID when non-nil
}

type (
	// Decider returns the authorization outcome for a read request plus
	// any extras to fold into the audit row. Errors from Decider are
	// propagated to the caller; no audit row is written when the decider
	// itself fails (the request is treated as never having reached the
	// audit boundary).
	Decider func(ctx context.Context) (Decision, DeciderExtras, error)

	// Fetcher performs the actual retrieval and returns the terminal
	// outcome plus the payload bytes. It is invoked only when the decider
	// returned an allow_* decision. A Fetcher must always return an
	// Outcome; returning the zero Outcome is coerced to Failed so the
	// invariant "every allow has exactly one delivery event" holds.
	Fetcher func(ctx context.Context) (Outcome, []byte, error)
)

// Result is what ReadRecord returns. Outcome and Payload are only populated
// when Decision is an allow_*.
type Result struct {
	Decision Decision
	Outcome  Outcome
	Payload  []byte
}

// ReadRecord runs an audited read. The pool must be configured to connect
// as hr_dashboard_app; the audit INSERT policy will reject writes from
// other roles. Each audit row is written in its own committed transaction.
//
// Error semantics:
//   - If decide() returns an error, no audit row is written; the error is
//     returned. (Use case: an internal policy lookup failed before the
//     authorization step.)
//   - If writing the authorization row fails, no fetch happens.
//   - If fetch() returns an error, the delivery row still records the
//     outcome the fetcher reported (or Failed if outcome was empty), and
//     the fetch error is returned alongside the result.
func ReadRecord(
	ctx context.Context,
	pool *pgxpool.Pool,
	req ReadRequest,
	decide Decider,
	fetch Fetcher,
) (*Result, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}

	decision, extras, err := decide(ctx)
	if err != nil {
		return nil, fmt.Errorf("audit: decide: %w", err)
	}

	// Fold decider-discovered metadata into the request before audit
	// lands. Both writeAuthorization and writeDelivery read from the
	// (now-overridden) req struct, so authorization and delivery rows
	// reference the same logical target.
	if extras.SubjectID != uuid.Nil {
		req.SubjectID = extras.SubjectID
	}
	if extras.RecordID != uuid.Nil {
		req.RecordID = extras.RecordID
	}

	if err := writeAuthorization(ctx, pool, req, decision); err != nil {
		return nil, fmt.Errorf("audit: write authorization: %w", err)
	}

	res := &Result{Decision: decision}

	if !decision.IsAllow() {
		return res, nil
	}

	outcome, payload, fetchErr := fetch(ctx)
	var emptyOutcomeErr error
	if outcome == "" {
		// Coerce to Failed so the invariant "every allow has exactly one
		// delivery event" holds, AND surface the contract violation to the
		// caller so they don't silently lose information about the read.
		outcome = Failed
		emptyOutcomeErr = ErrEmptyOutcome
	}

	if err := writeDelivery(ctx, pool, req, outcome); err != nil {
		return nil, fmt.Errorf("audit: write delivery: %w", err)
	}

	res.Outcome = outcome
	res.Payload = payload
	return res, errors.Join(fetchErr, emptyOutcomeErr)
}

func (r ReadRequest) validate() error {
	if r.RequestID == uuid.Nil {
		return fmt.Errorf("audit: ReadRequest.RequestID is required")
	}
	if r.ActorID == uuid.Nil {
		return fmt.Errorf("audit: ReadRequest.ActorID is required")
	}
	if r.PurposeName == "" {
		return fmt.Errorf("audit: ReadRequest.PurposeName is required")
	}
	if r.RecordType == "" {
		return fmt.Errorf("audit: ReadRequest.RecordType is required")
	}
	if r.RecordID == uuid.Nil {
		return fmt.Errorf("audit: ReadRequest.RecordID is required")
	}
	return nil
}

func writeAuthorization(ctx context.Context, pool *pgxpool.Pool, req ReadRequest, decision Decision) error {
	return runInTx(ctx, pool, req, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO audit.read_authorization_decisions
				(request_id, actor_id, purpose_name, record_type, record_id,
				 subject_person_id, decision, justification)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			req.RequestID, req.ActorID, req.PurposeName,
			req.RecordType, req.RecordID,
			nullableUUID(req.SubjectID), decision, nullableString(req.Justification),
		)
		return err
	})
}

func writeDelivery(ctx context.Context, pool *pgxpool.Pool, req ReadRequest, outcome Outcome) error {
	return runInTx(ctx, pool, req, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO audit.read_delivery_results
				(request_id, actor_id, purpose_name, subject_person_id, outcome)
			VALUES ($1, $2, $3, $4, $5)`,
			req.RequestID, req.ActorID, req.PurposeName,
			nullableUUID(req.SubjectID), outcome,
		)
		return err
	})
}

// runInTx acquires a connection, opens a transaction, binds the actor
// context as transaction-scoped settings, runs fn, and commits. Each audit
// write uses its own short transaction so the row cannot be rolled back by
// a failure in the read path elsewhere.
//
// set_config(..., true) is the parameterized equivalent of SET LOCAL: the
// setting is scoped to the current transaction and supports parameter
// binding, which avoids concatenating actor IDs into SQL strings.
func runInTx(
	ctx context.Context,
	pool *pgxpool.Pool,
	req ReadRequest,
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

	for _, kv := range []struct{ name, value string }{
		{"app.actor_id", req.ActorID.String()},
		{"app.purpose", req.PurposeName},
		{"app.request_id", req.RequestID.String()},
	} {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", kv.name, kv.value); err != nil {
			return err
		}
	}

	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func nullableUUID(u uuid.UUID) any {
	if u == uuid.Nil {
		return nil
	}
	return u
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
