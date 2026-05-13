package testharness_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"offsite.com/hr-dashboard/internal/testharness"
)

// m4_team_kudos_schema_test.go — M4.1 slice B.
//
// Schema + RLS contract for migration 031:
//   * team_name column on person_profiles + length CHECK.
//   * record_type enum has 'team' and 'team_kudos_post'.
//   * purposes registry has 'team_view' and 'team_kudos_write'.
//   * team_kudos_posts CHECKs (body 1..1200, redaction
//     completeness, FKs).
//   * Tombstone-only BEFORE-UPDATE trigger rejects body /
//     mention / team_id / author_id / created_at mutations,
//     and rejects any UPDATE that sets edited_at non-NULL
//     (A2 forward-compat pin).
//   * RLS: lead can SELECT own team's posts; active
//     contractor can SELECT own team's posts; past
//     contractor and stranger cannot.
//   * INSERT requires author_id = actor_id; cross-team
//     INSERT denied.
//   * UPDATE permitted for author (tombstone own) and lead
//     (tombstone any in own team); denied for other
//     contractors.
//   * App role has no DELETE grant on team_kudos_posts.

func TestM4TeamKudosSchema(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	// Pre-clean for repeat runs.
	t.Cleanup(func() {
		cleanupM41Fixtures(h)
	})

	t.Run("team_name column exists with 80-char CHECK", func(t *testing.T) {
		var has bool
		err := h.Migration.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_name='person_profiles' AND column_name='team_name'
			)`).Scan(&has)
		if err != nil {
			t.Fatalf("introspect: %v", err)
		}
		if !has {
			t.Fatal("person_profiles.team_name missing")
		}
		// 81-char rejected, 80-char accepted.
		lead := seedM41Person(t, h, "lead", "M4.1B team-name-len")
		mustExecMig41(t, h, `INSERT INTO person_profiles (person_id, updated_by) VALUES ($1, $1)`, lead)
		_, err = h.Migration.Exec(ctx,
			`UPDATE person_profiles SET team_name=$2, updated_at=NOW(), updated_by=$1 WHERE person_id=$1`,
			lead, strings.Repeat("x", 81))
		if err == nil {
			t.Error("81-char team_name should be rejected by CHECK")
		} else if !isCheckViolationM41(err) {
			t.Errorf("81-char team_name: got %v, want check_violation", err)
		}
		if _, err := h.Migration.Exec(ctx,
			`UPDATE person_profiles SET team_name=$2, updated_at=NOW(), updated_by=$1 WHERE person_id=$1`,
			lead, strings.Repeat("x", 80)); err != nil {
			t.Errorf("80-char team_name should be accepted: %v", err)
		}
	})

	t.Run("record_type enum has 'team' + 'team_kudos_post'", func(t *testing.T) {
		for _, label := range []string{"team", "team_kudos_post"} {
			var found bool
			err := h.Migration.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM pg_enum e JOIN pg_type t ON t.oid=e.enumtypid
					WHERE t.typname='record_type' AND e.enumlabel=$1
				)`, label).Scan(&found)
			if err != nil {
				t.Fatalf("enum check: %v", err)
			}
			if !found {
				t.Errorf("record_type missing %q (A3 binding)", label)
			}
		}
	})

	t.Run("purposes registry has team_view + team_kudos_write", func(t *testing.T) {
		var n int
		if err := h.Migration.QueryRow(ctx,
			`SELECT count(*) FROM purposes WHERE name IN ('team_view','team_kudos_write')`,
		).Scan(&n); err != nil {
			t.Fatalf("purposes count: %v", err)
		}
		if n != 2 {
			t.Errorf("purposes: expected 2 M4.1 entries, got %d", n)
		}
	})

	t.Run("body length CHECK rejects 0 and >1200", func(t *testing.T) {
		lead := seedM41Person(t, h, "lead", "M4.1B body-len-lead")
		contractor := seedM41Person(t, h, "contractor", "M4.1B body-len-c")
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1,$2)`, lead, contractor)

		// Empty body
		_, err := h.Migration.Exec(ctx,
			`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, '')`,
			lead, contractor)
		if err == nil {
			t.Error("empty body should be rejected by CHECK")
		} else if !isCheckViolationM41(err) {
			t.Errorf("empty body: got %v, want check_violation", err)
		}

		// 1201-char body
		_, err = h.Migration.Exec(ctx,
			`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, $3)`,
			lead, contractor, strings.Repeat("a", 1201))
		if err == nil {
			t.Error("1201-char body should be rejected by CHECK")
		}

		// 1200-char body accepted
		if _, err := h.Migration.Exec(ctx,
			`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, $3)`,
			lead, contractor, strings.Repeat("a", 1200)); err != nil {
			t.Errorf("1200-char body: got %v, want accepted", err)
		}
		// 1-char body accepted
		if _, err := h.Migration.Exec(ctx,
			`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, 'a')`,
			lead, contractor); err != nil {
			t.Errorf("1-char body: got %v, want accepted", err)
		}
	})

	t.Run("trigger rejects body / mention / team / author / created_at mutations", func(t *testing.T) {
		lead := seedM41Person(t, h, "lead", "M4.1B trig-lead")
		contractor := seedM41Person(t, h, "contractor", "M4.1B trig-c")
		other := seedM41Person(t, h, "contractor", "M4.1B trig-other")
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1,$2)`, lead, contractor)

		var postID uuid.UUID
		if err := h.Migration.QueryRow(ctx,
			`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, 'orig') RETURNING id`,
			lead, contractor,
		).Scan(&postID); err != nil {
			t.Fatalf("seed kudos: %v", err)
		}

		for _, tc := range []struct {
			name string
			sql  string
			args []any
		}{
			{"body mutation",
				`UPDATE team_kudos_posts SET body='edited' WHERE id=$1`,
				[]any{postID}},
			{"mention mutation",
				`UPDATE team_kudos_posts SET mentioned_person_id=$2 WHERE id=$1`,
				[]any{postID, other}},
			{"team_id mutation",
				`UPDATE team_kudos_posts SET team_id=$2 WHERE id=$1`,
				[]any{postID, other}},
			{"author_id mutation",
				`UPDATE team_kudos_posts SET author_id=$2 WHERE id=$1`,
				[]any{postID, other}},
			{"created_at mutation",
				`UPDATE team_kudos_posts SET created_at=NOW() - INTERVAL '1 day' WHERE id=$1`,
				[]any{postID}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := h.Migration.Exec(ctx, tc.sql, tc.args...)
				if err == nil {
					t.Errorf("%s should be rejected by trigger", tc.name)
				} else if !strings.Contains(err.Error(), "M4.1 A2") {
					t.Errorf("%s: got %v, want M4.1 A2 raise", tc.name, err)
				}
			})
		}
	})

	t.Run("trigger rejects edited_at set non-NULL (A2 forward-compat pin)", func(t *testing.T) {
		lead := seedM41Person(t, h, "lead", "M4.1B editat-lead")
		contractor := seedM41Person(t, h, "contractor", "M4.1B editat-c")
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1,$2)`, lead, contractor)

		var postID uuid.UUID
		if err := h.Migration.QueryRow(ctx,
			`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, 'orig') RETURNING id`,
			lead, contractor,
		).Scan(&postID); err != nil {
			t.Fatalf("seed kudos: %v", err)
		}

		_, err := h.Migration.Exec(ctx,
			`UPDATE team_kudos_posts SET edited_at=NOW() WHERE id=$1`, postID)
		if err == nil {
			t.Error("edited_at set non-NULL should be rejected (A2 v1 binding)")
		} else if !strings.Contains(err.Error(), "M4.1 A2") {
			t.Errorf("edited_at set: got %v, want M4.1 A2 raise", err)
		}
	})

	t.Run("tombstone UPDATE succeeds (redacted_* triple)", func(t *testing.T) {
		lead := seedM41Person(t, h, "lead", "M4.1B tomb-lead")
		contractor := seedM41Person(t, h, "contractor", "M4.1B tomb-c")
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1,$2)`, lead, contractor)

		var postID uuid.UUID
		if err := h.Migration.QueryRow(ctx,
			`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, 'orig') RETURNING id`,
			lead, contractor,
		).Scan(&postID); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if _, err := h.Migration.Exec(ctx, `
			UPDATE team_kudos_posts
			   SET redacted_at=NOW(), redacted_by=$2, redacted_reason='author_deleted'
			 WHERE id=$1`, postID, contractor); err != nil {
			t.Errorf("tombstone UPDATE should succeed: %v", err)
		}
	})

	t.Run("redaction-completeness CHECK rejects partial tombstone", func(t *testing.T) {
		lead := seedM41Person(t, h, "lead", "M4.1B redcheck-lead")
		contractor := seedM41Person(t, h, "contractor", "M4.1B redcheck-c")
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1,$2)`, lead, contractor)

		var postID uuid.UUID
		if err := h.Migration.QueryRow(ctx,
			`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, 'orig') RETURNING id`,
			lead, contractor,
		).Scan(&postID); err != nil {
			t.Fatalf("seed: %v", err)
		}
		_, err := h.Migration.Exec(ctx,
			`UPDATE team_kudos_posts SET redacted_at=NOW() WHERE id=$1`, postID)
		if err == nil {
			t.Error("partial tombstone (redacted_at set, redacted_by NULL) should be rejected")
		} else if !isCheckViolationM41(err) {
			t.Errorf("partial tombstone: got %v, want check_violation", err)
		}
	})

	t.Run("app role has no DELETE grant on team_kudos_posts", func(t *testing.T) {
		dummyLead := seedM41Person(t, h, "lead", "M4.1B nodel-lead")
		dummyContractor := seedM41Person(t, h, "contractor", "M4.1B nodel-c")
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1,$2)`, dummyLead, dummyContractor)

		var postID uuid.UUID
		if err := h.Migration.QueryRow(ctx,
			`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, 'orig') RETURNING id`,
			dummyLead, dummyContractor,
		).Scan(&postID); err != nil {
			t.Fatalf("seed: %v", err)
		}

		h.AsActor(t, testharness.ActorContext{
			ActorID: dummyContractor.String(), Purpose: "team_kudos_write",
			RequestID: "req-no-del",
		}, func(ctx context.Context, tx pgx.Tx) {
			_, err := tx.Exec(ctx, `DELETE FROM team_kudos_posts WHERE id=$1`, postID)
			if err == nil {
				t.Error("app role DELETE should be refused at GRANT layer")
			} else if !strings.Contains(err.Error(), "permission denied") {
				t.Errorf("app DELETE: got %v, want permission denied", err)
			}
		})
	})

	t.Run("lead can SELECT own team's posts under team_view", func(t *testing.T) {
		lead := seedM41Person(t, h, "lead", "M4.1B select-lead")
		contractor := seedM41Person(t, h, "contractor", "M4.1B select-c")
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1,$2)`, lead, contractor)

		var postID uuid.UUID
		if err := h.Migration.QueryRow(ctx,
			`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, 'visible') RETURNING id`,
			lead, contractor,
		).Scan(&postID); err != nil {
			t.Fatalf("seed: %v", err)
		}

		h.AsActor(t, testharness.ActorContext{
			ActorID: lead.String(), Purpose: "team_view",
			RequestID: "req-lead-sel",
		}, func(ctx context.Context, tx pgx.Tx) {
			var body string
			if err := tx.QueryRow(ctx, `SELECT body FROM team_kudos_posts WHERE id=$1`, postID).Scan(&body); err != nil {
				t.Errorf("lead SELECT own team: %v", err)
			}
			if body != "visible" {
				t.Errorf("body: got %q, want 'visible'", body)
			}
		})
	})

	t.Run("active contractor can SELECT own team's posts", func(t *testing.T) {
		lead := seedM41Person(t, h, "lead", "M4.1B active-c-lead")
		contractor := seedM41Person(t, h, "contractor", "M4.1B active-c-c")
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1,$2)`, lead, contractor)

		var postID uuid.UUID
		if err := h.Migration.QueryRow(ctx,
			`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, 'hi') RETURNING id`,
			lead, contractor,
		).Scan(&postID); err != nil {
			t.Fatalf("seed: %v", err)
		}

		h.AsActor(t, testharness.ActorContext{
			ActorID: contractor.String(), Purpose: "team_view",
			RequestID: "req-c-sel",
		}, func(ctx context.Context, tx pgx.Tx) {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM team_kudos_posts WHERE id=$1`, postID).Scan(&n); err != nil {
				t.Errorf("contractor SELECT own team: %v", err)
			}
			if n != 1 {
				t.Errorf("contractor SELECT: got %d rows, want 1", n)
			}
		})
	})

	t.Run("stranger contractor cannot SELECT", func(t *testing.T) {
		lead := seedM41Person(t, h, "lead", "M4.1B strg-lead")
		contractor := seedM41Person(t, h, "contractor", "M4.1B strg-c")
		stranger := seedM41Person(t, h, "contractor", "M4.1B strg-other")
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1,$2)`, lead, contractor)
		// stranger has NO relationship with this lead.

		var postID uuid.UUID
		if err := h.Migration.QueryRow(ctx,
			`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, 'private') RETURNING id`,
			lead, contractor,
		).Scan(&postID); err != nil {
			t.Fatalf("seed: %v", err)
		}

		h.AsActor(t, testharness.ActorContext{
			ActorID: stranger.String(), Purpose: "team_view",
			RequestID: "req-strg-sel",
		}, func(ctx context.Context, tx pgx.Tx) {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM team_kudos_posts WHERE id=$1`, postID).Scan(&n); err != nil {
				t.Fatalf("count: %v", err)
			}
			if n != 0 {
				t.Errorf("stranger SELECT: got %d rows, want 0 (uniform deny)", n)
			}
		})
	})

	t.Run("past contractor (ended_at IS NOT NULL) cannot SELECT", func(t *testing.T) {
		lead := seedM41Person(t, h, "lead", "M4.1B past-lead")
		contractor := seedM41Person(t, h, "contractor", "M4.1B past-c")
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id, started_at, ended_at)
			VALUES ($1,$2, NOW() - INTERVAL '12 months', NOW() - INTERVAL '1 month')`,
			lead, contractor)

		var postID uuid.UUID
		if err := h.Migration.QueryRow(ctx,
			`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, 'old') RETURNING id`,
			lead, contractor,
		).Scan(&postID); err != nil {
			t.Fatalf("seed: %v", err)
		}

		h.AsActor(t, testharness.ActorContext{
			ActorID: contractor.String(), Purpose: "team_view",
			RequestID: "req-past-sel",
		}, func(ctx context.Context, tx pgx.Tx) {
			var n int
			tx.QueryRow(ctx, `SELECT count(*) FROM team_kudos_posts WHERE id=$1`, postID).Scan(&n)
			if n != 0 {
				t.Errorf("past contractor SELECT: got %d rows, want 0 (relationship ended)", n)
			}
		})
	})

	t.Run("INSERT requires author_id = actor_id", func(t *testing.T) {
		lead := seedM41Person(t, h, "lead", "M4.1B ins-author-lead")
		contractor := seedM41Person(t, h, "contractor", "M4.1B ins-author-c")
		other := seedM41Person(t, h, "contractor", "M4.1B ins-author-other")
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1,$2)`, lead, contractor)
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1,$2)`, lead, other)

		// Contractor tries to forge author_id = other's id.
		h.AsActor(t, testharness.ActorContext{
			ActorID: contractor.String(), Purpose: "team_kudos_write",
			RequestID: "req-forge",
		}, func(ctx context.Context, tx pgx.Tx) {
			_, err := tx.Exec(ctx,
				`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, 'forged')`,
				lead, other)
			if err == nil {
				t.Error("INSERT with forged author_id should be refused by RLS WITH CHECK")
			} else if !isRLSDenialM41(err) {
				t.Errorf("forged author_id: got %v, want RLS denial", err)
			}
		})

		// Contractor with author_id = self succeeds.
		h.AsActor(t, testharness.ActorContext{
			ActorID: contractor.String(), Purpose: "team_kudos_write",
			RequestID: "req-self-author",
		}, func(ctx context.Context, tx pgx.Tx) {
			if _, err := tx.Exec(ctx,
				`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, 'ok')`,
				lead, contractor); err != nil {
				t.Errorf("self-author INSERT: %v", err)
			}
		})
	})

	t.Run("cross-team INSERT denied", func(t *testing.T) {
		leadA := seedM41Person(t, h, "lead", "M4.1B xt-leadA")
		leadB := seedM41Person(t, h, "lead", "M4.1B xt-leadB")
		contractorA := seedM41Person(t, h, "contractor", "M4.1B xt-cA")
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1,$2)`, leadA, contractorA)
		// contractorA is on team A; tries to post to team B.

		h.AsActor(t, testharness.ActorContext{
			ActorID: contractorA.String(), Purpose: "team_kudos_write",
			RequestID: "req-cross-team",
		}, func(ctx context.Context, tx pgx.Tx) {
			_, err := tx.Exec(ctx,
				`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, 'xt')`,
				leadB, contractorA)
			if err == nil {
				t.Error("cross-team INSERT should be refused by RLS WITH CHECK")
			} else if !isRLSDenialM41(err) {
				t.Errorf("cross-team INSERT: got %v, want RLS denial", err)
			}
		})
	})

	t.Run("UPDATE — author tombstones own row succeeds", func(t *testing.T) {
		lead := seedM41Person(t, h, "lead", "M4.1B upd-self-lead")
		contractor := seedM41Person(t, h, "contractor", "M4.1B upd-self-c")
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1,$2)`, lead, contractor)

		var postID uuid.UUID
		if err := h.Migration.QueryRow(ctx,
			`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, 'mine') RETURNING id`,
			lead, contractor,
		).Scan(&postID); err != nil {
			t.Fatalf("seed: %v", err)
		}

		h.AsActor(t, testharness.ActorContext{
			ActorID: contractor.String(), Purpose: "team_kudos_write",
			RequestID: "req-self-tomb",
		}, func(ctx context.Context, tx pgx.Tx) {
			tag, err := tx.Exec(ctx, `
				UPDATE team_kudos_posts
				   SET redacted_at=NOW(), redacted_by=$2, redacted_reason='author_deleted'
				 WHERE id=$1`, postID, contractor)
			if err != nil {
				t.Errorf("author tombstone UPDATE: %v", err)
			}
			if tag.RowsAffected() != 1 {
				t.Errorf("author tombstone: %d rows affected, want 1", tag.RowsAffected())
			}
		})
	})

	t.Run("UPDATE — lead tombstones any team post succeeds", func(t *testing.T) {
		lead := seedM41Person(t, h, "lead", "M4.1B upd-lead-lead")
		contractor := seedM41Person(t, h, "contractor", "M4.1B upd-lead-c")
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1,$2)`, lead, contractor)

		var postID uuid.UUID
		if err := h.Migration.QueryRow(ctx,
			`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, 'theirs') RETURNING id`,
			lead, contractor,
		).Scan(&postID); err != nil {
			t.Fatalf("seed: %v", err)
		}

		h.AsActor(t, testharness.ActorContext{
			ActorID: lead.String(), Purpose: "team_kudos_write",
			RequestID: "req-lead-tomb",
		}, func(ctx context.Context, tx pgx.Tx) {
			tag, err := tx.Exec(ctx, `
				UPDATE team_kudos_posts
				   SET redacted_at=NOW(), redacted_by=$2, redacted_reason='lead_moderated'
				 WHERE id=$1`, postID, lead)
			if err != nil {
				t.Errorf("lead moderation tombstone: %v", err)
			}
			if tag.RowsAffected() != 1 {
				t.Errorf("lead moderation: %d rows affected, want 1", tag.RowsAffected())
			}
		})
	})

	t.Run("UPDATE — other contractor cannot tombstone teammate's post", func(t *testing.T) {
		lead := seedM41Person(t, h, "lead", "M4.1B upd-other-lead")
		author := seedM41Person(t, h, "contractor", "M4.1B upd-other-author")
		other := seedM41Person(t, h, "contractor", "M4.1B upd-other-other")
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1,$2)`, lead, author)
		mustExecMig41(t, h, `INSERT INTO relationships (lead_id, contractor_id) VALUES ($1,$2)`, lead, other)

		var postID uuid.UUID
		if err := h.Migration.QueryRow(ctx,
			`INSERT INTO team_kudos_posts (team_id, author_id, body) VALUES ($1, $2, 'theirs') RETURNING id`,
			lead, author,
		).Scan(&postID); err != nil {
			t.Fatalf("seed: %v", err)
		}

		h.AsActor(t, testharness.ActorContext{
			ActorID: other.String(), Purpose: "team_kudos_write",
			RequestID: "req-other-tomb",
		}, func(ctx context.Context, tx pgx.Tx) {
			tag, err := tx.Exec(ctx, `
				UPDATE team_kudos_posts
				   SET redacted_at=NOW(), redacted_by=$2, redacted_reason='other_tried'
				 WHERE id=$1`, postID, other)
			if err != nil {
				t.Fatalf("UPDATE exec: %v", err)
			}
			if tag.RowsAffected() != 0 {
				t.Errorf("other contractor tombstone: %d rows affected, want 0 (RLS filters)",
					tag.RowsAffected())
			}
		})
	})
}

