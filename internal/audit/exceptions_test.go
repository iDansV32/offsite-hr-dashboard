package audit_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
	"offsite.com/hr-dashboard/internal/testharness"
)

// TestScanOrphanedAuditRecordIDs_Mechanism proves the scanner
// correctly identifies orphan audit rows AND correctly passes on
// rows that resolve.
//
// Two audit rows are driven through audit.ReadRecord in the same
// test:
//
//  1. A read against a real person's id under record_type=person_profile
//     (real → resolves → must NOT surface as an orphan).
//  2. A read against a freshly-minted random uuid for record_type
//     person_profile (no people row exists → must surface as an
//     orphan).
//
// The test then asserts the scanner returns exactly the
// orphan request_id and not the resolving one.
//
// The scanner reads from the entire audit corpus, so other tests
// in this package may produce additional orphan rows (some audit
// tests intentionally use random record_ids while exercising the
// audit primitive itself). The assertions filter the scan results
// down to the request_ids this test created so other test noise
// does not influence the verdict here.
//
// record_type=person_profile is chosen because the canonical
// backing table is people(id), which the same actor row we
// insert below populates; one insert lets us exercise both the
// "real id resolves" and "fake id orphans" paths without needing
// a second backing table.
func TestScanOrphanedAuditRecordIDs_Mechanism(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	actor := insertScannerActor(ctx, t, h.Migration)
	// actor itself is a people row — perfect target for a
	// person_profile read (record_type=person_profile, record_id=people.id).
	realPersonID := actor
	fakePersonID := uuid.New()

	resolvingReqID := uuid.New()
	orphanReqID := uuid.New()

	driveAllow(t, ctx, h.App, actor, resolvingReqID, "person_profile", realPersonID)
	driveAllow(t, ctx, h.App, actor, orphanReqID, "person_profile", fakePersonID)

	orphans, err := audit.ScanOrphanedAuditRecordIDs(ctx, h.Migration)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}

	saw := map[uuid.UUID]audit.OrphanRow{}
	for _, o := range orphans {
		saw[o.RequestID] = o
	}

	if _, ok := saw[resolvingReqID]; ok {
		t.Errorf("scanner flagged the resolving request_id %s as an orphan — false positive: a real person_profile id was scanned correctly.",
			resolvingReqID)
	}
	got, ok := saw[orphanReqID]
	if !ok {
		t.Fatalf("scanner failed to flag orphan request_id %s — it points at non-existent person_profile id %s.",
			orphanReqID, fakePersonID)
	}
	if got.RecordType != "person_profile" {
		t.Errorf("orphan record_type: got %q, want %q", got.RecordType, "person_profile")
	}
	if got.RecordID != fakePersonID {
		t.Errorf("orphan record_id: got %s, want %s", got.RecordID, fakePersonID)
	}
	if got.Source != "read_authorization_decisions" {
		t.Errorf("orphan source: got %q, want %q", got.Source, "read_authorization_decisions")
	}
}

// TestScanOrphanedAuditRecordIDs_RejectsAppPool: the scanner
// requires hr_dashboard_migration. Passing the app pool must
// return ErrScannerWrongRole without scanning anything. This
// pins the contract loud-fail-on-misuse so a future caller can't
// quietly plumb the app pool in and either get a permission
// error mid-iteration or — worse — an empty "no orphans" result
// if grants ever shift.
func TestScanOrphanedAuditRecordIDs_RejectsAppPool(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	_, err := audit.ScanOrphanedAuditRecordIDs(ctx, h.App)
	if err == nil {
		t.Fatal("scanner accepted the app pool — role guard is not firing")
	}
	if !errors.Is(err, audit.ErrScannerWrongRole) {
		t.Errorf("got %v, want errors.Is(err, ErrScannerWrongRole)", err)
	}
}

// TestIsSentinelRecordID_EmptyByDefault pins the invariant that
// the sentinel registry starts empty. PR A explicitly does not
// add any sentinels; future entries must be code-reviewed.
func TestIsSentinelRecordID_EmptyByDefault(t *testing.T) {
	// A randomly chosen record_type + id must not be a sentinel.
	for _, recType := range []string{
		"coaching_note", "source", "meeting", "meeting_call_review",
		"pulse_response", "person_profile", "client_event", "team",
		"team_kudos_post", "account_invite",
	} {
		if audit.IsSentinelRecordID(recType, uuid.New()) {
			t.Errorf("random uuid was reported as a sentinel for record_type %q — registry is unexpectedly non-empty", recType)
		}
	}
}

