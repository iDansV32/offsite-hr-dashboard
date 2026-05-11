package coaching_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
	"offsite.com/hr-dashboard/internal/coaching"
	"offsite.com/hr-dashboard/internal/testharness"
)

// scenario captures the people + relationships + consents fixture needed
// for one test. Each test gets a fresh scenario seeded under a transaction
// that rolls back, keeping the DB clean across runs.
type scenario struct {
	lead1, lead2, lead_unassigned uuid.UUID
	contractorA, contractorB, contractorC uuid.UUID
	// admin role; not used in M1 read/write paths but seeded so the fixture
	// shape matches Doc 3.
	admin uuid.UUID
}

const testEncryptionKey = "test-key-not-for-production"

// seed installs a fresh Doc 3 people + relationship + consent fixture
// using random UUIDs each call. No cleanup is performed: every test gets
// distinct subjects, so data accumulation between tests doesn't cause
// conflicts. Local dev can `make db-reset`; CI runs against a fresh DB.
// Audit rows are append-only by design (no DELETE policy) so they can't
// be removed in test teardown anyway.
func seed(ctx context.Context, t *testing.T, pool *pgxpool.Pool) *scenario {
	t.Helper()
	s := &scenario{
		lead1:           insertPerson(ctx, t, pool, "lead", "L1"),
		lead2:           insertPerson(ctx, t, pool, "lead", "L2"),
		lead_unassigned: insertPerson(ctx, t, pool, "lead", "LF"),
		contractorA:     insertPerson(ctx, t, pool, "contractor", "A"),
		contractorB:     insertPerson(ctx, t, pool, "contractor", "B"),
		contractorC:     insertPerson(ctx, t, pool, "contractor", "C"),
		admin:           insertPerson(ctx, t, pool, "admin", "E"),
	}

	// Relationships per fixture: L1 leads A and B; L2 leads C.
	mustExec(ctx, t, pool,
		`INSERT INTO relationships (contractor_id, lead_id) VALUES ($1, $2)`,
		s.contractorA, s.lead1)
	mustExec(ctx, t, pool,
		`INSERT INTO relationships (contractor_id, lead_id) VALUES ($1, $2)`,
		s.contractorB, s.lead1)
	mustExec(ctx, t, pool,
		`INSERT INTO relationships (contractor_id, lead_id) VALUES ($1, $2)`,
		s.contractorC, s.lead2)

	// Consents: A and C have manual_coaching_note + timeline_view granted.
	// B has timeline_view granted and manual_coaching_note revoked (the
	// fixture's deny_consent_missing case).
	for _, person := range []uuid.UUID{s.contractorA, s.contractorC} {
		mustExec(ctx, t, pool, `
			INSERT INTO consents (person_id, source, purpose_name)
			VALUES ($1, 'direct', 'manual_coaching_note')`, person)
		mustExec(ctx, t, pool, `
			INSERT INTO consents (person_id, source, purpose_name)
			VALUES ($1, 'direct', 'timeline_view')`, person)
	}
	mustExec(ctx, t, pool, `
		INSERT INTO consents (person_id, source, purpose_name, revoked_at)
		VALUES ($1, 'direct', 'manual_coaching_note', NOW())`,
		s.contractorB)
	mustExec(ctx, t, pool, `
		INSERT INTO consents (person_id, source, purpose_name)
		VALUES ($1, 'direct', 'timeline_view')`, s.contractorB)

	return s
}

