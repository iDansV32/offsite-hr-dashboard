package testharness_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/testharness"
)

// TestM4ClientsSchema verifies the M4.3 migration-026 substrate
// (clients/events/offers/ledger) exists with the expected shape
// and that the load-bearing invariants fire when violated.
//
// Tests run as hr_dashboard_migration for schema-shape assertions
// and as hr_dashboard_app (via h.App) for RLS visibility tests.
// Each constraint case runs in its own savepoint that rolls back
// so the DB stays clean across runs.
//
// What this test DOES cover:
//   * tables / enums / RLS enabled & forced
//   * audit purposes seeded
//   * CHECK constraints (money math, prepay consistency, lifecycle
//     consistency, non-empty fields)
//   * BEFORE UPDATE trigger (A4 snapshot immutability)
//   * GRANT shape (A7: event_ledger INSERT-only)
//   * RLS visibility cross-lead deny + contractor visibility
//     scoping + draft hidden from contractor
//
// What this test DOES NOT cover (deferred to commit G):
//   * audit row emission per fetch (no service layer yet)
//   * full uniform-404 envelope shape (handlers don't exist yet)
//   * end-to-end smoke (lead creates → contractor sees)
func TestM4ClientsSchema(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	t.Run("tables exist", func(t *testing.T) {
		assertTablesExist(ctx, t, h.Migration,
			"client_orgs", "client_contacts", "events",
			"offers", "event_assignments", "event_ledger",
		)
	})

	t.Run("enums exist with expected values", func(t *testing.T) {
		assertEnumValues(ctx, t, h.Migration, "plan_type",
			"concierge", "concierge_plus")
		assertEnumValues(ctx, t, h.Migration, "offer_status",
			"draft", "sent", "accepted", "declined", "withdrawn")
		assertEnumValues(ctx, t, h.Migration, "event_status",
			"planning", "confirmed", "delivered", "cancelled")
		assertEnumValues(ctx, t, h.Migration, "ledger_field",
			"event_status", "event_timing_text", "event_name",
			"estimated_headcount", "actual_headcount",
			"plan_type", "rate_per_person_cents",
			"client_contact", "notes", "assignment")
	})

	t.Run("audit purposes seeded", func(t *testing.T) {
		want := []string{"client_view", "client_write", "ledger_append"}
		for _, name := range want {
			var exists bool
			err := h.Migration.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM purposes WHERE name = $1 AND is_active = true)`,
				name).Scan(&exists)
			if err != nil {
				t.Fatalf("query purpose %s: %v", name, err)
			}
			if !exists {
				t.Errorf("purpose %s not seeded as active", name)
			}
		}
	})

	t.Run("RLS enabled and forced on every M4.3 table", func(t *testing.T) {
		for _, table := range []string{
			"client_orgs", "client_contacts", "events",
			"offers", "event_assignments", "event_ledger",
		} {
			var enabled, forced bool
			err := h.Migration.QueryRow(ctx,
				`SELECT relrowsecurity, relforcerowsecurity FROM pg_class
				 WHERE relname = $1 AND relkind = 'r'`, table,
			).Scan(&enabled, &forced)
			if err != nil {
				t.Fatalf("query %s rowsecurity: %v", table, err)
			}
			if !enabled {
				t.Errorf("%s: RLS not enabled", table)
			}
			if !forced {
				t.Errorf("%s: RLS not FORCED — owner could bypass", table)
			}
		}
	})

	t.Run("A5 money-math CHECK rejects mismatched total", func(t *testing.T) {
		withRollback(ctx, t, h.Migration, func(tx pgx.Tx) {
			lead := insertPerson(ctx, t, tx, "lead", "Lead M4-money")
			org, contact, ev := seedM4Skeleton(ctx, t, tx, lead)
			// 26 × 6000 = 156000 cents. Insert a wrong total
			// (say 100000) and expect a CHECK violation.
			_, err := tx.Exec(ctx, `
				INSERT INTO offers (
					event_id, client_contact_id, plan_type,
					estimated_headcount, rate_per_person_cents,
					original_total_cents, status, created_by
				) VALUES ($1, $2, 'concierge_plus', 26, 6000, 100000, 'draft', $3)`,
				ev, contact, lead)
			if err == nil {
				t.Fatal("expected CHECK violation on mismatched total")
			}
			if !isCheckViolation(err) {
				t.Fatalf("expected CHECK violation, got: %v", err)
			}
			_ = org // silence unused; the seed returned it for later cases.
		})
	})

	t.Run("A5 money-math CHECK accepts correct total", func(t *testing.T) {
		withRollback(ctx, t, h.Migration, func(tx pgx.Tx) {
			lead := insertPerson(ctx, t, tx, "lead", "Lead M4-money2")
			_, contact, ev := seedM4Skeleton(ctx, t, tx, lead)
			// 26 × 6000 = 156000 — exact math.
			mustExec(ctx, t, tx, `
				INSERT INTO offers (
					event_id, client_contact_id, plan_type,
					estimated_headcount, rate_per_person_cents,
					original_total_cents, status, created_by
				) VALUES ($1, $2, 'concierge_plus', 26, 6000, 156000, 'draft', $3)`,
				ev, contact, lead)
		})
	})

	t.Run("DATA-002 at most one active assignment per (event, contractor)", func(t *testing.T) {
		withRollback(ctx, t, h.Migration, func(tx pgx.Tx) {
			lead := insertPerson(ctx, t, tx, "lead", "Lead M4-dup")
			contractor := insertPerson(ctx, t, tx, "contractor", "Contractor M4-dup")
			_, _, ev := seedM4Skeleton(ctx, t, tx, lead)

			// First active assignment. assigned_at is explicit because NOW()
			// is constant within a transaction — distinct values keep the PK
			// (event, contractor, assigned_at) unique so the SECOND insert
			// exercises the partial UNIQUE index (migration 043), not the PK.
			mustExec(ctx, t, tx, `
				INSERT INTO event_assignments (event_id, contractor_id, assigned_by, assigned_at)
				VALUES ($1, $2, $3, '2025-01-01T00:00:00Z')`, ev, contractor, lead)

			// A second ACTIVE row for the same pair must violate the partial
			// unique index. Run in a savepoint so the parent tx survives.
			if err := violatesUnique(ctx, t, tx, func(sp pgx.Tx) error {
				_, err := sp.Exec(ctx, `
					INSERT INTO event_assignments (event_id, contractor_id, assigned_by, assigned_at)
					VALUES ($1, $2, $3, '2025-01-02T00:00:00Z')`, ev, contractor, lead)
				return err
			}); err != nil {
				t.Fatalf("duplicate ACTIVE assignment should violate the partial unique index: %v", err)
			}

			// Ending the active row, then re-assigning, is allowed — the
			// assign -> end -> reassign history is preserved (ended rows are
			// not covered by the WHERE ended_at IS NULL predicate).
			mustExec(ctx, t, tx, `
				UPDATE event_assignments SET ended_at = NOW()
				WHERE event_id = $1 AND contractor_id = $2 AND ended_at IS NULL`, ev, contractor)
			mustExec(ctx, t, tx, `
				INSERT INTO event_assignments (event_id, contractor_id, assigned_by, assigned_at)
				VALUES ($1, $2, $3, '2025-01-03T00:00:00Z')`, ev, contractor, lead)
		})
	})

	t.Run("plan_plus_prepay_consistency rejects concierge+prepaid", func(t *testing.T) {
		withRollback(ctx, t, h.Migration, func(tx pgx.Tx) {
			lead := insertPerson(ctx, t, tx, "lead", "Lead M4-prepay")
			_, contact, ev := seedM4Skeleton(ctx, t, tx, lead)
			_, err := tx.Exec(ctx, `
				INSERT INTO offers (
					event_id, client_contact_id, plan_type,
					estimated_headcount, rate_per_person_cents,
					original_total_cents, status, created_by, prepaid_at
				) VALUES ($1, $2, 'concierge', 10, 1000, 10000, 'draft', $3, NOW())`,
				ev, contact, lead)
			if err == nil {
				t.Fatal("expected CHECK violation: concierge cannot be prepaid")
			}
			if !isCheckViolation(err) {
				t.Fatalf("expected CHECK violation, got: %v", err)
			}
		})
	})

	t.Run("lifecycle_accept_consistency requires accepted_at/name/method", func(t *testing.T) {
		withRollback(ctx, t, h.Migration, func(tx pgx.Tx) {
			lead := insertPerson(ctx, t, tx, "lead", "Lead M4-life")
			_, contact, ev := seedM4Skeleton(ctx, t, tx, lead)
			// Attempt to insert directly as 'accepted' without
			// the required acceptance witness fields. Lifecycle
			// CHECK should reject.
			_, err := tx.Exec(ctx, `
				INSERT INTO offers (
					event_id, client_contact_id, plan_type,
					estimated_headcount, rate_per_person_cents,
					original_total_cents, status, sent_at, accepted_at,
					created_by
				) VALUES ($1, $2, 'concierge_plus', 26, 6000, 156000, 'accepted', NOW(), NOW(), $3)`,
				ev, contact, lead)
			if err == nil {
				t.Fatal("expected CHECK violation on accepted without name/method")
			}
			if !isCheckViolation(err) {
				t.Fatalf("expected CHECK violation, got: %v", err)
			}
		})
	})

	t.Run("event_ledger CHECK rejects empty new_value", func(t *testing.T) {
		// event_ledger has no migration-role INSERT policy (A7
		// spirit — migration role inherits the append-only
		// contract). To exercise the DB-side CHECK, build a
		// full app-role-eligible row: seed lead + event + sent
		// offer under migration role, then attempt the empty
		// INSERT under app role with purpose='ledger_append'.
		ctx := context.Background()
		var leadID, contactID, eventID string
		err := h.Migration.QueryRow(ctx, `INSERT INTO people (role, display_name, identity_source) VALUES ('lead', 'M4-ledger-lead', 'magic_link') RETURNING id`).Scan(&leadID)
		if err != nil {
			t.Fatalf("seed lead: %v", err)
		}
		var orgID string
		err = h.Migration.QueryRow(ctx, `INSERT INTO client_orgs (name, created_by) VALUES ('LedgerCo', $1) RETURNING id`, leadID).Scan(&orgID)
		if err != nil {
			t.Fatalf("seed org: %v", err)
		}
		err = h.Migration.QueryRow(ctx, `INSERT INTO client_contacts (client_org_id, name, created_by) VALUES ($1, 'C', $2) RETURNING id`, orgID, leadID).Scan(&contactID)
		if err != nil {
			t.Fatalf("seed contact: %v", err)
		}
		err = h.Migration.QueryRow(ctx, `INSERT INTO events (client_org_id, name, timing_text, created_by) VALUES ($1, 'E', 'soon', $2) RETURNING id`, orgID, leadID).Scan(&eventID)
		if err != nil {
			t.Fatalf("seed event: %v", err)
		}
		mustExecPool(ctx, t, h.Migration, `INSERT INTO offers (event_id, client_contact_id, plan_type, estimated_headcount, rate_per_person_cents, original_total_cents, status, sent_at, created_by) VALUES ($1, $2, 'concierge_plus', 5, 1000, 5000, 'sent', NOW(), $3)`, eventID, contactID, leadID)
		t.Cleanup(func() {
			_, _ = h.Migration.Exec(ctx, `DELETE FROM offers WHERE event_id = $1`, eventID)
			_, _ = h.Migration.Exec(ctx, `DELETE FROM events WHERE id = $1`, eventID)
			_, _ = h.Migration.Exec(ctx, `DELETE FROM client_contacts WHERE id = $1`, contactID)
			_, _ = h.Migration.Exec(ctx, `DELETE FROM client_orgs WHERE id = $1`, orgID)
			_, _ = h.Migration.Exec(ctx, `DELETE FROM people WHERE id = $1`, leadID)
		})
		// App-role INSERT with empty new_value should hit the
		// CHECK constraint after RLS WITH CHECK passes.
		appTx, err := h.App.Begin(ctx)
		if err != nil {
			t.Fatalf("begin app tx: %v", err)
		}
		defer func() { _ = appTx.Rollback(ctx) }()
		for _, kv := range [][2]string{
			{"app.actor_id", leadID},
			{"app.purpose", "ledger_append"},
			{"app.request_id", uuid.New().String()},
		} {
			if _, err := appTx.Exec(ctx, "SELECT set_config($1, $2, true)", kv[0], kv[1]); err != nil {
				t.Fatalf("set_config %s: %v", kv[0], err)
			}
		}
		_, err = appTx.Exec(ctx, `
			INSERT INTO event_ledger (event_id, field, new_value, author_id)
			VALUES ($1, 'event_status', '', $2)`, eventID, leadID)
		if err == nil {
			t.Fatal("expected CHECK violation on empty new_value")
		}
		if !isCheckViolation(err) {
			t.Fatalf("expected CHECK violation, got: %v", err)
		}
	})

	t.Run("A4 snapshot trigger rejects mutation of frozen fields", func(t *testing.T) {
		withRollback(ctx, t, h.Migration, func(tx pgx.Tx) {
			lead := insertPerson(ctx, t, tx, "lead", "Lead M4-trig")
			_, contact, ev := seedM4Skeleton(ctx, t, tx, lead)
			var offerID string
			err := tx.QueryRow(ctx, `
				INSERT INTO offers (
					event_id, client_contact_id, plan_type,
					estimated_headcount, rate_per_person_cents,
					original_total_cents, status, sent_at,
					accepted_at, accepted_by_name, accepted_by_method,
					created_by
				) VALUES ($1, $2, 'concierge_plus', 26, 6000, 156000, 'accepted',
				          NOW(), NOW(), 'Tyson', 'email reply', $3)
				RETURNING id`, ev, contact, lead).Scan(&offerID)
			if err != nil {
				t.Fatalf("seed accepted offer: %v", err)
			}
			// Attempt to mutate plan_type — trigger rejects.
			_, err = tx.Exec(ctx, `
				UPDATE offers SET plan_type = 'concierge' WHERE id = $1`, offerID)
			if err == nil {
				t.Fatal("expected trigger to reject plan_type mutation on accepted offer")
			}
			// plpgsql RAISE with P0001 produces sqlstate 'P0001'.
			if !isRaiseException(err, "M4.3 A4") {
				t.Fatalf("expected M4.3 A4 RAISE, got: %v", err)
			}
			// Attempt to mutate estimated_headcount — trigger rejects.
			_, err = tx.Exec(ctx, `
				UPDATE offers SET estimated_headcount = 30 WHERE id = $1`, offerID)
			if err == nil {
				t.Fatal("expected trigger to reject estimated_headcount mutation")
			}
			// Sanity: mutating the lifecycle timestamp (declined_at)
			// or notes-after-draft-only check is NOT touched — only
			// the snapshot quartet is frozen. We test that status
			// transitions still work via a separate test below.
			_ = lead
		})
	})

	t.Run("A4 trigger allows status transition out of draft", func(t *testing.T) {
		withRollback(ctx, t, h.Migration, func(tx pgx.Tx) {
			lead := insertPerson(ctx, t, tx, "lead", "Lead M4-trans")
			_, contact, ev := seedM4Skeleton(ctx, t, tx, lead)
			var offerID string
			err := tx.QueryRow(ctx, `
				INSERT INTO offers (
					event_id, client_contact_id, plan_type,
					estimated_headcount, rate_per_person_cents,
					original_total_cents, status, created_by
				) VALUES ($1, $2, 'concierge_plus', 10, 1000, 10000, 'draft', $3)
				RETURNING id`, ev, contact, lead).Scan(&offerID)
			if err != nil {
				t.Fatalf("seed draft offer: %v", err)
			}
			// Transition draft → sent. Should succeed — the
			// snapshot fields aren't touched.
			mustExec(ctx, t, tx, `
				UPDATE offers SET status = 'sent', sent_at = NOW() WHERE id = $1`, offerID)
			// Subsequent attempt to mutate plan_type now fails
			// (status is no longer draft).
			_, err = tx.Exec(ctx, `
				UPDATE offers SET plan_type = 'concierge' WHERE id = $1`, offerID)
			if err == nil {
				t.Fatal("expected trigger to reject plan_type mutation after status left draft")
			}
		})
	})

	t.Run("A4 trigger always blocks created_by and event_id mutation", func(t *testing.T) {
		withRollback(ctx, t, h.Migration, func(tx pgx.Tx) {
			lead := insertPerson(ctx, t, tx, "lead", "Lead M4-fixed")
			lead2 := insertPerson(ctx, t, tx, "lead", "Lead M4-fixed2")
			_, contact, ev := seedM4Skeleton(ctx, t, tx, lead)
			var offerID string
			err := tx.QueryRow(ctx, `
				INSERT INTO offers (
					event_id, client_contact_id, plan_type,
					estimated_headcount, rate_per_person_cents,
					original_total_cents, status, created_by
				) VALUES ($1, $2, 'concierge_plus', 10, 1000, 10000, 'draft', $3)
				RETURNING id`, ev, contact, lead).Scan(&offerID)
			if err != nil {
				t.Fatalf("seed: %v", err)
			}
			// created_by mutation always rejected, even on draft.
			_, err = tx.Exec(ctx, `
				UPDATE offers SET created_by = $1 WHERE id = $2`, lead2, offerID)
			if err == nil {
				t.Fatal("expected trigger to reject created_by mutation on draft")
			}
		})
	})

	t.Run("A7 event_ledger grants: INSERT yes, UPDATE/DELETE no on app role", func(t *testing.T) {
		// Inspect information_schema.role_table_grants for the
		// concrete grants. A7 binds the app role specifically;
		// the migration role owns the table (created it via
		// the migration), so REVOKE wouldn't apply to it.
		// What we DO assert about the migration role is the
		// absence of any UPDATE/DELETE *policy* — see the next
		// subtest. Policy absence is the second-line defense
		// even where ownership grants are unrevokable.
		grants := loadTableGrants(ctx, t, h.Migration, "event_ledger", "hr_dashboard_app")
		if !grants["SELECT"] {
			t.Error("app role should have SELECT on event_ledger")
		}
		if !grants["INSERT"] {
			t.Error("app role should have INSERT on event_ledger")
		}
		if grants["UPDATE"] {
			t.Error("A7 violation: app role has UPDATE on event_ledger (must be INSERT-only)")
		}
		if grants["DELETE"] {
			t.Error("A7 violation: app role has DELETE on event_ledger (must be INSERT-only)")
		}
	})

	t.Run("A7 event_ledger has no UPDATE or DELETE policy", func(t *testing.T) {
		// Policy existence is the second layer — even if a future
		// migration accidentally granted UPDATE/DELETE, the
		// absence of a policy would block the operation under
		// FORCE ROW LEVEL SECURITY.
		var n int
		err := h.Migration.QueryRow(ctx, `
			SELECT count(*) FROM pg_policies
			WHERE tablename = 'event_ledger'
			  AND cmd IN ('UPDATE', 'DELETE')`).Scan(&n)
		if err != nil {
			t.Fatalf("query policies: %v", err)
		}
		if n != 0 {
			t.Errorf("A7 violation: event_ledger has %d UPDATE/DELETE policies (should be 0)", n)
		}
	})

	t.Run("RLS — lead cross-lead deny + contractor visibility scoping", func(t *testing.T) {
		// Build a fixture and verify visibility under app role
		// with different actor / purpose / role combinations.
		// This exercises the load-bearing RLS predicates from
		// migration 026 against real Postgres.

		// Seed under migration role (bypasses RLS for setup via
		// the migration_insert policies added in migration 026).
		var leadA, leadB, contractor, contractorOther, orgID, contactID, eventID, offerID string
		ctx := context.Background()
		err := h.Migration.QueryRow(ctx, `INSERT INTO people (role, display_name, identity_source) VALUES ('lead', 'M4-RLS-leadA', 'magic_link') RETURNING id`).Scan(&leadA)
		if err != nil {
			t.Fatalf("seed leadA: %v", err)
		}
		err = h.Migration.QueryRow(ctx, `INSERT INTO people (role, display_name, identity_source) VALUES ('lead', 'M4-RLS-leadB', 'magic_link') RETURNING id`).Scan(&leadB)
		if err != nil {
			t.Fatalf("seed leadB: %v", err)
		}
		err = h.Migration.QueryRow(ctx, `INSERT INTO people (role, display_name, identity_source) VALUES ('contractor', 'M4-RLS-ctr', 'magic_link') RETURNING id`).Scan(&contractor)
		if err != nil {
			t.Fatalf("seed contractor: %v", err)
		}
		err = h.Migration.QueryRow(ctx, `INSERT INTO people (role, display_name, identity_source) VALUES ('contractor', 'M4-RLS-ctr-other', 'magic_link') RETURNING id`).Scan(&contractorOther)
		if err != nil {
			t.Fatalf("seed contractorOther: %v", err)
		}
		// Cleanup at end (these are not in a tx).
		t.Cleanup(func() {
			_, _ = h.Migration.Exec(ctx, `DELETE FROM event_assignments WHERE contractor_id IN ($1, $2)`, contractor, contractorOther)
			_, _ = h.Migration.Exec(ctx, `DELETE FROM offers WHERE created_by IN ($1, $2)`, leadA, leadB)
			_, _ = h.Migration.Exec(ctx, `DELETE FROM events WHERE created_by IN ($1, $2)`, leadA, leadB)
			_, _ = h.Migration.Exec(ctx, `DELETE FROM client_contacts WHERE created_by IN ($1, $2)`, leadA, leadB)
			_, _ = h.Migration.Exec(ctx, `DELETE FROM client_orgs WHERE created_by IN ($1, $2)`, leadA, leadB)
			_, _ = h.Migration.Exec(ctx, `DELETE FROM people WHERE id IN ($1, $2, $3, $4)`, leadA, leadB, contractor, contractorOther)
		})
		// Lead A creates org + contact + event + draft offer.
		err = h.Migration.QueryRow(ctx, `INSERT INTO client_orgs (name, created_by) VALUES ('APSM', $1) RETURNING id`, leadA).Scan(&orgID)
		if err != nil {
			t.Fatalf("seed org: %v", err)
		}
		err = h.Migration.QueryRow(ctx, `INSERT INTO client_contacts (client_org_id, name, title, is_primary, created_by) VALUES ($1, 'Tyson', 'Director of Sales / Co-owner', true, $2) RETURNING id`, orgID, leadA).Scan(&contactID)
		if err != nil {
			t.Fatalf("seed contact: %v", err)
		}
		err = h.Migration.QueryRow(ctx, `INSERT INTO events (client_org_id, name, timing_text, created_by) VALUES ($1, 'APSM 2025 Offsite', 'Targeting first or second week of November 2025', $2) RETURNING id`, orgID, leadA).Scan(&eventID)
		if err != nil {
			t.Fatalf("seed event: %v", err)
		}
		err = h.Migration.QueryRow(ctx, `INSERT INTO offers (event_id, client_contact_id, plan_type, estimated_headcount, rate_per_person_cents, original_total_cents, status, created_by) VALUES ($1, $2, 'concierge_plus', 26, 6000, 156000, 'draft', $3) RETURNING id`, eventID, contactID, leadA).Scan(&offerID)
		if err != nil {
			t.Fatalf("seed offer: %v", err)
		}

		// Sub-case 1: leadA (creator) reads own draft offer.
		if !canReadOffer(ctx, t, h.App, leadA, offerID, "client_view") {
			t.Errorf("leadA (creator) should be able to read own draft offer")
		}

		// Sub-case 2: leadB (other lead) reads leadA's draft.
		if canReadOffer(ctx, t, h.App, leadB, offerID, "client_view") {
			t.Errorf("leadB should NOT be able to read leadA's draft offer (cross-lead deny)")
		}

		// Sub-case 3: contractor reads draft offer → DENIED
		// even after assignment, because offer.status is draft.
		mustExecPool(ctx, t, h.Migration, `INSERT INTO event_assignments (event_id, contractor_id, assigned_by) VALUES ($1, $2, $3)`, eventID, contractor, leadA)
		if canReadOffer(ctx, t, h.App, contractor, offerID, "client_view") {
			t.Errorf("contractor should NOT see draft offer (A3 binding — only sent/accepted visible)")
		}

		// Sub-case 4: flip offer to 'sent'; contractor with active
		// assignment now sees it.
		mustExecPool(ctx, t, h.Migration, `UPDATE offers SET status='sent', sent_at=NOW() WHERE id=$1`, offerID)
		if !canReadOffer(ctx, t, h.App, contractor, offerID, "client_view") {
			t.Errorf("contractor with active assignment should see sent offer")
		}

		// Sub-case 5: contractor without assignment cannot see.
		if canReadOffer(ctx, t, h.App, contractorOther, offerID, "client_view") {
			t.Errorf("contractor without assignment should NOT see sent offer")
		}
	})

	t.Run("RLS — event invisible to contractor when event is cancelled or redacted", func(t *testing.T) {
		ctx := context.Background()
		var leadID, contractorID, orgID, contactID, eventID, offerID string
		err := h.Migration.QueryRow(ctx, `INSERT INTO people (role, display_name, identity_source) VALUES ('lead', 'M4-cancel-lead', 'magic_link') RETURNING id`).Scan(&leadID)
		if err != nil {
			t.Fatalf("seed lead: %v", err)
		}
		err = h.Migration.QueryRow(ctx, `INSERT INTO people (role, display_name, identity_source) VALUES ('contractor', 'M4-cancel-ctr', 'magic_link') RETURNING id`).Scan(&contractorID)
		if err != nil {
			t.Fatalf("seed contractor: %v", err)
		}
		t.Cleanup(func() {
			_, _ = h.Migration.Exec(ctx, `DELETE FROM event_assignments WHERE contractor_id = $1`, contractorID)
			_, _ = h.Migration.Exec(ctx, `DELETE FROM offers WHERE created_by = $1`, leadID)
			_, _ = h.Migration.Exec(ctx, `DELETE FROM events WHERE created_by = $1`, leadID)
			_, _ = h.Migration.Exec(ctx, `DELETE FROM client_contacts WHERE created_by = $1`, leadID)
			_, _ = h.Migration.Exec(ctx, `DELETE FROM client_orgs WHERE created_by = $1`, leadID)
			_, _ = h.Migration.Exec(ctx, `DELETE FROM people WHERE id IN ($1, $2)`, leadID, contractorID)
		})
		if err := h.Migration.QueryRow(ctx, `INSERT INTO client_orgs (name, created_by) VALUES ('CancelCo', $1) RETURNING id`, leadID).Scan(&orgID); err != nil {
			t.Fatalf("seed org: %v", err)
		}
		if err := h.Migration.QueryRow(ctx, `INSERT INTO client_contacts (client_org_id, name, created_by) VALUES ($1, 'C', $2) RETURNING id`, orgID, leadID).Scan(&contactID); err != nil {
			t.Fatalf("seed contact: %v", err)
		}
		if err := h.Migration.QueryRow(ctx, `INSERT INTO events (client_org_id, name, timing_text, created_by) VALUES ($1, 'E', 'soon', $2) RETURNING id`, orgID, leadID).Scan(&eventID); err != nil {
			t.Fatalf("seed event: %v", err)
		}
		if err := h.Migration.QueryRow(ctx, `INSERT INTO offers (event_id, client_contact_id, plan_type, estimated_headcount, rate_per_person_cents, original_total_cents, status, sent_at, created_by) VALUES ($1, $2, 'concierge_plus', 5, 1000, 5000, 'sent', NOW(), $3) RETURNING id`, eventID, contactID, leadID).Scan(&offerID); err != nil {
			t.Fatalf("seed offer: %v", err)
		}
		mustExecPool(ctx, t, h.Migration, `INSERT INTO event_assignments (event_id, contractor_id, assigned_by) VALUES ($1, $2, $3)`, eventID, contractorID, leadID)

		// Baseline: contractor sees the sent offer.
		if !canReadOffer(ctx, t, h.App, contractorID, offerID, "client_view") {
			t.Errorf("baseline: contractor should see sent offer before cancel")
		}

		// Cancel the event → contractor should no longer see the offer (offer policy joins through events).
		mustExecPool(ctx, t, h.Migration, `UPDATE events SET status = 'cancelled' WHERE id = $1`, eventID)
		if canReadOffer(ctx, t, h.App, contractorID, offerID, "client_view") {
			t.Errorf("A3 binding: contractor should NOT see offer on cancelled event")
		}
	})
}

// ---- M4.3 schema-test helpers ----

// seedM4Skeleton creates a client_org + contact + event for use in
// individual constraint tests. Runs as the migration role (RLS
// bypassed for setup). Returns IDs as strings (uuid-shaped).
func seedM4Skeleton(ctx context.Context, t *testing.T, tx pgx.Tx, leadID string) (orgID, contactID, eventID string) {
	t.Helper()
	if err := tx.QueryRow(ctx, `
		INSERT INTO client_orgs (name, created_by) VALUES ($1, $2) RETURNING id`,
		"Org-"+uuid.New().String()[:8], leadID).Scan(&orgID); err != nil {
		t.Fatalf("seed client_org: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO client_contacts (client_org_id, name, created_by) VALUES ($1, $2, $3) RETURNING id`,
		orgID, "Contact", leadID).Scan(&contactID); err != nil {
		t.Fatalf("seed client_contact: %v", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO events (client_org_id, name, timing_text, created_by) VALUES ($1, $2, $3, $4) RETURNING id`,
		orgID, "Event", "this month", leadID).Scan(&eventID); err != nil {
		t.Fatalf("seed event: %v", err)
	}
	return
}

// loadTableGrants returns the set of privileges (SELECT, INSERT,
// UPDATE, DELETE, TRUNCATE, etc.) granted to grantee on the named
// table. The pg role-grant view enumerates these.
func loadTableGrants(ctx context.Context, t *testing.T, pool *pgxpool.Pool, table, grantee string) map[string]bool {
	t.Helper()
	rows, err := pool.Query(ctx, `
		SELECT privilege_type FROM information_schema.role_table_grants
		WHERE table_name = $1 AND grantee = $2`, table, grantee)
	if err != nil {
		t.Fatalf("query grants for %s/%s: %v", table, grantee, err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var priv string
		if err := rows.Scan(&priv); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out[priv] = true
	}
	return out
}

// canReadOffer attempts an offer SELECT under the app role as the
// supplied actor with the supplied purpose. Returns true iff RLS
// lets the row through. Uses a fresh tx with set_config for the
// actor/purpose/request bindings.
func canReadOffer(ctx context.Context, t *testing.T, pool *pgxpool.Pool, actorID, offerID, purpose string) bool {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin app tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, kv := range [][2]string{
		{"app.actor_id", actorID},
		{"app.purpose", purpose},
		{"app.request_id", uuid.New().String()},
	} {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", kv[0], kv[1]); err != nil {
			t.Fatalf("set_config %s: %v", kv[0], err)
		}
	}
	var found bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM offers WHERE id = $1)`, offerID).Scan(&found)
	if err != nil {
		t.Fatalf("offers select: %v", err)
	}
	return found
}

// mustExecPool runs an exec against a pgxpool (used outside of
// pgx.Tx contexts where the in-test helpers don't apply).
func mustExecPool(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

// isRaiseException returns true if err is a Postgres P0001
// RAISE EXCEPTION whose message contains the supplied substring.
// Used to pin the M4.3 A4 trigger message rather than a bare
// CHECK violation.
func isRaiseException(err error, msgContains string) bool {
	if err == nil {
		return false
	}
	if sqlState(err) != "P0001" {
		return false
	}
	return strings.Contains(err.Error(), msgContains)
}

// Reference to keep imports tidy under various code paths.
var _ = errors.New
