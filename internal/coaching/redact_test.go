package coaching_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/audit"
	"offsite.com/hr-dashboard/internal/coaching"
	"offsite.com/hr-dashboard/internal/testharness"
)

// seedRedaction extends the base scenario with a policy_owner role.
// The base seed() helper already creates an `admin` person; this one
// adds a real policy_owner row and seeds a note ready for redaction.
type redactScenario struct {
	*scenario
	policyOwner uuid.UUID
	noteID      uuid.UUID
}

func seedRedaction(ctx context.Context, t *testing.T, h *testharness.Harness) *redactScenario {
	t.Helper()
	base := seed(ctx, t, h.Migration)

	policyOwner := insertPerson(ctx, t, h.Migration, "policy_owner", "P")

	written, err := coaching.WriteManualCoachingNote(ctx, h.App, coaching.WriteRequest{
		ActorID:       base.lead1,
		SubjectID:     base.contractorA,
		RequestID:     uuid.New(),
		Body:          "to be redacted",
		Kind:          "shared",
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("seed write: %v", err)
	}

	return &redactScenario{scenario: base, policyOwner: policyOwner, noteID: written.RecordID}
}

// TestRedact_PolicyOwnerSucceeds: P (policy_owner) redacts L1's note
// about A. Doc 3 row:
// P | note_redact | redact N-shared-A | redacted | allow | M1
func TestRedact_PolicyOwnerSucceeds(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	redactReqID := uuid.New()
	res, err := coaching.RedactCoachingNote(ctx, h.App, coaching.RedactRequest{
		ActorID:   rs.policyOwner,
		RecordID:  rs.noteID,
		RequestID: redactReqID,
		Reason:    "test redaction",
	})
	if err != nil {
		t.Fatalf("RedactCoachingNote: %v", err)
	}
	if res.Decision != audit.Allow {
		t.Errorf("decision: got %q, want allow", res.Decision)
	}

	// Verify the row is now redacted.
	var redactedAt *string
	var redactedBy *uuid.UUID
	if err := h.Migration.QueryRow(ctx,
		`SELECT redacted_at::text, redacted_by FROM timeline_entries WHERE id = $1`,
		rs.noteID,
	).Scan(&redactedAt, &redactedBy); err != nil {
		t.Fatalf("query record: %v", err)
	}
	if redactedAt == nil || *redactedAt == "" {
		t.Error("redacted_at not set")
	}
	if redactedBy == nil || *redactedBy != rs.policyOwner {
		t.Errorf("redacted_by: got %v, want %s", redactedBy, rs.policyOwner)
	}

	// Audit row exists with outcome=redacted.
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.write_attempts
		WHERE request_id = $1 AND decision = 'allow' AND outcome = 'redacted' AND actor_id = $2`,
		1, redactReqID, rs.policyOwner)
}

// TestRedact_LeadDenied: a lead (not policy_owner) attempting to redact
// gets DenyPolicyReviewRequired and ErrUniformNotFound. Doc 3 row:
// L1 | note_redact | redact N-shared-A | denied | deny_policy_review_required | M1
func TestRedact_LeadDenied(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	res, err := coaching.RedactCoachingNote(ctx, h.App, coaching.RedactRequest{
		ActorID:   rs.lead1,
		RecordID:  rs.noteID,
		RequestID: uuid.New(),
	})
	if !errors.Is(err, coaching.ErrUniformNotFound) {
		t.Fatalf("err: got %v, want ErrUniformNotFound", err)
	}
	if res.Decision != audit.DenyPolicyReviewRequired {
		t.Errorf("decision: got %q, want deny_policy_review_required", res.Decision)
	}

	// Record was not actually redacted.
	var redactedAt *string
	if err := h.Migration.QueryRow(ctx,
		`SELECT redacted_at::text FROM timeline_entries WHERE id = $1`,
		rs.noteID,
	).Scan(&redactedAt); err != nil {
		t.Fatalf("query: %v", err)
	}
	if redactedAt != nil {
		t.Error("record was redacted despite deny")
	}

	// Deny audit row exists.
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.write_attempts
		WHERE actor_id = $1 AND decision = 'deny_policy_review_required' AND outcome = 'denied'`,
		1, rs.lead1)
}

// TestRedact_AdminDenied: admin (with role=admin) cannot redact even
// with break-glass — redaction is policy-owner authority, distinct from
// admin emergency read access. Doc 3 row:
// E (+justification) | note_redact | redact N-shared-A | denied | deny_policy_review_required | M1
func TestRedact_AdminDenied(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	res, err := coaching.RedactCoachingNote(ctx, h.App, coaching.RedactRequest{
		ActorID:   rs.admin,
		RecordID:  rs.noteID,
		RequestID: uuid.New(),
		Reason:    "admin attempting via break-glass — should be denied",
	})
	if !errors.Is(err, coaching.ErrUniformNotFound) {
		t.Fatalf("err: got %v, want ErrUniformNotFound", err)
	}
	if res.Decision != audit.DenyPolicyReviewRequired {
		t.Errorf("decision: got %q, want deny_policy_review_required", res.Decision)
	}

	// Deny audit row exists, with the justification recorded as detail.
	var detail *string
	if err := h.Migration.QueryRow(ctx, `
		SELECT detail FROM audit.write_attempts
		WHERE actor_id = $1 AND decision = 'deny_policy_review_required'`,
		rs.admin,
	).Scan(&detail); err != nil {
		t.Fatalf("query audit: %v", err)
	}
	if detail == nil || *detail == "" {
		t.Error("detail not recorded on deny audit row")
	}
}