// TestScanOrphanedAuditRecordIDs_WriteAttemptsResolves: a
// created write-audit row whose (record_type, record_id) points
// at a real backing record must NOT surface as an orphan. Pairs
// with TestScanOrphanedAuditRecordIDs_WriteAttemptsOrphan to
// prove the write-side branch matches the read-side semantics.
//
// record_type=person_profile is used because the canonical
// backing table is people(id), which the test actor row itself
// satisfies — keeps fixture setup minimal.
func TestScanOrphanedAuditRecordIDs_WriteAttemptsResolves(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	actor := insertScannerActor(ctx, t, h.Migration)
	reqID := uuid.New()

	driveCreatedWrite(t, ctx, h.App, actor, reqID, "person_profile", actor)

	orphans, err := audit.ScanOrphanedAuditRecordIDs(ctx, h.Migration)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	for _, o := range orphans {
		if o.RequestID == reqID {
			t.Errorf("scanner flagged the resolving write request_id %s as an orphan — false positive: a real people id was scanned correctly.\nrow: %+v",
				reqID, o)
		}
	}
}

// TestScanOrphanedAuditRecordIDs_WriteAttemptsOrphan: a created
// write-audit row whose record_id does NOT resolve must surface
// as an orphan, with Source="audit.write_attempts" and
// Outcome="created" so the operator can tell read-side from
// write-side failures.
func TestScanOrphanedAuditRecordIDs_WriteAttemptsOrphan(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	actor := insertScannerActor(ctx, t, h.Migration)
	reqID := uuid.New()
	fakePersonID := uuid.New()

	driveCreatedWrite(t, ctx, h.App, actor, reqID, "person_profile", fakePersonID)

	orphans, err := audit.ScanOrphanedAuditRecordIDs(ctx, h.Migration)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	saw := map[uuid.UUID]audit.OrphanRow{}
	for _, o := range orphans {
		saw[o.RequestID] = o
	}
	got, ok := saw[reqID]
	if !ok {
		t.Fatalf("scanner failed to flag write-side orphan request_id %s — it points at non-existent person_profile id %s.",
			reqID, fakePersonID)
	}
	if got.Source != "audit.write_attempts" {
		t.Errorf("orphan source: got %q, want %q (write-side branch must tag rows distinctly from the read branch)",
			got.Source, "audit.write_attempts")
	}
	if got.Outcome != "created" {
		t.Errorf("orphan outcome: got %q, want %q", got.Outcome, "created")
	}
	if got.RecordType != "person_profile" {
		t.Errorf("orphan record_type: got %q, want %q", got.RecordType, "person_profile")
	}
	if got.RecordID != fakePersonID {
		t.Errorf("orphan record_id: got %s, want %s", got.RecordID, fakePersonID)
	}
}

// TestScanOrphanedAuditRecordIDs_WriteAttemptsRedactedOrphan:
// outcome='redacted' rows represent a successful tombstone UPDATE
// against a real coaching_note. The scanner must include them so a
// tombstone audit row pointing at a non-existent note surfaces as
// an orphan. Pre-revision the scanner filtered only outcome='created'
// and would have missed this class entirely.
func TestScanOrphanedAuditRecordIDs_WriteAttemptsRedactedOrphan(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	actor := insertScannerActor(ctx, t, h.Migration)
	reqID := uuid.New()
	fakeNoteID := uuid.New()

	driveWriteAudit(t, ctx, h.App, actor, reqID, writeAuditFixture{
		Purpose:    "note_redact",
		RecordType: "coaching_note",
		RecordID:   fakeNoteID,
		Decision:   "allow",
		Outcome:    "redacted",
	})

	orphans, err := audit.ScanOrphanedAuditRecordIDs(ctx, h.Migration)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	saw := map[uuid.UUID]audit.OrphanRow{}
	for _, o := range orphans {
		saw[o.RequestID] = o
	}
	got, ok := saw[reqID]
	if !ok {
		t.Fatalf("scanner failed to flag redacted-outcome orphan request_id %s — pre-revision filter (outcome='created' only) would miss this entire class of corrupted tombstone audit rows.",
			reqID)
	}
	if got.Source != "audit.write_attempts" {
		t.Errorf("orphan source: got %q, want %q", got.Source, "audit.write_attempts")
	}
	if got.Outcome != "redacted" {
		t.Errorf("orphan outcome: got %q, want %q", got.Outcome, "redacted")
	}
	if got.RecordID != fakeNoteID {
		t.Errorf("orphan record_id: got %s, want %s", got.RecordID, fakeNoteID)
	}
}

