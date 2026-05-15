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

// driveCreatedWrite lands a single audit.write_attempts row with
// decision='allow' and outcome='created' against the supplied
// (recordType, recordID). The row is INSERTed via the app pool
// inside a transaction whose tx-bound app.actor_id/app.purpose/
// app.request_id match the row values — this satisfies the
// write_attempts INSERT RLS policy without going through any
// caller's write path (so the test does not depend on a
// real backing-table INSERT succeeding).
//
// Uses purpose_name='manual_coaching_note' because it is a
// registered write purpose and clears the audit_decision /
// write_outcome CHECK constraint (allow+created). The scanner
// only cares about (record_type, record_id, outcome), not which
// purpose was used.
func driveCreatedWrite(t *testing.T, ctx context.Context, pool *pgxpool.Pool, actor, reqID uuid.UUID, recordType string, recordID uuid.UUID) {
	t.Helper()
	const purpose = "manual_coaching_note"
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
		{"app.purpose", purpose},
		{"app.request_id", reqID.String()},
	} {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", kv.name, kv.value); err != nil {
			t.Fatalf("set_config %s: %v", kv.name, err)
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO audit.write_attempts
			(request_id, actor_id, purpose_name, record_type, record_id, decision, outcome)
		VALUES ($1, $2, $3, $4, $5, 'allow', 'created')`,
		reqID, actor, purpose, recordType, recordID,
	); err != nil {
		t.Fatalf("insert audit.write_attempts: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit write tx: %v", err)
	}
}