// ---- helpers ----

func seedM41Person(t *testing.T, h *testharness.Harness, role, displayName string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	uniq := displayName + "-" + uuid.New().String()[:8]
	err := h.Migration.QueryRow(context.Background(), `
		INSERT INTO people (role, display_name, identity_source, external_identity, auth_active)
		VALUES ($1, $2, 'magic_link', $3, true) RETURNING id`,
		role, displayName, uniq,
	).Scan(&id)
	if err != nil {
		t.Fatalf("seed person %q: %v", displayName, err)
	}
	return id
}

func mustExecMig41(t *testing.T, h *testharness.Harness, sql string, args ...any) {
	t.Helper()
	if _, err := h.Migration.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("mig exec: %v\n  sql=%q", err, sql)
	}
}

func cleanupM41Fixtures(h *testharness.Harness) {
	ctx := context.Background()
	_, _ = h.Migration.Exec(ctx, `
		DELETE FROM team_kudos_posts
		 WHERE team_id IN (SELECT id FROM people WHERE display_name LIKE 'M4.1B %')
		    OR author_id IN (SELECT id FROM people WHERE display_name LIKE 'M4.1B %')`)
	_, _ = h.Migration.Exec(ctx, `
		DELETE FROM person_profile_history
		 WHERE person_id IN (SELECT id FROM people WHERE display_name LIKE 'M4.1B %')`)
	_, _ = h.Migration.Exec(ctx, `
		DELETE FROM person_profiles
		 WHERE person_id IN (SELECT id FROM people WHERE display_name LIKE 'M4.1B %')`)
	_, _ = h.Migration.Exec(ctx, `
		DELETE FROM relationships r
		 USING people p
		 WHERE (r.lead_id = p.id OR r.contractor_id = p.id)
		   AND p.display_name LIKE 'M4.1B %'`)
	_, _ = h.Migration.Exec(ctx, `
		DELETE FROM people WHERE display_name LIKE 'M4.1B %'`)
}

func isRLSDenialM41(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "row-level security policy") ||
		strings.Contains(msg, "permission denied")
}

func isCheckViolationM41(err error) bool {
	if err == nil {
		return false
	}
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return pgErr.SQLState() == "23514"
	}
	return strings.Contains(err.Error(), "check constraint") ||
		strings.Contains(err.Error(), "check_violation")
}