// TestScanOrphanedAuditRecordIDs_WriteAttemptsRejectedRequestOrphan:
// outcome='rejected_request' rows represent a successful
// redaction-review reject UPDATE against the underlying
// timeline_entry. The scanner must include them so a reject
// audit row pointing at a non-existent timeline_entry surfaces.
// Same class of gap as the redacted-outcome test above.
func TestScanOrphanedAuditRecordIDs_WriteAttemptsRejectedRequestOrphan(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	actor := insertScannerActor(ctx, t, h.Migration)
	reqID := uuid.New()
	fakeNoteID := uuid.New()

	driveWriteAudit(t, ctx, h.App, actor, reqID, writeAuditFixture{
		Purpose:    "note_redact",
		RecordType: "coaching_note",
		RecordID:   fakeNoteID,
		Decision:   "allow",
		Outcome:    "rejected_request",
	})

	orphans, err := audit.ScanOrphanedAuditRecordIDs(ctx, h.Migration)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	saw := map[uuid.UUID]audit.OrphanRow{}
	for _, o := range orphans {
		saw[o.RequestID] = o
	}
	got, ok := saw[reqID]
	if !ok {
		t.Fatalf("scanner failed to flag rejected_request-outcome orphan request_id %s — successful redaction-review reject audit rows can corrupt the same way.",
			reqID)
	}
	if got.Outcome != "rejected_request" {
		t.Errorf("orphan outcome: got %q, want %q", got.Outcome, "rejected_request")
	}
}

// TestScanOrphanedAuditRecordIDs_WriteAttemptsCreateFailedExcluded:
// outcome='create_failed' rows are written when an INSERT was
// attempted but failed (e.g., lead_prep generation validation
// rejected the LLM output). The audit row's record_id was
// pre-allocated; the canonical row does NOT exist by design. The
// scanner must NOT flag these as orphans — that would produce a
// flood of false positives on every failed generation attempt.
//
// This test pins the exclusion: drive a create_failed row with a
// non-resolving record_id and assert the scanner skips it.
func TestScanOrphanedAuditRecordIDs_WriteAttemptsCreateFailedExcluded(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	actor := insertScannerActor(ctx, t, h.Migration)
	reqID := uuid.New()
	fakeReviewID := uuid.New()

	driveWriteAudit(t, ctx, h.App, actor, reqID, writeAuditFixture{
		Purpose:    "call_review_generate",
		RecordType: "meeting_call_review",
		RecordID:   fakeReviewID,
		Decision:   "allow",
		Outcome:    "create_failed",
	})

	orphans, err := audit.ScanOrphanedAuditRecordIDs(ctx, h.Migration)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	for _, o := range orphans {
		if o.RequestID == reqID {
			t.Errorf("scanner flagged a create_failed row as an orphan — these are excluded by design (the write was attempted, then failed; the pre-allocated id has no backing row, but that is expected, not corruption).\nrow: %+v", o)
		}
	}
}

