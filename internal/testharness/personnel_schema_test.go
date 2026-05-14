package testharness_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/testharness"
)

// TestPersonnelSchema verifies the step-3 personnel substrate exists with the
// expected shape and that key constraints fire when violated. Tests run as
// hr_dashboard_migration (RLS is ENABLE-only, owner not forced) and each
// constraint case runs in its own savepoint that rolls back to keep the DB
// clean across runs.
//
// What this test does NOT do: exercise RLS, app role visibility, or audited
// reads. Those land in later steps once policies and read paths exist.
func TestPersonnelSchema(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	t.Run("tables exist", func(t *testing.T) {
		assertTablesExist(ctx, t, h.Migration,
			"people", "relationships", "purposes", "consents", "visibility_grants",
		)
	})

	t.Run("enums exist with expected values", func(t *testing.T) {
		assertEnumValues(ctx, t, h.Migration, "identity_source",
			"google_workspace", "magic_link")
		// person_role: 'service' added in migration 017 for the
		// Fireflies sync principal (reused in 020 for the pulse
		// token verifier).
		assertEnumValues(ctx, t, h.Migration, "person_role",
			"contractor", "lead", "admin", "policy_owner", "service")
		// record_type: 'source' added in 015, 'meeting' added in
		// 017. 'pulse' was NOT added by 019 — we reuse the Phase 0
		// reserved value 'pulse_response' for M3.2a audit rows.
		// 'meeting_call_review' added in 024 for the M3.4.1 Stage 4
		// lead-prep artifact. 'client_event' added in 028 for the
		// M4.3 commit E contractor commercial-read audit pair.
		// 'person_profile' added in 029 for the M4.2 slice B
		// lead-side bio-read audit pair. 'team' and
		// 'team_kudos_post' added in 031 for the M4.1 slice B
		// team-page reads and kudos writes. 'account_invite',
		// 'email_delivery', and 'admin_invite' added in 034 for
		// the M5.1 slice B account-invite + email-delivery audit
		// pairs (admin_invite is the side-row record_type used by
		// the §12.7 admin-invites-admin tripwire).
		assertEnumValues(ctx, t, h.Migration, "record_type",
			"coaching_note", "audit_event", "pulse_response",
			"draft_artifact", "compiled_packet", "source", "meeting",
			"meeting_call_review", "client_event", "person_profile",
			"team", "team_kudos_post",
			"account_invite", "email_delivery", "admin_invite")
	})

	t.Run("purposes seeded through M4.1 slice B", func(t *testing.T) {
		// M1 baseline + M2.1 (request_redaction) + M2.3 (source_view)
		// + M3.1a (fireflies_ingest, meeting_view, meeting_intake_review)
		// + M3.2a (pulse_send, pulse_view, pulse_view_content,
		//          pulse_submit, pulse_intake_review)
		// + M3.4.1 Stage 4 (call_review_generate, call_review_view)
		// + M4.3 commit B (client_view, client_write, ledger_append)
		// + M4.2 slice B (bio_view, bio_write)
		// + M4.1 slice B (team_view, team_kudos_write)
		// + M5.1 slice B (account_invite_create,
		//                 account_invite_claim,
		//                 account_invite_revoke,
		//                 email_deliveries_view).
		want := []string{
			"account_invite_claim",
			"account_invite_create",
			"account_invite_revoke",
			"admin_break_glass",
			"audit_review",
			"bio_view",
			"bio_write",
			"call_review_generate",
			"call_review_view",
			"client_view",
			"client_write",
			"email_deliveries_view",
			"fireflies_ingest",
			"ledger_append",
			"manual_coaching_note",
			"meeting_intake_review",
			"meeting_view",
			"note_redact",
			"pulse_intake_review",
			"pulse_send",
			"pulse_submit",
			"pulse_view",
			"pulse_view_content",
			"request_redaction",
			"source_view",
			"subject_export",
			"team_kudos_write",
			"team_view",
			"timeline_view",
		}
		var got []string
		rows, err := h.Migration.Query(ctx,
			"SELECT name FROM purposes WHERE is_active = true ORDER BY name")
		if err != nil {
			t.Fatalf("query purposes: %v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatalf("scan: %v", err)
			}
			got = append(got, name)
		}
		if len(got) != len(want) {
			t.Fatalf("got %d purposes, want %d: %v", len(got), len(want), got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("purpose[%d]: got %q, want %q", i, got[i], want[i])
			}
		}
	})

	t.Run("RLS enabled on every personnel table", func(t *testing.T) {
		for _, table := range []string{
			"people", "relationships", "purposes", "consents", "visibility_grants",
		} {
			var enabled bool
			err := h.Migration.QueryRow(ctx,
				`SELECT relrowsecurity FROM pg_class
				 WHERE relname = $1 AND relkind = 'r'`, table,
			).Scan(&enabled)
			if err != nil {
				t.Fatalf("query %s rowsecurity: %v", table, err)
			}
			if !enabled {
				t.Errorf("%s: RLS not enabled", table)
			}
		}
	})

	t.Run("one-current-lead constraint", func(t *testing.T) {
		withRollback(ctx, t, h.Migration, func(tx pgx.Tx) {
			alice := insertPerson(ctx, t, tx, "contractor", "Alice")
			bob := insertPerson(ctx, t, tx, "lead", "Bob")
			carol := insertPerson(ctx, t, tx, "lead", "Carol")

			mustExec(ctx, t, tx,
				`INSERT INTO relationships (contractor_id, lead_id) VALUES ($1, $2)`,
				alice, bob)

			// Second active relationship for Alice with a different lead must
			// fail. Run inside a savepoint so the violation doesn't abort the
			// parent transaction.
			err := violatesUnique(ctx, t, tx, func(sp pgx.Tx) error {
				_, err := sp.Exec(ctx,
					`INSERT INTO relationships (contractor_id, lead_id) VALUES ($1, $2)`,
					alice, carol)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}

			// Ending the first relationship lets a new one start.
			mustExec(ctx, t, tx,
				`UPDATE relationships SET ended_at = NOW() WHERE contractor_id = $1`,
				alice)
			mustExec(ctx, t, tx,
				`INSERT INTO relationships (contractor_id, lead_id) VALUES ($1, $2)`,
				alice, carol)
		})
	})

	t.Run("relationships distinct parties constraint", func(t *testing.T) {
		withRollback(ctx, t, h.Migration, func(tx pgx.Tx) {
			self := insertPerson(ctx, t, tx, "lead", "Self")
			_, err := tx.Exec(ctx,
				`INSERT INTO relationships (contractor_id, lead_id) VALUES ($1, $1)`,
				self)
			if err == nil {
				t.Fatal("expected check violation, got nil")
			}
			if !isCheckViolation(err) {
				t.Fatalf("expected check violation, got: %v", err)
			}
		})
	})

	t.Run("redaction completeness on people", func(t *testing.T) {
		withRollback(ctx, t, h.Migration, func(tx pgx.Tx) {
			_, err := tx.Exec(ctx, `
				INSERT INTO people (role, display_name, identity_source, redacted_at)
				VALUES ('contractor', 'Dangling', 'magic_link', NOW())`)
			if err == nil {
				t.Fatal("expected check violation (redacted_at without redacted_by)")
			}
			if !isCheckViolation(err) {
				t.Fatalf("expected check violation, got: %v", err)
			}
		})
	})

	t.Run("consents one-active-per-purpose-source constraint", func(t *testing.T) {
		withRollback(ctx, t, h.Migration, func(tx pgx.Tx) {
			alice := insertPerson(ctx, t, tx, "contractor", "Alice")
			mustExec(ctx, t, tx, `
				INSERT INTO consents (person_id, source, purpose_name)
				VALUES ($1, 'direct', 'manual_coaching_note')`, alice)

			err := violatesUnique(ctx, t, tx, func(sp pgx.Tx) error {
				_, err := sp.Exec(ctx, `
					INSERT INTO consents (person_id, source, purpose_name)
					VALUES ($1, 'direct', 'manual_coaching_note')`, alice)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}

			// Revoking the first allows a fresh active grant.
			mustExec(ctx, t, tx, `
				UPDATE consents SET revoked_at = NOW()
				WHERE person_id = $1 AND purpose_name = 'manual_coaching_note'`, alice)
			mustExec(ctx, t, tx, `
				INSERT INTO consents (person_id, source, purpose_name)
				VALUES ($1, 'direct', 'manual_coaching_note')`, alice)
		})
	})

	t.Run("consents_revoked_after_grant", func(t *testing.T) {
		withRollback(ctx, t, h.Migration, func(tx pgx.Tx) {
			alice := insertPerson(ctx, t, tx, "contractor", "Alice")
			_, err := tx.Exec(ctx, `
				INSERT INTO consents (person_id, source, purpose_name, granted_at, revoked_at)
				VALUES ($1, 'direct', 'manual_coaching_note',
				        '2026-05-11 10:00:00+00', '2026-05-11 09:00:00+00')`, alice)
			if err == nil {
				t.Fatal("expected check violation (revoked before granted)")
			}
			if !isCheckViolation(err) {
				t.Fatalf("expected check violation, got: %v", err)
			}
		})
	})

	t.Run("purpose FK", func(t *testing.T) {
		withRollback(ctx, t, h.Migration, func(tx pgx.Tx) {
			alice := insertPerson(ctx, t, tx, "contractor", "Alice")
			_, err := tx.Exec(ctx, `
				INSERT INTO consents (person_id, source, purpose_name)
				VALUES ($1, 'direct', 'nonexistent_purpose')`, alice)
			if err == nil {
				t.Fatal("expected FK violation on unknown purpose")
			}
			if !isFKViolation(err) {
				t.Fatalf("expected FK violation, got: %v", err)
			}
		})
	})
}

// ---- helpers ----

func assertTablesExist(ctx context.Context, t *testing.T, pool *pgxpool.Pool, names ...string) {
	t.Helper()
	for _, n := range names {
		var exists bool
		err := pool.QueryRow(ctx,
			`SELECT EXISTS (
			   SELECT 1 FROM information_schema.tables
			   WHERE table_schema = 'public' AND table_name = $1
			 )`, n).Scan(&exists)
		if err != nil {
			t.Fatalf("query existence of %s: %v", n, err)
		}
		if !exists {
			t.Errorf("table %s does not exist", n)
		}
	}
}

func assertEnumValues(ctx context.Context, t *testing.T, pool *pgxpool.Pool, typeName string, expected ...string) {
	t.Helper()
	rows, err := pool.Query(ctx, `
		SELECT e.enumlabel
		FROM pg_type t
		JOIN pg_enum e ON e.enumtypid = t.oid
		WHERE t.typname = $1
		ORDER BY e.enumsortorder`, typeName)
	if err != nil {
		t.Fatalf("query enum %s: %v", typeName, err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, v)
	}
	if len(got) != len(expected) {
		t.Fatalf("enum %s: got %v, want %v", typeName, got, expected)
	}
	for i := range expected {
		if got[i] != expected[i] {
			t.Errorf("enum %s[%d]: got %q, want %q", typeName, i, got[i], expected[i])
		}
	}
}

func withRollback(ctx context.Context, t *testing.T, pool *pgxpool.Pool, fn func(tx pgx.Tx)) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	fn(tx)
}

func insertPerson(ctx context.Context, t *testing.T, tx pgx.Tx, role, name string) string {
	t.Helper()
	var id string
	err := tx.QueryRow(ctx, `
		INSERT INTO people (role, display_name, identity_source)
		VALUES ($1, $2, 'magic_link')
		RETURNING id`, role, name).Scan(&id)
	if err != nil {
		t.Fatalf("insert person %s: %v", name, err)
	}
	return id
}

func mustExec(ctx context.Context, t *testing.T, tx pgx.Tx, sql string, args ...any) {
	t.Helper()
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

func isUniqueViolation(err error) bool { return sqlState(err) == "23505" }
func isCheckViolation(err error) bool  { return sqlState(err) == "23514" }
func isFKViolation(err error) bool     { return sqlState(err) == "23503" }

// violatesUnique runs fn inside a pgx nested transaction (savepoint) and
// asserts it produced a unique-violation error. The savepoint is rolled back
// so the parent transaction stays usable for further statements — without
// this, any constraint violation aborts the entire transaction in Postgres.
// Returns an error if fn succeeded or produced a non-unique-violation error.
func violatesUnique(ctx context.Context, t *testing.T, tx pgx.Tx, fn func(sp pgx.Tx) error) error {
	t.Helper()
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = sp.Rollback(ctx) }()
	err = fn(sp)
	if err == nil {
		return errors.New("expected unique violation, got nil")
	}
	if !isUniqueViolation(err) {
		return errors.New("expected unique violation, got: " + err.Error())
	}
	return nil
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}
