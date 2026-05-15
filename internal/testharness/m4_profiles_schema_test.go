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

// uniqueSuffix returns a short random tag so test rows that
// reuse the testharness's no-truncate-between-runs pattern can
// still seed unique external_identity values across successive
// runs against the same DB.
func uniqueSuffix(t *testing.T) string {
	t.Helper()
	return uuid.NewString()
}

// m4_profiles_schema_test.go — M4.2 slice B.
//
// Schema + RLS contract for `person_profiles` + `person_profile_history`
// + the SECURITY-DEFINER history trigger.
//
// Coverage:
//   * Table exists with expected columns + defaults.
//   * Contractor can INSERT/UPDATE own profile under bio_write;
//     cannot INSERT/UPDATE someone else's.
//   * Subject can SELECT own under bio_view.
//   * Lead can SELECT a contractor they currently OR historically
//     lead under bio_view; stranger lead gets zero rows.
//   * Lead cannot INSERT/UPDATE a contractor's profile.
//   * Empty / NULL profile_photo_url accepted.
//   * Non-HTTPS profile_photo_url rejected by DB CHECK.
//   * about_me > 4000 chars rejected by DB CHECK.
//   * History row written on every INSERT/UPDATE.
//   * App role CANNOT directly INSERT/UPDATE/DELETE history
//     (GRANT-layer refusal).
//   * phone_visible_to_lead defaults FALSE.