// TestScanOrphanedAuditRecordIDs_UnknownRecordTypeIsOrphan: a
// record_type that isn't mapped in recordTypeTable must surface
// as an orphan so a new caller cannot silently bypass the
// invariant by inventing a record_type without updating the map.
func TestScanOrphanedAuditRecordIDs_UnknownRecordTypeIsOrphan(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	actor := insertScannerActor(ctx, t, h.Migration)
	reqID := uuid.New()

	// "audit_event" is a valid record_type enum value but has no
	// caller in current code and is intentionally unmapped in
	// recordTypeTable. An allow row pointing at any id for this
	// record_type must surface as an orphan.
	driveAllow(t, ctx, h.App, actor, reqID, "audit_event", uuid.New())

	orphans, err := audit.ScanOrphanedAuditRecordIDs(ctx, h.Migration)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	found := false
	for _, o := range orphans {
		if o.RequestID == reqID {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("scanner did not flag an audit row with unmapped record_type %q — a new record_type can bypass the invariant", "audit_event")
	}
}

// ---- helpers ----

// insertScannerActor creates a fresh lead person row directly via
// the migration pool. Unique per call.
func insertScannerActor(ctx context.Context, t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(ctx, `
		INSERT INTO people (role, display_name, identity_source, auth_active)
		VALUES ('lead', 'Audit Scanner Actor', 'magic_link', true)
		RETURNING id`).Scan(&id)
	if err != nil {
		t.Fatalf("insert scanner actor: %v", err)
	}
	return id
}

// driveAllow runs an audit.ReadRecord call that lands one allow
// authorization row + one delivery row pointed at the given
// (record_type, record_id). The decider is a constant Allow; the
// fetcher is a constant Delivered. The scanner sees both rows.
func driveAllow(t *testing.T, ctx context.Context, pool *pgxpool.Pool, actor, reqID uuid.UUID, recordType string, recordID uuid.UUID) {
	t.Helper()
	req := audit.ReadRequest{
		ActorID:     actor,
		PurposeName: "timeline_view",
		RequestID:   reqID,
		RecordType:  recordType,
		RecordID:    recordID,
	}
	_, err := audit.ReadRecord(ctx, pool, req,
		func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) {
			return audit.Allow, audit.DeciderExtras{}, nil
		},
		func(ctx context.Context) (audit.Outcome, []byte, error) {
			return audit.Delivered, nil, nil
		},
	)
	if err != nil {
		t.Fatalf("drive allow (recordType=%s recordID=%s): %v", recordType, recordID, err)
	}
}

// writeAuditFixture parameterizes the test write-audit insert.
// All four fields must satisfy the audit.write_attempts CHECK
// constraint:
//
//	(decision LIKE 'allow%' AND outcome IN ('created','create_failed','redacted','rejected_request'))
//	OR (decision LIKE 'deny%' AND outcome = 'denied')
//
// Purpose must be a registered name in the purposes table.
type writeAuditFixture struct {
	Purpose    string
	RecordType string
	RecordID   uuid.UUID
	Decision   string // e.g. "allow", "allow_redacted", "deny_no_grant"
	Outcome    string // e.g. "created", "redacted", "rejected_request", "create_failed", "denied"
}

// driveWriteAudit lands a single audit.write_attempts row with
// the supplied fixture shape. INSERT goes via the app pool inside
// a transaction whose tx-bound app.actor_id/app.purpose/
// app.request_id match the row values — this satisfies the
// write_attempts INSERT RLS policy without going through any
// caller's write path, so tests can exercise outcomes without
// having to seed real backing-table state.
//
// The scanner only cares about (record_type, record_id, decision,
// outcome); purpose is not part of its decision logic but must be
// a registered name to satisfy the FK.
func driveWriteAudit(t *testing.T, ctx context.Context, pool *pgxpool.Pool, actor, reqID uuid.UUID, f writeAuditFixture) {
	t.Helper()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire write conn: %v", err)
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin write tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, kv := range []struct{ name, value string }{
		{"app.actor_id", actor.String()},
		{"app.purpose", f.Purpose},
		{"app.request_id", reqID.String()},
	} {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", kv.name, kv.value); err != nil {
			t.Fatalf("set_config %s: %v", kv.name, err)
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO audit.write_attempts
			(request_id, actor_id, purpose_name, record_type, record_id, decision, outcome)
		VALUES ($1, $2, $3, $4, $5, $6::audit.audit_decision, $7::audit.write_outcome)`,
		reqID, actor, f.Purpose, f.RecordType, f.RecordID, f.Decision, f.Outcome,
	); err != nil {
		t.Fatalf("insert audit.write_attempts (decision=%s outcome=%s): %v", f.Decision, f.Outcome, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit write tx: %v", err)
	}
}

// driveCreatedWrite is the historical shape — kept for the
// resolves/orphan/RejectsAppPool tests that predate the
// outcome-parameterized helper. Equivalent to:
//
//	driveWriteAudit(t, ctx, pool, actor, reqID, writeAuditFixture{
//	    Purpose:    "manual_coaching_note",
//	    RecordType: recordType,
//	    RecordID:   recordID,
//	    Decision:   "allow",
//	    Outcome:    "created",
//	})
func driveCreatedWrite(t *testing.T, ctx context.Context, pool *pgxpool.Pool, actor, reqID uuid.UUID, recordType string, recordID uuid.UUID) {
	t.Helper()
	driveWriteAudit(t, ctx, pool, actor, reqID, writeAuditFixture{
		Purpose:    "manual_coaching_note",
		RecordType: recordType,
		RecordID:   recordID,
		Decision:   "allow",
		Outcome:    "created",
	})
}