// TestWriteManualCoachingNote_LeadOnAssignedContractor: L1 (lead of A)
// writes a shared note about A. Doc 3 row:
// L1 | manual_coaching_note | create note about A | created | allow
func TestWriteManualCoachingNote_LeadOnAssignedContractor(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seed(ctx, t, h.Migration)

	res, err := coaching.WriteManualCoachingNote(ctx, h.App, coaching.WriteRequest{
		ActorID:       s.lead1,
		SubjectID:     s.contractorA,
		RequestID:     uuid.New(),
		Body:          "good 1:1 with A this week",
		Kind:          "shared",
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("WriteManualCoachingNote: %v", err)
	}
	if res.Decision != audit.Allow {
		t.Errorf("decision: got %q, want allow", res.Decision)
	}
	if res.RecordID == uuid.Nil {
		t.Error("RecordID should be set on allow")
	}

	// Verify the three rows landed: timeline_entry, coaching_note, grant.
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM timeline_entries WHERE id = $1`, 1, res.RecordID)
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM coaching_notes WHERE timeline_entry_id = $1`, 1, res.RecordID)
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM visibility_grants WHERE record_id = $1 AND grantee_person_id = $2`,
		1, res.RecordID, s.lead1)
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM audit.write_attempts WHERE record_id = $1 AND outcome = 'created'`,
		1, res.RecordID)
}

// TestWriteManualCoachingNote_LeadOnNonAssigned: L2 tries to write a note
// about A (assigned to L1). Doc 3 row:
// L2 | manual_coaching_note | create note about A | uniform_not_found | deny_no_grant
func TestWriteManualCoachingNote_LeadOnNonAssigned(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seed(ctx, t, h.Migration)

	res, err := coaching.WriteManualCoachingNote(ctx, h.App, coaching.WriteRequest{
		ActorID:       s.lead2,
		SubjectID:     s.contractorA,
		RequestID:     uuid.New(),
		Body:          "trying to write about A",
		Kind:          "shared",
		EncryptionKey: testEncryptionKey,
	})
	if !errors.Is(err, coaching.ErrUniformNotFound) {
		t.Fatalf("err: got %v, want ErrUniformNotFound", err)
	}
	if res.Decision != audit.DenyNoGrant {
		t.Errorf("decision: got %q, want deny_no_grant", res.Decision)
	}
	if res.RecordID != uuid.Nil {
		t.Error("RecordID should be nil on deny")
	}

	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM audit.write_attempts WHERE actor_id = $1 AND decision = 'deny_no_grant' AND outcome = 'denied'`,
		1, s.lead2)
}

// TestWriteManualCoachingNote_ConsentRevoked: L1 (B's lead) tries to write
// a note about B who has revoked manual_coaching_note consent. Doc 3 row:
// L1 | manual_coaching_note | create note about B | uniform_not_found | deny_consent_missing
func TestWriteManualCoachingNote_ConsentRevoked(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seed(ctx, t, h.Migration)

	res, err := coaching.WriteManualCoachingNote(ctx, h.App, coaching.WriteRequest{
		ActorID:       s.lead1,
		SubjectID:     s.contractorB,
		RequestID:     uuid.New(),
		Body:          "note about B post-revocation",
		Kind:          "shared",
		EncryptionKey: testEncryptionKey,
	})
	if !errors.Is(err, coaching.ErrUniformNotFound) {
		t.Fatalf("err: got %v, want ErrUniformNotFound", err)
	}
	if res.Decision != audit.DenyConsentMissing {
		t.Errorf("decision: got %q, want deny_consent_missing", res.Decision)
	}
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM audit.write_attempts WHERE actor_id = $1 AND decision = 'deny_consent_missing'`,
		1, s.lead1)
}