// TestRedact_AlreadyRedactedDenied: a record that's already redacted
// cannot be redacted again. The decider returns DenyPolicyReviewRequired
// (no state change is the right answer).
func TestRedact_AlreadyRedactedDenied(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	// First redaction succeeds.
	if _, err := coaching.RedactCoachingNote(ctx, h.App, coaching.RedactRequest{
		ActorID:   rs.policyOwner,
		RecordID:  rs.noteID,
		RequestID: uuid.New(),
	}); err != nil {
		t.Fatalf("first redact: %v", err)
	}

	// Second attempt: deny.
	res, err := coaching.RedactCoachingNote(ctx, h.App, coaching.RedactRequest{
		ActorID:   rs.policyOwner,
		RecordID:  rs.noteID,
		RequestID: uuid.New(),
	})
	if !errors.Is(err, coaching.ErrUniformNotFound) {
		t.Fatalf("second redact err: got %v, want ErrUniformNotFound", err)
	}
	if res.Decision != audit.DenyPolicyReviewRequired {
		t.Errorf("decision: got %q, want deny_policy_review_required", res.Decision)
	}
}

// TestRedact_ReadOfRedactedReturnsAllowRedacted: after redaction, a
// legitimate read by the lead (who has the grant) returns
// AllowRedacted with empty body. The encrypted body is preserved on
// disk but not exposed.
func TestRedact_ReadOfRedactedReturnsAllowRedacted(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	// Redact as policy_owner.
	if _, err := coaching.RedactCoachingNote(ctx, h.App, coaching.RedactRequest{
		ActorID:   rs.policyOwner,
		RecordID:  rs.noteID,
		RequestID: uuid.New(),
	}); err != nil {
		t.Fatalf("redact: %v", err)
	}

	// Lead reads.
	res, err := coaching.ReadCoachingNote(ctx, h.App, coaching.ReadRequest{
		ActorID:       rs.lead1,
		RecordID:      rs.noteID,
		RequestID:     uuid.New(),
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if res.Decision != audit.AllowRedacted {
		t.Errorf("decision: got %q, want allow_redacted", res.Decision)
	}
	if !res.Redacted {
		t.Error("Redacted flag false")
	}
	if res.Body != "" {
		t.Errorf("body should be empty for redacted, got %q", res.Body)
	}

	// Confirm the encrypted body is still on disk (not erased).
	var bodyLen int
	if err := h.Migration.QueryRow(ctx,
		`SELECT length(body) FROM coaching_notes WHERE timeline_entry_id = $1`,
		rs.noteID,
	).Scan(&bodyLen); err != nil {
		t.Fatalf("query body length: %v", err)
	}
	if bodyLen == 0 {
		t.Error("encrypted body was erased; tombstone at M1 should preserve it")
	}
}

// TestRedact_MigrationCannotUpdateAnymore: after step 6 dropped the
// step-5 migration-scoped UPDATE convenience policy, an UPDATE issued
// as the migration role matches zero rows (RLS rejects, no policy
// allows). The migration role's table-level UPDATE *privilege* is
// kept because the FK enforcement on coaching_notes → timeline_entries
// requires it; the privilege without a policy is the correct
// combination — UPDATE statements run, but mutate nothing.
func TestRedact_MigrationCannotUpdateAnymore(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	ct, err := h.Migration.Exec(ctx,
		`UPDATE timeline_entries SET redacted_at = NOW(), redacted_by = $1 WHERE id = $2`,
		rs.policyOwner, rs.noteID,
	)
	if err != nil {
		t.Fatalf("UPDATE errored unexpectedly: %v", err)
	}
	if ct.RowsAffected() != 0 {
		t.Errorf("UPDATE affected %d rows; want 0 (no policy should allow migration role to redact)", ct.RowsAffected())
	}

	// Confirm the record is still not redacted.
	var redactedAt *string
	if err := h.Migration.QueryRow(ctx,
		`SELECT redacted_at::text FROM timeline_entries WHERE id = $1`,
		rs.noteID,
	).Scan(&redactedAt); err != nil {
		t.Fatalf("query: %v", err)
	}
	if redactedAt != nil {
		t.Error("record was redacted by migration role despite policy removal")
	}
}

// TestRedact_AppRoleCannotUpdateNonRedactionColumns: the column-level
// UPDATE grant on timeline_entries restricts the app role to
// (redacted_at, redacted_by). Even with a policy_owner context, an
// UPDATE that touches another column must fail at the privilege layer.
func TestRedact_AppRoleCannotUpdateNonRedactionColumns(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	conn, err := h.App.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()

	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, kv := range []struct{ name, value string }{
		{"app.actor_id", rs.policyOwner.String()},
		{"app.purpose", "note_redact"},
		{"app.request_id", uuid.New().String()},
	} {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", kv.name, kv.value); err != nil {
			t.Fatalf("set %s: %v", kv.name, err)
		}
	}

	// Attempt to change author_id (not a redaction column). Must fail
	// at the column-level GRANT, regardless of RLS policies.
	_, err = tx.Exec(ctx,
		`UPDATE timeline_entries SET author_id = $1 WHERE id = $2`,
		rs.policyOwner, rs.noteID,
	)
	if err == nil {
		t.Fatal("UPDATE author_id succeeded; expected privilege denial")
	}
	if !isPermissionError(err) {
		t.Fatalf("expected permission error on non-redaction column UPDATE, got: %v", err)
	}
}

// Use the helpers already defined in containment_test.go:
//   - isRLSViolation
// And in coaching_test.go:
//   - insertPerson
//   - assertCount
//   - mustExec
// And introduce a local isPermissionError if not already present in
// the package's test helpers.
func isPermissionError(err error) bool {
	// 42501 covers both RLS and column/table privilege denials in
	// Postgres. The containment-test isRLSViolation also matches 42501,
	// which is fine: for the redact test we just want "the privilege
	// or policy denied this" — either is acceptable.
	return isRLSViolation(err)
}
