package coaching_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"offsite.com/hr-dashboard/internal/audit"
	"offsite.com/hr-dashboard/internal/coaching"
	"offsite.com/hr-dashboard/internal/testharness"
)

// pgconnect opens a one-shot connection for tests that need to bypass
// the test harness's role-restricted pools (e.g., to end a grant as the
// superuser for the author-bypass containment test).
func pgconnect(ctx context.Context, t *testing.T, url string) (*pgx.Conn, error) {
	t.Helper()
	return pgx.Connect(ctx, url)
}

// superuserConn connects as the Postgres superuser for tests that must
// mutate fixture state past RLS. Posture (TEST-004):
//
//   - env unset → SKIP. A local run without a superuser DSN loses these
//     tests rather than falling back to a guessed host:port — on dev
//     machines a fixed port can belong to a database holding real
//     personnel data (the old hardcoded :5435 DSN pointed at the local
//     compose DB whenever the harness ran on another port).
//   - env set but not connectable → FATAL. CI always provides the DSN,
//     so a broken value must fail the build, not silently skip the
//     containment tests it exists to run.
//   - env set but pointing at a different cluster or database than the
//     harness's own pools → FATAL. Superuser fixture mutations must
//     land on the same disposable DB the harness mutates; a mis-set
//     DSN must not reintroduce the real-data hazard.
//
// Same-target guard (a strong heuristic, not a cryptographic identity
// check — ample for the accident it prevents):
// pg_postmaster_start_time() (readable by any role)
// must match across the superuser connection and the harness's
// migration pool — two distinct Postgres instances effectively never
// share a microsecond-precision start time — and current_database()
// must match too.
func superuserConn(ctx context.Context, t *testing.T, h *testharness.Harness) *pgx.Conn {
	t.Helper()
	url := os.Getenv("TEST_SUPERUSER_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_SUPERUSER_DATABASE_URL not set; skipping superuser-fixture test")
	}
	conn, err := pgconnect(ctx, t, url)
	if err != nil {
		t.Fatalf("TEST_SUPERUSER_DATABASE_URL is set but not connectable — failing closed (TEST-004): %v", err)
	}
	var suStart, hStart time.Time
	var suDB, hDB string
	if err := conn.QueryRow(ctx, `SELECT pg_postmaster_start_time(), current_database()`).Scan(&suStart, &suDB); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("probe superuser target identity: %v", err)
	}
	if err := h.Migration.QueryRow(ctx, `SELECT pg_postmaster_start_time(), current_database()`).Scan(&hStart, &hDB); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("probe harness target identity: %v", err)
	}
	if !suStart.Equal(hStart) || suDB != hDB {
		_ = conn.Close(ctx)
		t.Fatalf("TEST_SUPERUSER_DATABASE_URL targets a different database (cluster started %v, db %q) than the harness (cluster started %v, db %q) — refusing to run superuser fixture mutations against it (TEST-004)",
			suStart, suDB, hStart, hDB)
	}
	return conn
}

// TestContainment_NoBypassRLSRolesExist asserts that no role in the
// hr_dashboard database has the BYPASSRLS attribute. Step 5.6 removed
// the hr_dashboard_function_owner role that previously held BYPASSRLS;
// this test guards against accidentally re-introducing such a role.
// The Postgres superuser is excluded — it bypasses RLS by virtue of
// being superuser, not via the rolbypassrls attribute, and it's
// outside our application's role boundary anyway.
//
// Built-in pg_* roles can be granted BYPASSRLS in newer Postgres
// versions; they're filtered out to keep the assertion focused on
// application roles.
func TestContainment_NoBypassRLSRolesExist(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	rows, err := h.Migration.Query(ctx, `
		SELECT rolname FROM pg_roles
		WHERE rolbypassrls = true
		  AND rolname NOT LIKE 'pg_%'
		  AND rolname <> 'postgres'`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()

	var bypassers []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		bypassers = append(bypassers, name)
	}
	if len(bypassers) > 0 {
		t.Errorf("application roles with BYPASSRLS exist: %v — invariant from Doc 1 principle 10 violated", bypassers)
	}
}