// TestReadCoachingNote_LeadReadsOwnSubject: write a note about A, then
// L1 reads it back. Doc 3 row:
// L1 | timeline_view | N-shared-A | read | allow
func TestReadCoachingNote_LeadReadsOwnSubject(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seed(ctx, t, h.Migration)

	written, err := coaching.WriteManualCoachingNote(ctx, h.App, coaching.WriteRequest{
		ActorID:       s.lead1,
		SubjectID:     s.contractorA,
		RequestID:     uuid.New(),
		Body:          "secret coaching observations",
		Kind:          "shared",
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("seed write: %v", err)
	}

	res, err := coaching.ReadCoachingNote(ctx, h.App, coaching.ReadRequest{
		ActorID:       s.lead1,
		RecordID:      written.RecordID,
		RequestID:     uuid.New(),
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("ReadCoachingNote: %v", err)
	}
	if res.Decision != audit.Allow {
		t.Errorf("decision: got %q, want allow", res.Decision)
	}
	if res.Body != "secret coaching observations" {
		t.Errorf("body: got %q, want %q", res.Body, "secret coaching observations")
	}

	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM audit.read_authorization_decisions
		 WHERE actor_id = $1 AND record_id = $2 AND decision = 'allow'`,
		1, s.lead1, written.RecordID)
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM audit.read_delivery_results
		 WHERE actor_id = $1 AND outcome = 'delivered'`,
		1, s.lead1)
}

// TestReadCoachingNote_LeadReadsOtherLeadsSubject: L2 attempts to read a
// note about A. Doc 3 row:
// L2 | timeline_view | N-shared-A | uniform_not_found | deny_no_grant
func TestReadCoachingNote_LeadReadsOtherLeadsSubject(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seed(ctx, t, h.Migration)

	written, err := coaching.WriteManualCoachingNote(ctx, h.App, coaching.WriteRequest{
		ActorID:       s.lead1,
		SubjectID:     s.contractorA,
		RequestID:     uuid.New(),
		Body:          "private to L1",
		Kind:          "private",
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("seed write: %v", err)
	}

	res, err := coaching.ReadCoachingNote(ctx, h.App, coaching.ReadRequest{
		ActorID:       s.lead2,
		RecordID:      written.RecordID,
		RequestID:     uuid.New(),
		EncryptionKey: testEncryptionKey,
	})
	if !errors.Is(err, coaching.ErrUniformNotFound) {
		t.Fatalf("err: got %v, want ErrUniformNotFound", err)
	}
	if res.Decision != audit.DenyNoGrant {
		t.Errorf("decision: got %q, want deny_no_grant", res.Decision)
	}
	if res.Body != "" {
		t.Errorf("body should be empty on deny, got %q", res.Body)
	}
}

// TestReadCoachingNote_ConsentRevokedDenied: a note written about B
// while B had manual_coaching_note consent is still on disk after B
// revokes that consent. The lead reading it now gets a uniform
// not-found shape and audit records the true reason
// (deny_consent_missing). Mirrors the v2.0 fixture matrix row for
// N-shared-B + L1.
//
// This is the read-side counterpart to
// TestWriteManualCoachingNote_ConsentRevoked. M2.5 added this test
// to close the matrix gap surfaced by the M2.5 access-control
// refresh — the decision code was implemented in the read decider
// (ReadCoachingNote) but no test asserted it.
func TestReadCoachingNote_ConsentRevokedDenied(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seed(ctx, t, h.Migration)

	// seed() leaves B with manual_coaching_note REVOKED. Lift the
	// revocation temporarily so we can write a note "from before
	// the revocation," then re-revoke. This models N-shared-B's
	// fixture description literally: "created before B revoked
	// consent."
	mustExec(ctx, t, h.Migration,
		`UPDATE consents SET revoked_at = NULL
		 WHERE person_id = $1 AND purpose_name = 'manual_coaching_note'`,
		s.contractorB)

	written, err := coaching.WriteManualCoachingNote(ctx, h.App, coaching.WriteRequest{
		ActorID:       s.lead1,
		SubjectID:     s.contractorB,
		RequestID:     uuid.New(),
		Body:          "pre-revocation observation",
		Kind:          "shared",
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("seed write: %v", err)
	}

	// Re-revoke. The note persists; future reads should deny.
	mustExec(ctx, t, h.Migration,
		`UPDATE consents SET revoked_at = NOW()
		 WHERE person_id = $1 AND purpose_name = 'manual_coaching_note'`,
		s.contractorB)

	readReqID := uuid.New()
	res, err := coaching.ReadCoachingNote(ctx, h.App, coaching.ReadRequest{
		ActorID:       s.lead1,
		RecordID:      written.RecordID,
		RequestID:     readReqID,
		EncryptionKey: testEncryptionKey,
	})
	if !errors.Is(err, coaching.ErrUniformNotFound) {
		t.Fatalf("err: got %v, want ErrUniformNotFound", err)
	}
	if res.Decision != audit.DenyConsentMissing {
		t.Errorf("decision: got %q, want deny_consent_missing", res.Decision)
	}
	if res.Body != "" {
		t.Errorf("body should be empty on deny, got %q", res.Body)
	}

	// Audit row records the true reason (consent_missing), not the
	// uniform external shape. Authorization row only — no delivery
	// row, since the read was denied.
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_authorization_decisions
		WHERE request_id = $1 AND decision = 'deny_consent_missing'`,
		1, readReqID)
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_delivery_results
		WHERE request_id = $1`,
		0, readReqID)
}

// (TestReadCoachingNote_RedactedRecord was removed in step 6: its
// scenario is covered by TestRedact_ReadOfRedactedReturnsAllowRedacted
// in redact_test.go, which uses the real RedactCoachingNote write path
// instead of the dropped step-5 migration UPDATE convenience.)

// TestCorrectionEntry: a correction is a new timeline_entries row with
// corrects_id pointing at the original. The original row is not mutated.
func TestCorrectionEntry(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seed(ctx, t, h.Migration)

	// First, write an original note.
	original, err := coaching.WriteManualCoachingNote(ctx, h.App, coaching.WriteRequest{
		ActorID:       s.lead1,
		SubjectID:     s.contractorA,
		RequestID:     uuid.New(),
		Body:          "original observation",
		Kind:          "shared",
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("write original: %v", err)
	}

	// Now write a correction.
	correction, err := coaching.WriteManualCoachingNote(ctx, h.App, coaching.WriteRequest{
		ActorID:       s.lead1,
		SubjectID:     s.contractorA,
		RequestID:     uuid.New(),
		Body:          "correction: i mis-stated the date",
		Kind:          "shared",
		CorrectsID:    original.RecordID,
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("write correction: %v", err)
	}

	// Original row should be unchanged: still has body, no redaction.
	var origRedacted *string
	if err := h.Migration.QueryRow(ctx,
		`SELECT redacted_at::text FROM timeline_entries WHERE id = $1`,
		original.RecordID).Scan(&origRedacted); err != nil {
		t.Fatalf("query original: %v", err)
	}
	if origRedacted != nil {
		t.Error("original row was mutated; correction must not touch it")
	}

	// Correction row should reference original.
	var correctsID uuid.UUID
	if err := h.Migration.QueryRow(ctx,
		`SELECT corrects_id FROM timeline_entries WHERE id = $1`,
		correction.RecordID).Scan(&correctsID); err != nil {
		t.Fatalf("query correction: %v", err)
	}
	if correctsID != original.RecordID {
		t.Errorf("corrects_id: got %s, want %s", correctsID, original.RecordID)
	}
}

// ---- helpers ----

func insertPerson(ctx context.Context, t *testing.T, pool *pgxpool.Pool, role, name string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(ctx, `
		INSERT INTO people (role, display_name, identity_source)
		VALUES ($1, $2, 'magic_link') RETURNING id`, role, name).Scan(&id)
	if err != nil {
		t.Fatalf("insert person %s: %v", name, err)
	}
	return id
}

func mustExec(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

func assertCount(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sql string, want int, args ...any) {
	t.Helper()
	var got int
	if err := pool.QueryRow(ctx, sql, args...).Scan(&got); err != nil {
		t.Fatalf("count query %q: %v", sql, err)
	}
	if got != want {
		t.Errorf("count: got %d, want %d (query: %s)", got, want, sql)
	}
}