func TestM4ProfilesSchema(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	// Pre-clean: ensure no orphans from a prior run interfere.
	// Migration role has SELECT/UPDATE/DELETE on both tables.
	t.Cleanup(func() {
		_, _ = h.Migration.Exec(ctx, `
			DELETE FROM person_profile_history
			WHERE person_id IN (
				SELECT id FROM people WHERE display_name LIKE 'M4.2 schema %'
			)`)
		_, _ = h.Migration.Exec(ctx, `
			DELETE FROM person_profiles
			WHERE person_id IN (
				SELECT id FROM people WHERE display_name LIKE 'M4.2 schema %'
			)`)
		_, _ = h.Migration.Exec(ctx, `
			DELETE FROM relationships
			WHERE lead_id IN (SELECT id FROM people WHERE display_name LIKE 'M4.2 schema %')
			   OR contractor_id IN (SELECT id FROM people WHERE display_name LIKE 'M4.2 schema %')`)
		_, _ = h.Migration.Exec(ctx, `
			DELETE FROM people WHERE display_name LIKE 'M4.2 schema %'`)
	})

	t.Run("expected columns present with sane defaults", func(t *testing.T) {
		var (
			hasPhoneVisible bool
			defaultExpr     *string
		)
		err := h.Migration.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_name='person_profiles'
				  AND column_name='phone_visible_to_lead'
			),
			(SELECT column_default
			   FROM information_schema.columns
			   WHERE table_name='person_profiles' AND column_name='phone_visible_to_lead')`,
		).Scan(&hasPhoneVisible, &defaultExpr)
		if err != nil {
			t.Fatalf("introspect: %v", err)
		}
		if !hasPhoneVisible {
			t.Fatal("phone_visible_to_lead column missing")
		}
		if defaultExpr == nil || !strings.Contains(*defaultExpr, "false") {
			t.Errorf("phone_visible_to_lead default: got %v, want false", defaultExpr)
		}

		// All A9 columns present.
		var cols []string
		rows, err := h.Migration.Query(ctx, `
			SELECT column_name FROM information_schema.columns
			WHERE table_name='person_profiles'`)
		if err != nil {
			t.Fatalf("list columns: %v", err)
		}
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				t.Fatalf("scan: %v", err)
			}
			cols = append(cols, c)
		}
		rows.Close()
		expected := []string{
			"person_id", "profile_photo_url", "hometown", "current_location",
			"timezone", "position_title", "hire_date", "about_me",
			"phone", "phone_visible_to_lead", "created_at", "updated_at",
			"updated_by", "redacted_at", "redacted_by",
		}
		for _, want := range expected {
			if !contains(cols, want) {
				t.Errorf("column %q missing from person_profiles", want)
			}
		}
	})

	t.Run("contractor INSERT + UPDATE own profile under bio_write", func(t *testing.T) {
		// Use the migration pool directly (no AsActor rollback)
		// so we can persist + observe the trigger's writes via
		// the migration role afterwards — the app role's RLS
		// gates history reads behind `audit_review`+policy_owner,
		// which is the right shape for production but blocks
		// the test from observing trigger writes from within
		// the app-context tx.
		contractorID := seedProfilesPerson(t, h, "contractor", "M4.2 schema selfINS contractor")

		// Run the contractor's writes through the app role under
		// bio_write. Each tx is short-lived and rolls back via
		// AsActor — but the trigger writes are visible to the
		// migration role afterwards because the trigger commits
		// inside the SAME tx that the app-role write created,
		// and the rollback applies to the whole tx.
		//
		// Wait — that means the writes ARE rolled back. The
		// correct shape: do the writes via migration role here
		// (this test isn't about whether RLS lets the contractor
		// write; the "cross INSERT/UPDATE" sub-test covers that)
		// and just observe the trigger's effect via the
		// migration role's SELECT on history.
		//
		// The contractor-self-write RLS path IS tested via the
		// AsActor block below — we just confirm the policy
		// accepts it and the writes succeed (no error returned)
		// without trying to read history through the app role.
		h.AsActor(t, testharness.ActorContext{
			ActorID:   contractorID,
			Purpose:   "bio_write",
			RequestID: "req-self-ins-rls-check",
		}, func(ctx context.Context, tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `
				INSERT INTO person_profiles (person_id, hometown, updated_by)
				VALUES ($1, 'Austin', $1)`, contractorID); err != nil {
				t.Errorf("RLS check: contractor self-INSERT under bio_write: %v", err)
			}
			if _, err := tx.Exec(ctx, `
				UPDATE person_profiles
				   SET current_location='Berlin, DE', updated_at=NOW(), updated_by=$1
				 WHERE person_id=$1`, contractorID); err != nil {
				t.Errorf("RLS check: contractor self-UPDATE under bio_write: %v", err)
			}
		})

		// AsActor rolled back, so the row above doesn't persist.
		// Now do the SAME operations via migration role (which
		// has its own migration policies) and observe history
		// writes through the migration role's SELECT-everything
		// policy. The trigger fires for migration-role writes
		// too — it's just a regular AFTER trigger.
		mustExecMig(t, h.Migration, `INSERT INTO person_profiles (person_id, hometown, updated_by) VALUES ($1, 'Austin', $1)`, contractorID)
		mustExecMig(t, h.Migration, `UPDATE person_profiles SET current_location='Berlin, DE', updated_at=NOW(), updated_by=$1 WHERE person_id=$1`, contractorID)

		var historyCount int
		if err := h.Migration.QueryRow(ctx, `SELECT count(*) FROM person_profile_history WHERE person_id=$1`, contractorID).Scan(&historyCount); err != nil {
			t.Fatalf("history count: %v", err)
		}
		// 1 INSERT + 1 UPDATE = 2 history rows.
		if historyCount != 2 {
			t.Errorf("history rows: got %d, want 2", historyCount)
		}
		var nullOld, nonNullOld int
		h.Migration.QueryRow(ctx, `SELECT count(*) FROM person_profile_history WHERE person_id=$1 AND old_snapshot IS NULL`, contractorID).Scan(&nullOld)
		h.Migration.QueryRow(ctx, `SELECT count(*) FROM person_profile_history WHERE person_id=$1 AND old_snapshot IS NOT NULL`, contractorID).Scan(&nonNullOld)
		if nullOld != 1 || nonNullOld != 1 {
			t.Errorf("history snapshot shape: nullOld=%d nonNullOld=%d, want 1 each", nullOld, nonNullOld)
		}
	})

	t.Run("contractor CANNOT INSERT/UPDATE another person's profile", func(t *testing.T) {
		a := seedProfilesPerson(t, h, "contractor", "M4.2 schema crossA")
		b := seedProfilesPerson(t, h, "contractor", "M4.2 schema crossB")
		// Pre-seed B's profile via migration role so an UPDATE
		// target exists.
		mustExecMig(t, h.Migration, `
			INSERT INTO person_profiles (person_id, hometown, updated_by)
			VALUES ($1, 'Madrid', $1)`, b)

		h.AsActor(t, testharness.ActorContext{
			ActorID:   a,
			Purpose:   "bio_write",
			RequestID: "req-cross-1",
		}, func(ctx context.Context, tx pgx.Tx) {
			// Cross-INSERT: A tries to claim B's person_id.
			_, err := tx.Exec(ctx, `
				INSERT INTO person_profiles (person_id, hometown, updated_by)
				VALUES ($1, 'Forged', $2)`, b, a)
			if err == nil {
				t.Error("cross INSERT should be refused by RLS WITH CHECK")
			} else if !isRLSDenial(err) {
				t.Errorf("cross INSERT: got %v, want RLS denial", err)
			}
		})

		h.AsActor(t, testharness.ActorContext{
			ActorID:   a,
			Purpose:   "bio_write",
			RequestID: "req-cross-2",
		}, func(ctx context.Context, tx pgx.Tx) {
			// Cross-UPDATE: A tries to mutate B's row. RLS USING
			// filters the row out → UPDATE matches zero rows. No
			// error; check rowcount.
			tag, err := tx.Exec(ctx, `
				UPDATE person_profiles SET hometown='Forged', updated_at=NOW(), updated_by=$1
				 WHERE person_id=$2`, a, b)
			if err != nil {
				t.Fatalf("cross UPDATE exec: %v", err)
			}
			if tag.RowsAffected() != 0 {
				t.Errorf("cross UPDATE matched %d rows, want 0", tag.RowsAffected())
			}
		})
	})

	t.Run("lead CAN SELECT contractor profile under bio_view (active relationship)", func(t *testing.T) {
		lead := seedProfilesPerson(t, h, "lead", "M4.2 schema lead-active")
		contractor := seedProfilesPerson(t, h, "contractor", "M4.2 schema active-c")
		mustExecMig(t, h.Migration, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1, $2)`, lead, contractor)
		mustExecMig(t, h.Migration, `
			INSERT INTO person_profiles (person_id, hometown, updated_by) VALUES ($1, 'Lisbon', $1)`, contractor)

		h.AsActor(t, testharness.ActorContext{
			ActorID:   lead,
			Purpose:   "bio_view",
			RequestID: "req-lead-active",
		}, func(ctx context.Context, tx pgx.Tx) {
			var hometown string
			err := tx.QueryRow(ctx, `SELECT hometown FROM person_profiles WHERE person_id=$1`, contractor).Scan(&hometown)
			if err != nil {
				t.Errorf("lead SELECT (active): %v", err)
			}
			if hometown != "Lisbon" {
				t.Errorf("hometown: got %q, want Lisbon", hometown)
			}
		})
	})

	t.Run("lead CAN SELECT contractor profile when relationship has ended (past stewardship)", func(t *testing.T) {
		lead := seedProfilesPerson(t, h, "lead", "M4.2 schema lead-past")
		contractor := seedProfilesPerson(t, h, "contractor", "M4.2 schema past-c")
		// Relationship ended in the past. Per A8 / loadContractorForLead,
		// past stewardship still allows reads.
		mustExecMig(t, h.Migration,
			`INSERT INTO relationships (lead_id, contractor_id, started_at, ended_at)
			 VALUES ($1, $2, NOW() - INTERVAL '12 months', NOW() - INTERVAL '1 month')`,
			lead, contractor)
		mustExecMig(t, h.Migration, `
			INSERT INTO person_profiles (person_id, hometown, updated_by) VALUES ($1, 'Porto', $1)`, contractor)

		h.AsActor(t, testharness.ActorContext{
			ActorID:   lead,
			Purpose:   "bio_view",
			RequestID: "req-lead-past",
		}, func(ctx context.Context, tx pgx.Tx) {
			var hometown string
			err := tx.QueryRow(ctx, `SELECT hometown FROM person_profiles WHERE person_id=$1`, contractor).Scan(&hometown)
			if err != nil {
				t.Errorf("A8 binding: past-stewardship SELECT failed: %v", err)
			}
			if hometown != "Porto" {
				t.Errorf("hometown: got %q, want Porto", hometown)
			}
		})
	})

	t.Run("stranger lead CANNOT SELECT contractor profile", func(t *testing.T) {
		strangerLead := seedProfilesPerson(t, h, "lead", "M4.2 schema lead-stranger")
		contractor := seedProfilesPerson(t, h, "contractor", "M4.2 schema unrelated-c")
		// NO relationships row.
		mustExecMig(t, h.Migration, `
			INSERT INTO person_profiles (person_id, hometown, updated_by) VALUES ($1, 'Madrid', $1)`, contractor)

		h.AsActor(t, testharness.ActorContext{
			ActorID:   strangerLead,
			Purpose:   "bio_view",
			RequestID: "req-stranger",
		}, func(ctx context.Context, tx pgx.Tx) {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM person_profiles WHERE person_id=$1`, contractor).Scan(&n); err != nil {
				t.Fatalf("stranger SELECT count: %v", err)
			}
			if n != 0 {
				t.Errorf("stranger lead SELECT: got %d rows, want 0 (uniform deny)", n)
			}
		})
	})

	t.Run("lead CANNOT UPDATE contractor profile", func(t *testing.T) {
		lead := seedProfilesPerson(t, h, "lead", "M4.2 schema lead-ed")
		contractor := seedProfilesPerson(t, h, "contractor", "M4.2 schema editblocked-c")
		mustExecMig(t, h.Migration, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1, $2)`, lead, contractor)
		mustExecMig(t, h.Migration, `
			INSERT INTO person_profiles (person_id, hometown, updated_by) VALUES ($1, 'Original', $1)`, contractor)

		// Lead's bio_write attempt: there's no lead_update
		// policy on person_profiles, so the UPDATE matches no rows.
		h.AsActor(t, testharness.ActorContext{
			ActorID:   lead,
			Purpose:   "bio_write",
			RequestID: "req-lead-ed",
		}, func(ctx context.Context, tx pgx.Tx) {
			tag, err := tx.Exec(ctx, `
				UPDATE person_profiles SET hometown='Manager edit', updated_at=NOW(), updated_by=$1
				 WHERE person_id=$2`, lead, contractor)
			if err != nil {
				t.Fatalf("lead UPDATE exec: %v", err)
			}
			if tag.RowsAffected() != 0 {
				t.Errorf("lead UPDATE on contractor: matched %d rows, want 0 (RLS no lead-update policy)", tag.RowsAffected())
			}
		})
		// Verify the row wasn't actually mutated.
		var hometown string
		if err := h.Migration.QueryRow(ctx, `SELECT hometown FROM person_profiles WHERE person_id=$1`, contractor).Scan(&hometown); err != nil {
			t.Fatalf("verify untouched: %v", err)
		}
		if hometown != "Original" {
			t.Errorf("row was mutated by lead: hometown=%q", hometown)
		}
	})

	t.Run("photo_url CHECK accepts empty/NULL, rejects non-HTTPS", func(t *testing.T) {
		person := seedProfilesPerson(t, h, "contractor", "M4.2 schema photo")

		// Empty string accepted.
		mustExecMig(t, h.Migration, `
			INSERT INTO person_profiles (person_id, profile_photo_url, updated_by)
			VALUES ($1, '', $1)`, person)

		// NULL accepted (set via UPDATE).
		mustExecMig(t, h.Migration, `UPDATE person_profiles SET profile_photo_url=NULL, updated_at=NOW(), updated_by=$1 WHERE person_id=$1`, person)

		// HTTPS accepted.
		mustExecMig(t, h.Migration, `UPDATE person_profiles SET profile_photo_url='https://example.com/img.png', updated_at=NOW(), updated_by=$1 WHERE person_id=$1`, person)

		// Non-HTTPS rejected.
		_, err := h.Migration.Exec(ctx, `UPDATE person_profiles SET profile_photo_url='http://insecure.example.com/img.png', updated_at=NOW(), updated_by=$1 WHERE person_id=$1`, person)
		if err == nil {
			t.Error("non-HTTPS photo URL should be refused by CHECK")
		} else if !isCheckViolationLocal(err) {
			t.Errorf("non-HTTPS photo URL: got %v, want check_violation", err)
		}

		// ftp:// rejected.
		_, err = h.Migration.Exec(ctx, `UPDATE person_profiles SET profile_photo_url='ftp://example.com/img.png', updated_at=NOW(), updated_by=$1 WHERE person_id=$1`, person)
		if err == nil {
			t.Error("ftp:// photo URL should be refused by CHECK")
		}
	})

	t.Run("photo_url CHECK row-binds managed-path to own person_id", func(t *testing.T) {
		// M5.x PR C — migration 041 tightens the managed-path
		// branch of person_profiles_photo_url_row_bound so
		// the URL MUST match the row's own person_id. A
		// plant-a-row write that points at another person's
		// path is rejected at INSERT / UPDATE time.
		//
		// Use a random suffix so successive runs against the
		// same DB don't collide on the people_external_identity
		// unique constraint (testharness does not truncate
		// between runs — every test name must be unique per
		// run).
		suffix := uniqueSuffix(t)
		owner := seedProfilesPerson(t, h, "contractor", "M5.x PR C own-path "+suffix)
		other := seedProfilesPerson(t, h, "contractor", "M5.x PR C other-path "+suffix)

		// Build URLs Go-side to keep SQL parameter types
		// unambiguous (pgx struggles to deduce types when the
		// same $N is used as both UUID and text in one query).
		ownPath := "/api/profile-photos/" + owner + "/abcdef0123456789abcdef0123456789.jpg"
		ownPath2 := "/api/profile-photos/" + owner + "/new0123456789abcdef0123456789ff.jpg"
		otherPath := "/api/profile-photos/" + other + "/abcdef0123456789abcdef0123456789.jpg"

		// Own-path managed URL accepted.
		mustExecMig(t, h.Migration, `
			INSERT INTO person_profiles (person_id, profile_photo_url, updated_by)
			VALUES ($1, $2, $1)`, owner, ownPath)

		// Update to a different own-path managed URL accepted.
		mustExecMig(t, h.Migration, `
			UPDATE person_profiles
			SET profile_photo_url = $2, updated_at = NOW(), updated_by = $1
			WHERE person_id = $1`, owner, ownPath2)

		// Other person's managed URL — REJECTED.
		_, err := h.Migration.Exec(ctx, `
			UPDATE person_profiles
			SET profile_photo_url = $2, updated_at = NOW(), updated_by = $1
			WHERE person_id = $1`, owner, otherPath)
		if err == nil {
			t.Error("managed URL pointing at OTHER person's path should be refused by CHECK (Doc 2 v1.4 plant-a-row mitigation)")
		} else if !isCheckViolationLocal(err) {
			t.Errorf("other-person managed URL: got %v, want check_violation", err)
		}

		// Bare '/api/profile-photos/<filename>' (no person_id segment) — REJECTED.
		_, err = h.Migration.Exec(ctx, `
			UPDATE person_profiles
			SET profile_photo_url = '/api/profile-photos/abcdef0123456789abcdef0123456789.jpg',
			    updated_at = NOW(), updated_by = $1
			WHERE person_id = $1`, owner)
		if err == nil {
			t.Error("managed URL with no person_id segment should be refused by CHECK")
		}

		// '/api/profile-photos/' alone (no filename, no person_id) — REJECTED.
		_, err = h.Migration.Exec(ctx, `
			UPDATE person_profiles
			SET profile_photo_url = '/api/profile-photos/',
			    updated_at = NOW(), updated_by = $1
			WHERE person_id = $1`, owner)
		if err == nil {
			t.Error("bare /api/profile-photos/ should be refused by CHECK")
		}

		// The constraint is named per Doc 3 v2.5: confirm it
		// exists on the table with the expected name so a
		// future migration that drops it (without replacing it)
		// would fail this assertion loudly.
		var constraintName string
		if err := h.Migration.QueryRow(ctx, `
			SELECT conname FROM pg_constraint
			WHERE conrelid = 'person_profiles'::regclass
			  AND conname = 'person_profiles_photo_url_row_bound'`,
		).Scan(&constraintName); err != nil {
			t.Errorf("expected constraint person_profiles_photo_url_row_bound on person_profiles, got query err: %v", err)
		}
	})

	t.Run("about_me > 4000 chars rejected", func(t *testing.T) {
		person := seedProfilesPerson(t, h, "contractor", "M4.2 schema about")
		mustExecMig(t, h.Migration, `INSERT INTO person_profiles (person_id, updated_by) VALUES ($1, $1)`, person)

		long := strings.Repeat("a", 4001)
		_, err := h.Migration.Exec(ctx, `UPDATE person_profiles SET about_me=$2, updated_at=NOW(), updated_by=$1 WHERE person_id=$1`, person, long)
		if err == nil {
			t.Error("about_me > 4000 should be refused by CHECK")
		} else if !isCheckViolationLocal(err) {
			t.Errorf("oversize about_me: got %v, want check_violation", err)
		}

		// 4000 exactly is OK.
		ok := strings.Repeat("a", 4000)
		if _, err := h.Migration.Exec(ctx, `UPDATE person_profiles SET about_me=$2, updated_at=NOW(), updated_by=$1 WHERE person_id=$1`, person, ok); err != nil {
			t.Errorf("about_me=4000 should be accepted: %v", err)
		}
	})

	t.Run("history trigger writes on insert AND update", func(t *testing.T) {
		person := seedProfilesPerson(t, h, "contractor", "M4.2 schema hist")
		mustExecMig(t, h.Migration, `INSERT INTO person_profiles (person_id, hometown, updated_by) VALUES ($1, 'v1', $1)`, person)
		mustExecMig(t, h.Migration, `UPDATE person_profiles SET hometown='v2', updated_at=NOW(), updated_by=$1 WHERE person_id=$1`, person)
		mustExecMig(t, h.Migration, `UPDATE person_profiles SET hometown='v3', updated_at=NOW(), updated_by=$1 WHERE person_id=$1`, person)

		var rows int
		if err := h.Migration.QueryRow(ctx, `SELECT count(*) FROM person_profile_history WHERE person_id=$1`, person).Scan(&rows); err != nil {
			t.Fatalf("history count: %v", err)
		}
		if rows != 3 {
			t.Errorf("history rows: got %d, want 3 (1 insert + 2 updates)", rows)
		}

		// The newest row reflects v3.
		var newSnap string
		if err := h.Migration.QueryRow(ctx, `
			SELECT new_snapshot->>'hometown'
			FROM person_profile_history WHERE person_id=$1
			ORDER BY changed_at DESC LIMIT 1`, person).Scan(&newSnap); err != nil {
			t.Fatalf("read newest snapshot: %v", err)
		}
		if newSnap != "v3" {
			t.Errorf("newest snapshot hometown: got %q, want v3", newSnap)
		}
	})

	t.Run("app role CANNOT directly INSERT/UPDATE/DELETE person_profile_history", func(t *testing.T) {
		// A6 binding — the trigger is the sole writer; the app
		// role has SELECT only on history. Each failed
		// permission attempt aborts the tx, so we use a fresh
		// AsActor (= fresh tx) per attempt rather than chain
		// them.
		dummy := seedProfilesPerson(t, h, "contractor", "M4.2 schema grants")
		mustExecMig(t, h.Migration, `INSERT INTO person_profiles (person_id, updated_by) VALUES ($1, $1)`, dummy)

		// INSERT denial.
		h.AsActor(t, testharness.ActorContext{
			ActorID:   dummy,
			Purpose:   "bio_write",
			RequestID: "req-grants-ins",
		}, func(ctx context.Context, tx pgx.Tx) {
			_, err := tx.Exec(ctx, `
				INSERT INTO person_profile_history (person_id, changed_by, new_snapshot)
				VALUES ($1, $1, '{}')`, dummy)
			if err == nil {
				t.Error("A6: app role INSERT into history should be refused at GRANT layer")
			} else if !strings.Contains(err.Error(), "permission denied") {
				t.Errorf("history INSERT: got %v, want permission denied", err)
			}
		})

		// UPDATE denial.
		h.AsActor(t, testharness.ActorContext{
			ActorID:   dummy,
			Purpose:   "bio_write",
			RequestID: "req-grants-upd",
		}, func(ctx context.Context, tx pgx.Tx) {
			_, err := tx.Exec(ctx, `UPDATE person_profile_history SET changed_by=$1 WHERE person_id=$1`, dummy)
			if err == nil {
				t.Error("A6: app role UPDATE on history should be refused at GRANT layer")
			} else if !strings.Contains(err.Error(), "permission denied") {
				t.Errorf("history UPDATE: got %v, want permission denied", err)
			}
		})

		// DELETE denial.
		h.AsActor(t, testharness.ActorContext{
			ActorID:   dummy,
			Purpose:   "bio_write",
			RequestID: "req-grants-del",
		}, func(ctx context.Context, tx pgx.Tx) {
			_, err := tx.Exec(ctx, `DELETE FROM person_profile_history WHERE person_id=$1`, dummy)
			if err == nil {
				t.Error("A6: app role DELETE on history should be refused at GRANT layer")
			} else if !strings.Contains(err.Error(), "permission denied") {
				t.Errorf("history DELETE: got %v, want permission denied", err)
			}
		})
	})

	t.Run("phone_visible_to_lead defaults to false", func(t *testing.T) {
		person := seedProfilesPerson(t, h, "contractor", "M4.2 schema phone-default")
		mustExecMig(t, h.Migration, `INSERT INTO person_profiles (person_id, phone, updated_by) VALUES ($1, '+1 555 1234', $1)`, person)

		var flag bool
		if err := h.Migration.QueryRow(ctx, `SELECT phone_visible_to_lead FROM person_profiles WHERE person_id=$1`, person).Scan(&flag); err != nil {
			t.Fatalf("read flag: %v", err)
		}
		if flag {
			t.Errorf("phone_visible_to_lead default: got true, want false (A4 binding)")
		}
	})

	t.Run("audit purposes + record_type registered", func(t *testing.T) {
		// Verify bio_view + bio_write are in purposes.
		var n int
		if err := h.Migration.QueryRow(ctx, `SELECT count(*) FROM purposes WHERE name IN ('bio_view','bio_write')`).Scan(&n); err != nil {
			t.Fatalf("purposes count: %v", err)
		}
		if n != 2 {
			t.Errorf("expected 2 M4.2 purposes registered, got %d", n)
		}

		// Verify record_type enum has 'person_profile'.
		var found bool
		err := h.Migration.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_enum e
				JOIN pg_type t ON t.oid = e.enumtypid
				WHERE t.typname='record_type' AND e.enumlabel='person_profile'
			)`).Scan(&found)
		if err != nil {
			t.Fatalf("enum check: %v", err)
		}
		if !found {
			t.Error("record_type enum missing 'person_profile' (A5 binding)")
		}
	})
}

// ---- helpers local to this test file ----

func seedProfilesPerson(t *testing.T, h *testharness.Harness, role, name string) string {
	t.Helper()
	var id string
	err := h.Migration.QueryRow(context.Background(), `
		INSERT INTO people (role, display_name, identity_source, external_identity, auth_active)
		VALUES ($1, $2, 'magic_link', $2, true)
		RETURNING id`, role, name).Scan(&id)
	if err != nil {
		t.Fatalf("seed person %q: %v", name, err)
	}
	return id
}

func mustExecMig(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("mig exec %q: %v", sql, err)
	}
}

func isRLSDenial(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "row-level security policy") ||
		strings.Contains(msg, "violates row-level security")
}

func isCheckViolationLocal(err error) bool {
	if err == nil {
		return false
	}
	// pgx wraps the error; sqlState 23514 is check_violation.
	// We check both the wrapped message and the underlying
	// state.
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return pgErr.SQLState() == "23514"
	}
	return strings.Contains(err.Error(), "check constraint")
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