// TestContainment_ForgedGrantFails: an app-role connection cannot insert
// a visibility_grant for a record the actor did not author. The
// SECURITY DEFINER policy helper bypasses RLS to verify authorship; if
// the row's author_id does not match app.actor_id, the grant policy
// rejects.
//
// This is the P0 fix from step 5.5 review. Without it, any app-role
// query with actor context could grant itself access to another lead's
// note and then satisfy the read policy.
func TestContainment_ForgedGrantFails(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seed(ctx, t, h.Migration)

	// L1 writes a legitimate note about A. Record is authored by L1.
	written, err := coaching.WriteManualCoachingNote(ctx, h.App, coaching.WriteRequest{
		ActorID:       s.lead1,
		SubjectID:     s.contractorA,
		RequestID:     uuid.New(),
		Body:          "L1's note about A",
		Kind:          "shared",
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("legitimate write: %v", err)
	}

	// L2 (not the author) tries to forge a grant for that record via a
	// direct INSERT. The policy must reject — the SECURITY DEFINER
	// authorship check returns false because the row's author_id is L1
	// while app.actor_id is L2.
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
		{"app.actor_id", s.lead2.String()},
		{"app.purpose", "manual_coaching_note"},
		{"app.request_id", uuid.New().String()},
	} {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", kv.name, kv.value); err != nil {
			t.Fatalf("set %s: %v", kv.name, err)
		}
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO visibility_grants
			(record_type, record_id, grantee_person_id, granted_by)
		VALUES ('coaching_note', $1, $2, $2)`,
		written.RecordID, s.lead2,
	)
	if err == nil {
		t.Fatal("forge attempt succeeded; expected RLS denial")
	}
	if !isRLSViolation(err) {
		t.Fatalf("expected RLS violation, got: %v", err)
	}
}

// TestContainment_AuthorHasNoBypass: after step 5.5 the author of a
// coaching note has NO implicit SELECT access to timeline_entries —
// access is via the grant created at write time. If that grant is
// removed, the author can no longer SELECT the row, even though
// author_id still matches their actor context.
//
// We construct the scenario by writing a note normally (which creates
// the grant), then ending the grant via the postgres superuser (which
// bypasses RLS). Then we attempt to SELECT as the author and confirm
// the row is invisible. This proves the SELECT policy is grant-only,
// not "grant OR author."
func TestContainment_AuthorHasNoBypass(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seed(ctx, t, h.Migration)

	written, err := coaching.WriteManualCoachingNote(ctx, h.App, coaching.WriteRequest{
		ActorID:       s.lead1,
		SubjectID:     s.contractorA,
		RequestID:     uuid.New(),
		Body:          "to be orphaned",
		Kind:          "shared",
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("seed write: %v", err)
	}

	// End the grant via superuser (bypasses RLS UPDATE policies).
	suConn := superuserConn(ctx, t, h)
	defer suConn.Close(ctx)

	if _, err := suConn.Exec(ctx,
		`UPDATE visibility_grants SET ended_at = NOW() WHERE record_id = $1`,
		written.RecordID,
	); err != nil {
		t.Fatalf("end grant via superuser: %v", err)
	}

	// Now app role with author context: the row should be invisible
	// because RLS SELECT requires an active grant, not authorship.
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
		{"app.actor_id", s.lead1.String()},
		{"app.purpose", "timeline_view"},
		{"app.request_id", uuid.New().String()},
	} {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", kv.name, kv.value); err != nil {
			t.Fatalf("set %s: %v", kv.name, err)
		}
	}

	var n int
	if err := tx.QueryRow(ctx,
		"SELECT count(*) FROM timeline_entries WHERE id = $1", written.RecordID,
	).Scan(&n); err != nil {
		t.Fatalf("query: %v", err)
	}
	if n != 0 {
		t.Errorf("author saw their own entry after grant was ended: got %d rows, want 0", n)
	}
}

// TestContainment_SessionContextDoesNotLeak: after a coaching operation
// completes, a fresh acquisition from the pool must see no app.actor_id
// from the previous operation. Tx-scoped settings die with the tx; if
// any leaked through session scope, an attacker who hijacks a pooled
// connection could inherit the prior actor's identity.
func TestContainment_SessionContextDoesNotLeak(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seed(ctx, t, h.Migration)

	// Run a legitimate operation so the pool's connection has been used
	// with actor context.
	_, err := coaching.WriteManualCoachingNote(ctx, h.App, coaching.WriteRequest{
		ActorID:       s.lead1,
		SubjectID:     s.contractorA,
		RequestID:     uuid.New(),
		Body:          "fingerprint",
		Kind:          "shared",
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("seed write: %v", err)
	}

	// Acquire a connection from the pool and probe outside any tx. If the
	// previous operation left settings session-scoped, current_setting
	// returns L1's UUID. If we did everything tx-scoped, it returns "".
	conn, err := h.App.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()

	for _, name := range []string{"app.actor_id", "app.purpose", "app.request_id"} {
		var v string
		if err := conn.QueryRow(ctx, "SELECT current_setting($1, true)", name).Scan(&v); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if v != "" {
			t.Errorf("session leak: %s = %q after prior op (expected empty)", name, v)
		}
	}
}

// TestContainment_WriteAuditIsAtomic: if the data write or audit insert
// inside applyAuditedWrite fails, the whole transaction rolls back —
// no coaching_note exists without its matching write_attempts row, and
// no write_attempts row claims a created outcome for data that doesn't
// exist.
//
// We force a failure by writing a note whose corrects_id points at a
// non-existent timeline_entry. The FK violates, the tx rolls back, and
// neither the note nor the audit row should be present.
func TestContainment_WriteAuditIsAtomic(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seed(ctx, t, h.Migration)

	bogusCorrectsID := uuid.New() // does not exist
	req := coaching.WriteRequest{
		ActorID:       s.lead1,
		SubjectID:     s.contractorA,
		RequestID:     uuid.New(),
		Body:          "this should fail to commit",
		Kind:          "shared",
		CorrectsID:    bogusCorrectsID,
		EncryptionKey: testEncryptionKey,
	}

	_, err := coaching.WriteManualCoachingNote(ctx, h.App, req)
	if err == nil {
		t.Fatal("expected FK violation on bogus corrects_id, got nil")
	}

	// Neither a coaching note nor an audit row should exist for this
	// request — the tx rolled back atomically.
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM audit.write_attempts WHERE request_id = $1`,
		0, req.RequestID)
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM timeline_entries WHERE subject_person_id = $1 AND corrects_id = $2`,
		0, s.contractorA, bogusCorrectsID)
}

// TestContainment_ReadAuditCarriesSubject: after a read, the
// authorization and delivery audit rows must carry the
// subject_person_id discovered by the decider. This was previously
// null because audit.ReadRequest was passed by value before the
// decider ran; the DeciderExtras change in step 5.5 fixes it.
func TestContainment_ReadAuditCarriesSubject(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seed(ctx, t, h.Migration)

	written, err := coaching.WriteManualCoachingNote(ctx, h.App, coaching.WriteRequest{
		ActorID:       s.lead1,
		SubjectID:     s.contractorA,
		RequestID:     uuid.New(),
		Body:          "for subject id test",
		Kind:          "shared",
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("seed write: %v", err)
	}

	readReqID := uuid.New()
	res, err := coaching.ReadCoachingNote(ctx, h.App, coaching.ReadRequest{
		ActorID:       s.lead1,
		RecordID:      written.RecordID,
		RequestID:     readReqID,
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if res.Decision != audit.Allow {
		t.Fatalf("decision: %q", res.Decision)
	}

	var authzSubject, deliverySubject *uuid.UUID
	if err := h.Migration.QueryRow(ctx,
		"SELECT subject_person_id FROM audit.read_authorization_decisions WHERE request_id = $1",
		readReqID,
	).Scan(&authzSubject); err != nil {
		t.Fatalf("query authz: %v", err)
	}
	if err := h.Migration.QueryRow(ctx,
		"SELECT subject_person_id FROM audit.read_delivery_results WHERE request_id = $1",
		readReqID,
	).Scan(&deliverySubject); err != nil {
		t.Fatalf("query delivery: %v", err)
	}

	if authzSubject == nil || *authzSubject != s.contractorA {
		t.Errorf("authz subject_person_id: got %v, want %s", authzSubject, s.contractorA)
	}
	if deliverySubject == nil || *deliverySubject != s.contractorA {
		t.Errorf("delivery subject_person_id: got %v, want %s", deliverySubject, s.contractorA)
	}
}

// ---- helpers shared with coaching_test.go file ----

func isRLSViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501"
}
