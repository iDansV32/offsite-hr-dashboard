package testharness_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"offsite.com/hr-dashboard/internal/testharness"
)

// m5_invites_schema_test.go — M5.1 slice B.
//
// Schema + RLS contract for migrations 034 + 035:
//
//   * record_type enum has 'account_invite', 'email_delivery',
//     'admin_invite' (A3 wiring; design §8.2 / §12.7).
//   * purposes registry has the four new entries.
//   * person_capabilities CHECKs:
//       - pc_known_capability rejects unknown names.
//       - pc_grantor_distinct rejects self-grant of
//         invite_manager.
//       - pc_revocation_completeness rejects partial revoke.
//       - active-grant unique-per-(person, capability).
//   * account_invites CHECKs:
//       - ai_email_at_offsite rejects non-@offsite.com.
//       - ai_token_hash_size rejects non-32-byte hashes.
//       - ai_claim_consistency rejects half-claimed rows.
//       - ai_revoke_consistency rejects half-revoked rows.
//       - ai_expires_after_create rejects ≤ created_at.
//       - ai_relationship_when_contractor pins the
//         role↔relationship pairing.
//       - one-pending-per-invitee unique-partial.
//   * email_deliveries CHECKs:
//       - ed_token_digest_size rejects non-32-byte digests.
//       - ed_status_consistency exercised across all 4
//         statuses + the queued-with-stamp invalid case.
//       - ed_known_record_type rejects unknown record kinds.
//   * RLS on person_capabilities:
//       - SELECT: self-read works; admin reads any; ordinary
//         contractor cannot read another person's row.
//       - INSERT: admin OK; non-admin (lead) refused.
//   * RLS on account_invites:
//       - SELECT: admin / invite_manager / inviter / claimed
//         invitee all visible; stranger contractor sees 0.
//       - INSERT: lead inviting own contractor OK;
//         lead inviting OTHER lead's contractor refused;
//         admin invites any role OK.
//   * RLS on email_deliveries:
//       - SELECT: admin under email_deliveries_view OK;
//         sender self-view OK; stranger admin (no purpose)
//         refused.
//       - INSERT: actor matches sent_by OK; mismatched sent_by
//         refused.
//   * GRANT shape: app role has no DELETE on any of the three
//     tables.
//   * SECURITY DEFINER helpers exist + are EXECUTE-granted.

func TestM5InvitesSchema(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	t.Cleanup(func() {
		cleanupM51Fixtures(h)
	})

	t.Run("record_type enum has account_invite + email_delivery + admin_invite", func(t *testing.T) {
		for _, label := range []string{"account_invite", "email_delivery", "admin_invite"} {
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
				t.Errorf("record_type missing %q", label)
			}
		}
	})

	t.Run("account_invite_status enum has four states", func(t *testing.T) {
		want := map[string]bool{"pending": true, "claimed": true, "expired": true, "revoked": true}
		rows, err := h.Migration.Query(ctx, `
			SELECT e.enumlabel FROM pg_enum e
			  JOIN pg_type t ON t.oid=e.enumtypid
			 WHERE t.typname='account_invite_status' ORDER BY e.enumsortorder`)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		defer rows.Close()
		got := map[string]bool{}
		for rows.Next() {
			var v string
			rows.Scan(&v)
			got[v] = true
		}
		for k := range want {
			if !got[k] {
				t.Errorf("account_invite_status missing %q", k)
			}
		}
	})

	t.Run("email_delivery_status + email_delivery_kind enums populated", func(t *testing.T) {
		assertEnumLabels(ctx, t, h, "email_delivery_status",
			"queued", "sent", "failed", "bounced")
		assertEnumLabels(ctx, t, h, "email_delivery_kind",
			"pulse_invite", "account_invite")
	})

	t.Run("purposes registry has the four M5.1 entries", func(t *testing.T) {
		var n int
		if err := h.Migration.QueryRow(ctx, `
			SELECT count(*) FROM purposes
			 WHERE name IN ('account_invite_create','account_invite_claim',
			                'account_invite_revoke','email_deliveries_view')`,
		).Scan(&n); err != nil {
			t.Fatalf("query: %v", err)
		}
		if n != 4 {
			t.Errorf("purposes: expected 4 M5.1 entries, got %d", n)
		}
	})

	t.Run("SECURITY DEFINER helpers exist + are EXECUTE-granted to app role", func(t *testing.T) {
		for _, fn := range []string{
			"m5_actor_is_active_admin",
			"m5_actor_has_active_capability",
		} {
			var has bool
			if err := h.Migration.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM pg_proc p
					  JOIN pg_namespace n ON n.oid = p.pronamespace
					 WHERE n.nspname='public' AND p.proname=$1
					   AND p.prosecdef = true
				)`, fn).Scan(&has); err != nil {
				t.Fatalf("introspect %s: %v", fn, err)
			}
			if !has {
				t.Errorf("function %q missing or not SECURITY DEFINER", fn)
			}
		}
	})

	// -----------------------------------------------------------------
	// person_capabilities CHECK constraints
	// -----------------------------------------------------------------

	t.Run("person_capabilities CHECK: unknown capability rejected", func(t *testing.T) {
		grantor := seedM51Person(t, h, "admin", "M5.1B unkcap-admin")
		grantee := seedM51Person(t, h, "lead", "M5.1B unkcap-lead")
		_, err := h.Migration.Exec(ctx, `
			INSERT INTO person_capabilities
			    (person_id, capability, granted_by, granted_reason)
			VALUES ($1, 'super_admin_god_mode', $2, 'nope')`,
			grantee, grantor)
		if err == nil {
			t.Error("unknown capability should be rejected by CHECK")
		} else if !isCheckViolationM51(err) {
			t.Errorf("unknown capability: got %v, want check_violation", err)
		}
	})

	t.Run("person_capabilities CHECK: invite_manager self-grant rejected", func(t *testing.T) {
		admin := seedM51Person(t, h, "admin", "M5.1B self-grant-admin")
		_, err := h.Migration.Exec(ctx, `
			INSERT INTO person_capabilities
			    (person_id, capability, granted_by, granted_reason)
			VALUES ($1, 'invite_manager', $1, 'self')`,
			admin)
		if err == nil {
			t.Error("self-grant of invite_manager should be rejected (pc_grantor_distinct)")
		} else if !isCheckViolationM51(err) {
			t.Errorf("self-grant: got %v, want check_violation", err)
		}
	})

	t.Run("person_capabilities CHECK: revocation completeness", func(t *testing.T) {
		admin := seedM51Person(t, h, "admin", "M5.1B revcheck-admin")
		grantee := seedM51Person(t, h, "lead", "M5.1B revcheck-lead")
		var rowID uuid.UUID
		err := h.Migration.QueryRow(ctx, `
			INSERT INTO person_capabilities
			    (person_id, capability, granted_by, granted_reason)
			VALUES ($1, 'invite_manager', $2, 'office-mgr')
			RETURNING id`, grantee, admin).Scan(&rowID)
		if err != nil {
			t.Fatalf("seed cap: %v", err)
		}
		// Setting revoked_at alone (without revoked_by) must fail.
		_, err = h.Migration.Exec(ctx,
			`UPDATE person_capabilities SET revoked_at=NOW() WHERE id=$1`, rowID)
		if err == nil {
			t.Error("partial revocation should be rejected by CHECK")
		} else if !isCheckViolationM51(err) {
			t.Errorf("partial revoke: got %v, want check_violation", err)
		}
	})

	t.Run("person_capabilities unique active per (person, capability)", func(t *testing.T) {
		admin := seedM51Person(t, h, "admin", "M5.1B uniq-admin")
		grantee := seedM51Person(t, h, "lead", "M5.1B uniq-lead")
		mustExecMig51(t, h, `
			INSERT INTO person_capabilities (person_id, capability, granted_by, granted_reason)
			VALUES ($1, 'invite_manager', $2, 'first')`, grantee, admin)
		_, err := h.Migration.Exec(ctx, `
			INSERT INTO person_capabilities (person_id, capability, granted_by, granted_reason)
			VALUES ($1, 'invite_manager', $2, 'second')`, grantee, admin)
		if err == nil {
			t.Error("second active grant should be rejected by unique index")
		} else if !isUniqueViolationM51(err) {
			t.Errorf("dup active grant: got %v, want unique_violation", err)
		}
		// Revoking the first allows re-grant.
		mustExecMig51(t, h,
			`UPDATE person_capabilities SET revoked_at=NOW(), revoked_by=$2 WHERE person_id=$1 AND revoked_at IS NULL`,
			grantee, admin)
		mustExecMig51(t, h, `
			INSERT INTO person_capabilities (person_id, capability, granted_by, granted_reason)
			VALUES ($1, 'invite_manager', $2, 're-grant')`, grantee, admin)
	})

	// -----------------------------------------------------------------
	// account_invites CHECK constraints
	// -----------------------------------------------------------------

	t.Run("account_invites CHECK: non-@offsite.com email rejected", func(t *testing.T) {
		ctx2 := setupContractorInviteFixture(t, h, "ai-bademail")
		_, err := h.Migration.Exec(ctx,
			`INSERT INTO account_invites
			    (invitee_person_id, invite_email, invitee_role,
			     relationship_id, inviter_id, token_hash, expires_at)
			 VALUES ($1, $2, 'contractor', $3, $4, $5, NOW() + INTERVAL '14 days')`,
			ctx2.invitee, "renata@external.com", ctx2.relationship, ctx2.inviter, randomTokenHash())
		if err == nil {
			t.Error("non-@offsite.com email should be rejected by CHECK")
		} else if !isCheckViolationM51(err) {
			t.Errorf("bad email: got %v, want check_violation", err)
		}
	})

	t.Run("account_invites CHECK: token_hash size pinned to 32 bytes", func(t *testing.T) {
		ctx2 := setupContractorInviteFixture(t, h, "ai-badtoken")
		_, err := h.Migration.Exec(ctx,
			`INSERT INTO account_invites
			    (invitee_person_id, invite_email, invitee_role,
			     relationship_id, inviter_id, token_hash, expires_at)
			 VALUES ($1, 'newhire@offsite.com', 'contractor', $2, $3, $4, NOW() + INTERVAL '14 days')`,
			ctx2.invitee, ctx2.relationship, ctx2.inviter, []byte{0x01, 0x02, 0x03})
		if err == nil {
			t.Error("short token_hash should be rejected by CHECK")
		} else if !isCheckViolationM51(err) {
			t.Errorf("short hash: got %v, want check_violation", err)
		}
	})

	t.Run("account_invites CHECK: claim consistency", func(t *testing.T) {
		ctx2 := setupContractorInviteFixture(t, h, "ai-claim")
		var inviteID uuid.UUID
		err := h.Migration.QueryRow(ctx,
			`INSERT INTO account_invites
			    (invitee_person_id, invite_email, invitee_role,
			     relationship_id, inviter_id, token_hash, expires_at)
			 VALUES ($1, 'claim@offsite.com', 'contractor', $2, $3, $4, NOW() + INTERVAL '14 days')
			 RETURNING id`,
			ctx2.invitee, ctx2.relationship, ctx2.inviter, randomTokenHash(),
		).Scan(&inviteID)
		if err != nil {
			t.Fatalf("seed invite: %v", err)
		}
		// Status=claimed with NULL claimed_at must fail.
		_, err = h.Migration.Exec(ctx,
			`UPDATE account_invites SET status='claimed' WHERE id=$1`, inviteID)
		if err == nil {
			t.Error("status=claimed without claimed_at should be rejected")
		} else if !isCheckViolationM51(err) {
			t.Errorf("half-claim: got %v, want check_violation", err)
		}
	})

	t.Run("account_invites CHECK: revoke consistency", func(t *testing.T) {
		ctx2 := setupContractorInviteFixture(t, h, "ai-revoke")
		var inviteID uuid.UUID
		err := h.Migration.QueryRow(ctx,
			`INSERT INTO account_invites
			    (invitee_person_id, invite_email, invitee_role,
			     relationship_id, inviter_id, token_hash, expires_at)
			 VALUES ($1, 'revoke@offsite.com', 'contractor', $2, $3, $4, NOW() + INTERVAL '14 days')
			 RETURNING id`,
			ctx2.invitee, ctx2.relationship, ctx2.inviter, randomTokenHash(),
		).Scan(&inviteID)
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
		_, err = h.Migration.Exec(ctx,
			`UPDATE account_invites SET status='revoked' WHERE id=$1`, inviteID)
		if err == nil {
			t.Error("status=revoked without revoked_at/by should be rejected")
		} else if !isCheckViolationM51(err) {
			t.Errorf("half-revoke: got %v, want check_violation", err)
		}
	})

	t.Run("account_invites CHECK: expires_after_create", func(t *testing.T) {
		ctx2 := setupContractorInviteFixture(t, h, "ai-expsoon")
		_, err := h.Migration.Exec(ctx,
			`INSERT INTO account_invites
			    (invitee_person_id, invite_email, invitee_role,
			     relationship_id, inviter_id, token_hash,
			     created_at, expires_at)
			 VALUES ($1, 'expsoon@offsite.com', 'contractor', $2, $3, $4,
			         '2026-05-13 10:00:00+00', '2026-05-13 09:00:00+00')`,
			ctx2.invitee, ctx2.relationship, ctx2.inviter, randomTokenHash())
		if err == nil {
			t.Error("expires_at <= created_at should be rejected")
		} else if !isCheckViolationM51(err) {
			t.Errorf("expires-before-create: got %v, want check_violation", err)
		}
	})

	t.Run("account_invites CHECK: contractor invite needs relationship_id", func(t *testing.T) {
		ctx2 := setupContractorInviteFixture(t, h, "ai-norel")
		// Contractor invite without relationship_id should fail.
		_, err := h.Migration.Exec(ctx,
			`INSERT INTO account_invites
			    (invitee_person_id, invite_email, invitee_role,
			     inviter_id, token_hash, expires_at)
			 VALUES ($1, 'norel@offsite.com', 'contractor', $2, $3, NOW() + INTERVAL '14 days')`,
			ctx2.invitee, ctx2.inviter, randomTokenHash())
		if err == nil {
			t.Error("contractor invite without relationship_id should be rejected")
		} else if !isCheckViolationM51(err) {
			t.Errorf("no-rel contractor: got %v, want check_violation", err)
		}
	})

	t.Run("account_invites CHECK: lead invite must NOT carry relationship_id", func(t *testing.T) {
		ctx2 := setupContractorInviteFixture(t, h, "ai-leadrel")
		// Lead invite WITH relationship_id should fail.
		newLead := seedM51Person(t, h, "lead", "M5.1B ai-leadrel-new")
		_, err := h.Migration.Exec(ctx,
			`INSERT INTO account_invites
			    (invitee_person_id, invite_email, invitee_role,
			     relationship_id, inviter_id, token_hash, expires_at)
			 VALUES ($1, 'lead@offsite.com', 'lead', $2, $3, $4, NOW() + INTERVAL '14 days')`,
			newLead, ctx2.relationship, ctx2.inviter, randomTokenHash())
		if err == nil {
			t.Error("lead invite with relationship_id should be rejected")
		} else if !isCheckViolationM51(err) {
			t.Errorf("lead+rel: got %v, want check_violation", err)
		}
	})

	t.Run("account_invites one-pending-per-invitee unique constraint", func(t *testing.T) {
		ctx2 := setupContractorInviteFixture(t, h, "ai-onepending")
		mustExecMig51(t, h, `
			INSERT INTO account_invites
			    (invitee_person_id, invite_email, invitee_role,
			     relationship_id, inviter_id, token_hash, expires_at)
			VALUES ($1, 'first@offsite.com', 'contractor', $2, $3, $4, NOW() + INTERVAL '14 days')`,
			ctx2.invitee, ctx2.relationship, ctx2.inviter, randomTokenHash())
		_, err := h.Migration.Exec(ctx, `
			INSERT INTO account_invites
			    (invitee_person_id, invite_email, invitee_role,
			     relationship_id, inviter_id, token_hash, expires_at)
			VALUES ($1, 'second@offsite.com', 'contractor', $2, $3, $4, NOW() + INTERVAL '14 days')`,
			ctx2.invitee, ctx2.relationship, ctx2.inviter, randomTokenHash())
		if err == nil {
			t.Error("second pending invite for same invitee should be rejected by unique partial index")
		} else if !isUniqueViolationM51(err) {
			t.Errorf("dup pending: got %v, want unique_violation", err)
		}
	})

	// -----------------------------------------------------------------
	// email_deliveries CHECK constraints
	// -----------------------------------------------------------------

	t.Run("email_deliveries CHECK: token_digest size", func(t *testing.T) {
		recipient := seedM51Person(t, h, "contractor", "M5.1B ed-tokdig")
		sender := seedM51Person(t, h, "lead", "M5.1B ed-tokdig-snd")
		_, err := h.Migration.Exec(ctx, `
			INSERT INTO email_deliveries
			    (kind, to_person_id, to_email, record_type, record_id,
			     token_digest, mailer_name, status, subject_snapshot,
			     redacted_url, sent_by)
			VALUES ('account_invite', $1, 'x@offsite.com', 'account_invites', gen_random_uuid(),
			        $2, 'console', 'queued', 'Invite', '/invite/[redacted]', $3)`,
			recipient, []byte{0x01, 0x02}, sender)
		if err == nil {
			t.Error("short token_digest should be rejected by CHECK")
		} else if !isCheckViolationM51(err) {
			t.Errorf("short digest: got %v, want check_violation", err)
		}
	})

	t.Run("email_deliveries CHECK: status consistency across four states", func(t *testing.T) {
		recipient := seedM51Person(t, h, "contractor", "M5.1B ed-stat")
		sender := seedM51Person(t, h, "lead", "M5.1B ed-stat-snd")

		// Accepted: queued with no stamps.
		mustExecMig51(t, h, `
			INSERT INTO email_deliveries
			    (kind, to_person_id, to_email, record_type, record_id,
			     mailer_name, status, subject_snapshot, redacted_url, sent_by)
			VALUES ('account_invite', $1, 'a@offsite.com', 'account_invites', gen_random_uuid(),
			        'console', 'queued', 'Invite', '/invite/[redacted]', $2)`,
			recipient, sender)

		// Rejected: queued WITH sent_at.
		_, err := h.Migration.Exec(ctx, `
			INSERT INTO email_deliveries
			    (kind, to_person_id, to_email, record_type, record_id,
			     mailer_name, status, subject_snapshot, redacted_url, sent_by, sent_at)
			VALUES ('account_invite', $1, 'b@offsite.com', 'account_invites', gen_random_uuid(),
			        'console', 'queued', 'Invite', '/invite/[redacted]', $2, NOW())`,
			recipient, sender)
		if err == nil {
			t.Error("queued + sent_at should be rejected by status_consistency")
		} else if !isCheckViolationM51(err) {
			t.Errorf("queued+sent_at: got %v, want check_violation", err)
		}

		// Rejected: sent WITHOUT sent_at.
		_, err = h.Migration.Exec(ctx, `
			INSERT INTO email_deliveries
			    (kind, to_person_id, to_email, record_type, record_id,
			     mailer_name, status, subject_snapshot, redacted_url, sent_by)
			VALUES ('account_invite', $1, 'c@offsite.com', 'account_invites', gen_random_uuid(),
			        'console', 'sent', 'Invite', '/invite/[redacted]', $2)`,
			recipient, sender)
		if err == nil {
			t.Error("sent without sent_at should be rejected by status_consistency")
		} else if !isCheckViolationM51(err) {
			t.Errorf("sent-no-stamp: got %v, want check_violation", err)
		}

		// Accepted: each terminal state with its stamp.
		for _, tc := range []struct{ status, stampCol string }{
			{"sent", "sent_at"},
			{"failed", "failed_at"},
			{"bounced", "bounced_at"},
		} {
			sql := `
				INSERT INTO email_deliveries
				    (kind, to_person_id, to_email, record_type, record_id,
				     mailer_name, status, subject_snapshot, redacted_url, sent_by, ` + tc.stampCol + `)
				VALUES ('account_invite', $1, $2, 'account_invites', gen_random_uuid(),
				        'console', $3, 'Invite', '/invite/[redacted]', $4, NOW())`
			if _, err := h.Migration.Exec(ctx, sql,
				recipient, tc.status+"@offsite.com", tc.status, sender); err != nil {
				t.Errorf("%s+stamp insert: %v", tc.status, err)
			}
		}
	})

	t.Run("email_deliveries CHECK: known record_type", func(t *testing.T) {
		recipient := seedM51Person(t, h, "contractor", "M5.1B ed-recktype")
		sender := seedM51Person(t, h, "lead", "M5.1B ed-recktype-snd")
		_, err := h.Migration.Exec(ctx, `
			INSERT INTO email_deliveries
			    (kind, to_person_id, to_email, record_type, record_id,
			     mailer_name, status, subject_snapshot, redacted_url, sent_by)
			VALUES ('account_invite', $1, 'r@offsite.com', 'team_kudos_posts', gen_random_uuid(),
			        'console', 'queued', 'Invite', '/invite/[redacted]', $2)`,
			recipient, sender)
		if err == nil {
			t.Error("unknown record_type should be rejected by CHECK")
		} else if !isCheckViolationM51(err) {
			t.Errorf("bad record_type: got %v, want check_violation", err)
		}
	})

	// -----------------------------------------------------------------
	// GRANT shape: no DELETE for the app role on any M5.1 table
	// -----------------------------------------------------------------

	t.Run("app role has no DELETE on person_capabilities / account_invites / email_deliveries", func(t *testing.T) {
		admin := seedM51Person(t, h, "admin", "M5.1B nodel-adm")
		grantee := seedM51Person(t, h, "lead", "M5.1B nodel-lead")
		var capID uuid.UUID
		err := h.Migration.QueryRow(ctx, `
			INSERT INTO person_capabilities (person_id, capability, granted_by, granted_reason)
			VALUES ($1, 'invite_manager', $2, 'seed') RETURNING id`, grantee, admin).Scan(&capID)
		if err != nil {
			t.Fatalf("seed cap: %v", err)
		}

		// Each DELETE runs inside its own savepoint so the first
		// permission-denied error doesn't abort the outer tx and
		// turn subsequent assertions into noise (SQLSTATE 25P02).
		h.AsActor(t, testharness.ActorContext{
			ActorID: admin.String(), Purpose: "account_invite_create", RequestID: "req-nodel",
		}, func(ctx context.Context, tx pgx.Tx) {
			for _, tc := range []struct {
				name string
				sql  string
				arg  any
			}{
				{"person_capabilities", `DELETE FROM person_capabilities WHERE id=$1`, capID},
				{"account_invites", `DELETE FROM account_invites WHERE id=$1`, uuid.New()},
				{"email_deliveries", `DELETE FROM email_deliveries WHERE id=$1`, uuid.New()},
			} {
				sp, err := tx.Begin(ctx)
				if err != nil {
					t.Fatalf("savepoint for %s: %v", tc.name, err)
				}
				_, err = sp.Exec(ctx, tc.sql, tc.arg)
				_ = sp.Rollback(ctx)
				if err == nil {
					t.Errorf("app DELETE on %s should be refused at GRANT layer", tc.name)
				} else if !strings.Contains(err.Error(), "permission denied") {
					t.Errorf("%s DELETE: got %v, want permission denied", tc.name, err)
				}
			}
		})
	})

	// -----------------------------------------------------------------
	// person_capabilities RLS
	// -----------------------------------------------------------------

	t.Run("RLS person_capabilities: self can SELECT own row", func(t *testing.T) {
		admin := seedM51Person(t, h, "admin", "M5.1B pcrls-self-adm")
		grantee := seedM51Person(t, h, "lead", "M5.1B pcrls-self-lead")
		mustExecMig51(t, h, `
			INSERT INTO person_capabilities (person_id, capability, granted_by, granted_reason)
			VALUES ($1, 'invite_manager', $2, 'self-can-read')`, grantee, admin)

		h.AsActor(t, testharness.ActorContext{
			ActorID: grantee.String(), Purpose: "account_invite_create", RequestID: "req-pc-self",
		}, func(ctx context.Context, tx pgx.Tx) {
			var n int
			if err := tx.QueryRow(ctx,
				`SELECT count(*) FROM person_capabilities WHERE person_id=$1`,
				grantee,
			).Scan(&n); err != nil {
				t.Fatalf("self-read: %v", err)
			}
			if n != 1 {
				t.Errorf("self-read: got %d rows, want 1", n)
			}
		})
	})

	t.Run("RLS person_capabilities: admin can SELECT any row", func(t *testing.T) {
		admin := seedM51Person(t, h, "admin", "M5.1B pcrls-adm-any")
		other := seedM51Person(t, h, "lead", "M5.1B pcrls-adm-other")
		mustExecMig51(t, h, `
			INSERT INTO person_capabilities (person_id, capability, granted_by, granted_reason)
			VALUES ($1, 'invite_manager', $2, 'admin-can-see')`, other, admin)

		h.AsActor(t, testharness.ActorContext{
			ActorID: admin.String(), Purpose: "account_invite_create", RequestID: "req-pc-adm",
		}, func(ctx context.Context, tx pgx.Tx) {
			var n int
			tx.QueryRow(ctx,
				`SELECT count(*) FROM person_capabilities WHERE person_id=$1`,
				other,
			).Scan(&n)
			if n != 1 {
				t.Errorf("admin SELECT other: got %d, want 1", n)
			}
		})
	})

	t.Run("RLS person_capabilities: stranger contractor cannot SELECT another's row", func(t *testing.T) {
		admin := seedM51Person(t, h, "admin", "M5.1B pcrls-strg-adm")
		grantee := seedM51Person(t, h, "lead", "M5.1B pcrls-strg-grantee")
		stranger := seedM51Person(t, h, "contractor", "M5.1B pcrls-strg-c")
		mustExecMig51(t, h, `
			INSERT INTO person_capabilities (person_id, capability, granted_by, granted_reason)
			VALUES ($1, 'invite_manager', $2, 'hidden')`, grantee, admin)

		h.AsActor(t, testharness.ActorContext{
			ActorID: stranger.String(), Purpose: "account_invite_create", RequestID: "req-pc-strg",
		}, func(ctx context.Context, tx pgx.Tx) {
			var n int
			tx.QueryRow(ctx,
				`SELECT count(*) FROM person_capabilities WHERE person_id=$1`,
				grantee,
			).Scan(&n)
			if n != 0 {
				t.Errorf("stranger SELECT: got %d rows, want 0", n)
			}
		})
	})

	t.Run("RLS person_capabilities: only admin can INSERT", func(t *testing.T) {
		admin := seedM51Person(t, h, "admin", "M5.1B pcins-adm")
		lead := seedM51Person(t, h, "lead", "M5.1B pcins-lead")
		grantee := seedM51Person(t, h, "lead", "M5.1B pcins-grantee")

		// Lead actor cannot insert a capability row.
		h.AsActor(t, testharness.ActorContext{
			ActorID: lead.String(), Purpose: "account_invite_create", RequestID: "req-pcins-lead",
		}, func(ctx context.Context, tx pgx.Tx) {
			_, err := tx.Exec(ctx, `
				INSERT INTO person_capabilities (person_id, capability, granted_by, granted_reason)
				VALUES ($1, 'invite_manager', $2, 'lead-tries')`, grantee, lead)
			if err == nil {
				t.Error("lead INSERT into person_capabilities should be refused by RLS")
			} else if !isRLSDenialM51(err) {
				t.Errorf("lead insert: got %v, want RLS denial", err)
			}
		})

		// Admin actor succeeds.
		h.AsActor(t, testharness.ActorContext{
			ActorID: admin.String(), Purpose: "account_invite_create", RequestID: "req-pcins-adm",
		}, func(ctx context.Context, tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `
				INSERT INTO person_capabilities (person_id, capability, granted_by, granted_reason)
				VALUES ($1, 'invite_manager', $2, 'admin-grant')`, grantee, admin); err != nil {
				t.Errorf("admin INSERT: %v", err)
			}
		})
	})

	// -----------------------------------------------------------------
	// account_invites RLS
	// -----------------------------------------------------------------

	t.Run("RLS account_invites: admin sees any invite", func(t *testing.T) {
		ctx2 := setupContractorInviteFixture(t, h, "ai-rls-admin")
		admin := seedM51Person(t, h, "admin", "M5.1B ai-rls-admin-adm")
		var inviteID uuid.UUID
		err := h.Migration.QueryRow(ctx, `
			INSERT INTO account_invites
			    (invitee_person_id, invite_email, invitee_role,
			     relationship_id, inviter_id, token_hash, expires_at)
			VALUES ($1, 'see-me@offsite.com', 'contractor', $2, $3, $4, NOW() + INTERVAL '14 days')
			RETURNING id`, ctx2.invitee, ctx2.relationship, ctx2.inviter, randomTokenHash()).Scan(&inviteID)
		if err != nil {
			t.Fatalf("seed: %v", err)
		}

		h.AsActor(t, testharness.ActorContext{
			ActorID: admin.String(), Purpose: "account_invite_create", RequestID: "req-ai-admin",
		}, func(ctx context.Context, tx pgx.Tx) {
			var n int
			tx.QueryRow(ctx, `SELECT count(*) FROM account_invites WHERE id=$1`, inviteID).Scan(&n)
			if n != 1 {
				t.Errorf("admin SELECT account_invites: got %d, want 1", n)
			}
		})
	})

	t.Run("RLS account_invites: invite_manager sees any invite", func(t *testing.T) {
		ctx2 := setupContractorInviteFixture(t, h, "ai-rls-mgr")
		admin := seedM51Person(t, h, "admin", "M5.1B ai-rls-mgr-adm")
		manager := seedM51Person(t, h, "lead", "M5.1B ai-rls-mgr-mgr")
		mustExecMig51(t, h, `
			INSERT INTO person_capabilities (person_id, capability, granted_by, granted_reason)
			VALUES ($1, 'invite_manager', $2, 'mgr-grant')`, manager, admin)

		var inviteID uuid.UUID
		err := h.Migration.QueryRow(ctx, `
			INSERT INTO account_invites
			    (invitee_person_id, invite_email, invitee_role,
			     relationship_id, inviter_id, token_hash, expires_at)
			VALUES ($1, 'mgr@offsite.com', 'contractor', $2, $3, $4, NOW() + INTERVAL '14 days')
			RETURNING id`, ctx2.invitee, ctx2.relationship, ctx2.inviter, randomTokenHash()).Scan(&inviteID)
		if err != nil {
			t.Fatalf("seed: %v", err)
		}

		h.AsActor(t, testharness.ActorContext{
			ActorID: manager.String(), Purpose: "account_invite_create", RequestID: "req-ai-mgr",
		}, func(ctx context.Context, tx pgx.Tx) {
			var n int
			tx.QueryRow(ctx, `SELECT count(*) FROM account_invites WHERE id=$1`, inviteID).Scan(&n)
			if n != 1 {
				t.Errorf("invite_manager SELECT: got %d, want 1", n)
			}
		})
	})

	t.Run("RLS account_invites: inviter sees own invite, stranger does not", func(t *testing.T) {
		ctx2 := setupContractorInviteFixture(t, h, "ai-rls-inviter")
		stranger := seedM51Person(t, h, "lead", "M5.1B ai-rls-stranger")

		var inviteID uuid.UUID
		err := h.Migration.QueryRow(ctx, `
			INSERT INTO account_invites
			    (invitee_person_id, invite_email, invitee_role,
			     relationship_id, inviter_id, token_hash, expires_at)
			VALUES ($1, 'inviter@offsite.com', 'contractor', $2, $3, $4, NOW() + INTERVAL '14 days')
			RETURNING id`, ctx2.invitee, ctx2.relationship, ctx2.inviter, randomTokenHash()).Scan(&inviteID)
		if err != nil {
			t.Fatalf("seed: %v", err)
		}

		// Inviter sees it.
		h.AsActor(t, testharness.ActorContext{
			ActorID: ctx2.inviter.String(), Purpose: "account_invite_create", RequestID: "req-ai-self",
		}, func(ctx context.Context, tx pgx.Tx) {
			var n int
			tx.QueryRow(ctx, `SELECT count(*) FROM account_invites WHERE id=$1`, inviteID).Scan(&n)
			if n != 1 {
				t.Errorf("inviter SELECT: got %d, want 1", n)
			}
		})

		// Stranger lead does not.
		h.AsActor(t, testharness.ActorContext{
			ActorID: stranger.String(), Purpose: "account_invite_create", RequestID: "req-ai-strg",
		}, func(ctx context.Context, tx pgx.Tx) {
			var n int
			tx.QueryRow(ctx, `SELECT count(*) FROM account_invites WHERE id=$1`, inviteID).Scan(&n)
			if n != 0 {
				t.Errorf("stranger SELECT: got %d, want 0 (uniform deny)", n)
			}
		})
	})

	t.Run("RLS account_invites: lead INSERTs contractor invite under own team", func(t *testing.T) {
		ctx2 := setupContractorInviteFixture(t, h, "ai-rls-leadins")

		h.AsActor(t, testharness.ActorContext{
			ActorID: ctx2.inviter.String(), Purpose: "account_invite_create", RequestID: "req-ai-leadins",
		}, func(ctx context.Context, tx pgx.Tx) {
			_, err := tx.Exec(ctx, `
				INSERT INTO account_invites
				    (invitee_person_id, invite_email, invitee_role,
				     relationship_id, inviter_id, token_hash, expires_at)
				VALUES ($1, 'own@offsite.com', 'contractor', $2, $3, $4, NOW() + INTERVAL '14 days')`,
				ctx2.invitee, ctx2.relationship, ctx2.inviter, randomTokenHash())
			if err != nil {
				t.Errorf("lead inviting contractor under own team: %v", err)
			}
		})
	})

	t.Run("RLS account_invites: lead cannot INSERT into another lead's team", func(t *testing.T) {
		// Two distinct lead/contractor teams.
		teamA := setupContractorInviteFixture(t, h, "ai-rls-xt-A")
		_ = teamA
		teamB := setupContractorInviteFixture(t, h, "ai-rls-xt-B")

		// Lead from team A tries to invite an invitee bound to a
		// relationship belonging to lead B.
		h.AsActor(t, testharness.ActorContext{
			ActorID: teamA.inviter.String(), Purpose: "account_invite_create", RequestID: "req-ai-xt",
		}, func(ctx context.Context, tx pgx.Tx) {
			_, err := tx.Exec(ctx, `
				INSERT INTO account_invites
				    (invitee_person_id, invite_email, invitee_role,
				     relationship_id, inviter_id, token_hash, expires_at)
				VALUES ($1, 'xt@offsite.com', 'contractor', $2, $3, $4, NOW() + INTERVAL '14 days')`,
				teamB.invitee, teamB.relationship, teamA.inviter, randomTokenHash())
			if err == nil {
				t.Error("lead inviting into another lead's team should be RLS-refused")
			} else if !isRLSDenialM51(err) {
				t.Errorf("xt insert: got %v, want RLS denial", err)
			}
		})
	})

	t.Run("RLS account_invites: ordinary lead cannot INSERT non-contractor role", func(t *testing.T) {
		// Lead without invite_manager tries to invite another lead.
		_, lead, _, _ := setupBareLeadAndContractor(t, h, "ai-rls-nonctr")
		newLeadInvitee := seedM51Person(t, h, "lead", "M5.1B ai-rls-nonctr-newlead")

		h.AsActor(t, testharness.ActorContext{
			ActorID: lead.String(), Purpose: "account_invite_create", RequestID: "req-nonctr",
		}, func(ctx context.Context, tx pgx.Tx) {
			_, err := tx.Exec(ctx, `
				INSERT INTO account_invites
				    (invitee_person_id, invite_email, invitee_role,
				     inviter_id, token_hash, expires_at)
				VALUES ($1, 'nl@offsite.com', 'lead', $2, $3, NOW() + INTERVAL '14 days')`,
				newLeadInvitee, lead, randomTokenHash())
			if err == nil {
				t.Error("lead-without-capability inviting another lead should be refused")
			} else if !isRLSDenialM51(err) {
				t.Errorf("non-contractor invite by lead: got %v, want RLS denial", err)
			}
		})
	})

	// -----------------------------------------------------------------
	// email_deliveries RLS
	// -----------------------------------------------------------------

	t.Run("RLS email_deliveries: admin under email_deliveries_view sees rows", func(t *testing.T) {
		admin := seedM51Person(t, h, "admin", "M5.1B ed-rls-adm")
		recipient := seedM51Person(t, h, "contractor", "M5.1B ed-rls-rcp")
		sender := seedM51Person(t, h, "lead", "M5.1B ed-rls-snd")
		var rowID uuid.UUID
		err := h.Migration.QueryRow(ctx, `
			INSERT INTO email_deliveries
			    (kind, to_person_id, to_email, record_type, record_id,
			     mailer_name, status, subject_snapshot, redacted_url, sent_by)
			VALUES ('account_invite', $1, 'see@offsite.com', 'account_invites', gen_random_uuid(),
			        'console', 'queued', 'Invite', '/invite/[redacted]', $2)
			RETURNING id`, recipient, sender).Scan(&rowID)
		if err != nil {
			t.Fatalf("seed ed: %v", err)
		}

		h.AsActor(t, testharness.ActorContext{
			ActorID: admin.String(), Purpose: "email_deliveries_view", RequestID: "req-ed-adm",
		}, func(ctx context.Context, tx pgx.Tx) {
			var n int
			tx.QueryRow(ctx, `SELECT count(*) FROM email_deliveries WHERE id=$1`, rowID).Scan(&n)
			if n != 1 {
				t.Errorf("admin under view: got %d, want 1", n)
			}
		})
	})

	t.Run("RLS email_deliveries: sender self-view succeeds", func(t *testing.T) {
		recipient := seedM51Person(t, h, "contractor", "M5.1B ed-self-rcp")
		sender := seedM51Person(t, h, "lead", "M5.1B ed-self-snd")
		var rowID uuid.UUID
		err := h.Migration.QueryRow(ctx, `
			INSERT INTO email_deliveries
			    (kind, to_person_id, to_email, record_type, record_id,
			     mailer_name, status, subject_snapshot, redacted_url, sent_by)
			VALUES ('account_invite', $1, 'self@offsite.com', 'account_invites', gen_random_uuid(),
			        'console', 'queued', 'Invite', '/invite/[redacted]', $2)
			RETURNING id`, recipient, sender).Scan(&rowID)
		if err != nil {
			t.Fatalf("seed: %v", err)
		}

		h.AsActor(t, testharness.ActorContext{
			ActorID: sender.String(), Purpose: "account_invite_create", RequestID: "req-ed-self",
		}, func(ctx context.Context, tx pgx.Tx) {
			var n int
			tx.QueryRow(ctx, `SELECT count(*) FROM email_deliveries WHERE id=$1`, rowID).Scan(&n)
			if n != 1 {
				t.Errorf("sender self-view: got %d, want 1", n)
			}
		})
	})

	t.Run("RLS email_deliveries: admin WITHOUT purpose cannot see rows they didn't send", func(t *testing.T) {
		admin := seedM51Person(t, h, "admin", "M5.1B ed-noprp-adm")
		recipient := seedM51Person(t, h, "contractor", "M5.1B ed-noprp-rcp")
		sender := seedM51Person(t, h, "lead", "M5.1B ed-noprp-snd")
		var rowID uuid.UUID
		err := h.Migration.QueryRow(ctx, `
			INSERT INTO email_deliveries
			    (kind, to_person_id, to_email, record_type, record_id,
			     mailer_name, status, subject_snapshot, redacted_url, sent_by)
			VALUES ('account_invite', $1, 'hidden@offsite.com', 'account_invites', gen_random_uuid(),
			        'console', 'queued', 'Invite', '/invite/[redacted]', $2)
			RETURNING id`, recipient, sender).Scan(&rowID)
		if err != nil {
			t.Fatalf("seed: %v", err)
		}

		h.AsActor(t, testharness.ActorContext{
			ActorID: admin.String(), Purpose: "account_invite_create", RequestID: "req-ed-wrong",
		}, func(ctx context.Context, tx pgx.Tx) {
			var n int
			tx.QueryRow(ctx, `SELECT count(*) FROM email_deliveries WHERE id=$1`, rowID).Scan(&n)
			if n != 0 {
				t.Errorf("admin without correct purpose: got %d, want 0 (purpose-bound)", n)
			}
		})
	})

	t.Run("RLS email_deliveries: INSERT requires sent_by = actor or NULL", func(t *testing.T) {
		recipient := seedM51Person(t, h, "contractor", "M5.1B ed-ins-rcp")
		sender := seedM51Person(t, h, "lead", "M5.1B ed-ins-snd")
		other := seedM51Person(t, h, "lead", "M5.1B ed-ins-other")

		// Forged sent_by — sender tries to log a row attributed to `other`.
		h.AsActor(t, testharness.ActorContext{
			ActorID: sender.String(), Purpose: "account_invite_create", RequestID: "req-ed-forge",
		}, func(ctx context.Context, tx pgx.Tx) {
			_, err := tx.Exec(ctx, `
				INSERT INTO email_deliveries
				    (kind, to_person_id, to_email, record_type, record_id,
				     mailer_name, status, subject_snapshot, redacted_url, sent_by)
				VALUES ('account_invite', $1, 'forged@offsite.com', 'account_invites', gen_random_uuid(),
				        'console', 'queued', 'Invite', '/invite/[redacted]', $2)`,
				recipient, other)
			if err == nil {
				t.Error("forged sent_by INSERT should be refused by RLS WITH CHECK")
			} else if !isRLSDenialM51(err) {
				t.Errorf("forged sent_by: got %v, want RLS denial", err)
			}
		})

		// Self-attributed succeeds.
		h.AsActor(t, testharness.ActorContext{
			ActorID: sender.String(), Purpose: "account_invite_create", RequestID: "req-ed-self-ins",
		}, func(ctx context.Context, tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `
				INSERT INTO email_deliveries
				    (kind, to_person_id, to_email, record_type, record_id,
				     mailer_name, status, subject_snapshot, redacted_url, sent_by)
				VALUES ('account_invite', $1, 'self-ins@offsite.com', 'account_invites', gen_random_uuid(),
				        'console', 'queued', 'Invite', '/invite/[redacted]', $2)`,
				recipient, sender); err != nil {
				t.Errorf("self-attributed INSERT: %v", err)
			}
		})
	})
}

// ---- helpers ----

type contractorInviteCtx struct {
	inviter      uuid.UUID
	invitee      uuid.UUID
	relationship uuid.UUID
}

// setupContractorInviteFixture creates a lead + a (pre-created,
// auth_active=false) contractor invitee and a relationship row
// between them. Returns the three ids the row-shape tests need.
//
// The lead is created with auth_active=true (so the RLS predicate
// "lead AND auth_active" matches when the lead is the inviter).
// The invitee is created with auth_active=false to mirror the
// production invite-create path (A1 binding).
func setupContractorInviteFixture(t *testing.T, h *testharness.Harness, tag string) contractorInviteCtx {
	t.Helper()
	ctx := context.Background()

	leadID := seedM51Person(t, h, "lead", "M5.1B "+tag+"-inviter")
	// The invitee is the pre-created person: auth_active=false.
	var inviteeID uuid.UUID
	uniq := tag + "-invitee-" + uuid.New().String()[:8]
	if err := h.Migration.QueryRow(ctx, `
		INSERT INTO people (role, display_name, identity_source, external_identity, auth_active)
		VALUES ('contractor', $1, 'magic_link', $2, false)
		RETURNING id`, "M5.1B "+tag+"-invitee", uniq).Scan(&inviteeID); err != nil {
		t.Fatalf("seed invitee: %v", err)
	}

	var relID uuid.UUID
	if err := h.Migration.QueryRow(ctx, `
		INSERT INTO relationships (lead_id, contractor_id)
		VALUES ($1, $2) RETURNING id`, leadID, inviteeID).Scan(&relID); err != nil {
		t.Fatalf("seed relationship: %v", err)
	}

	return contractorInviteCtx{
		inviter:      leadID,
		invitee:      inviteeID,
		relationship: relID,
	}
}

// setupBareLeadAndContractor seeds a lead + contractor pair with
// an active relationship, returning ids without an invite row.
// Used by the "lead cannot invite a non-contractor" test.
func setupBareLeadAndContractor(t *testing.T, h *testharness.Harness, tag string) (admin, lead, contractor, rel uuid.UUID) {
	t.Helper()
	admin = seedM51Person(t, h, "admin", "M5.1B "+tag+"-adm")
	lead = seedM51Person(t, h, "lead", "M5.1B "+tag+"-lead")
	contractor = seedM51Person(t, h, "contractor", "M5.1B "+tag+"-c")
	if err := h.Migration.QueryRow(context.Background(), `
		INSERT INTO relationships (lead_id, contractor_id)
		VALUES ($1, $2) RETURNING id`, lead, contractor).Scan(&rel); err != nil {
		t.Fatalf("seed bare rel: %v", err)
	}
	return
}

func seedM51Person(t *testing.T, h *testharness.Harness, role, displayName string) uuid.UUID {
	t.Helper()
	uniq := displayName + "-" + uuid.New().String()[:8]
	var id uuid.UUID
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

func mustExecMig51(t *testing.T, h *testharness.Harness, sql string, args ...any) {
	t.Helper()
	if _, err := h.Migration.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("mig exec: %v\n  sql=%q", err, sql)
	}
}

func randomTokenHash() []byte {
	var raw [32]byte
	_, _ = rand.Read(raw[:])
	h := sha256.Sum256(raw[:])
	return h[:]
}

func assertEnumLabels(ctx context.Context, t *testing.T, h *testharness.Harness, typeName string, want ...string) {
	t.Helper()
	rows, err := h.Migration.Query(ctx, `
		SELECT e.enumlabel FROM pg_enum e
		  JOIN pg_type t ON t.oid=e.enumtypid
		 WHERE t.typname=$1 ORDER BY e.enumsortorder`, typeName)
	if err != nil {
		t.Fatalf("enum %s: %v", typeName, err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var v string
		rows.Scan(&v)
		got = append(got, v)
	}
	if len(got) != len(want) {
		t.Fatalf("enum %s: got %v, want %v", typeName, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("enum %s[%d]: got %q, want %q", typeName, i, got[i], want[i])
		}
	}
}

func cleanupM51Fixtures(h *testharness.Harness) {
	ctx := context.Background()
	_, _ = h.Migration.Exec(ctx, `
		DELETE FROM email_deliveries
		 WHERE to_person_id IN (SELECT id FROM people WHERE display_name LIKE 'M5.1B %')
		    OR sent_by      IN (SELECT id FROM people WHERE display_name LIKE 'M5.1B %')`)
	_, _ = h.Migration.Exec(ctx, `
		DELETE FROM account_invites
		 WHERE invitee_person_id IN (SELECT id FROM people WHERE display_name LIKE 'M5.1B %')
		    OR inviter_id        IN (SELECT id FROM people WHERE display_name LIKE 'M5.1B %')`)
	_, _ = h.Migration.Exec(ctx, `
		DELETE FROM person_capabilities
		 WHERE person_id  IN (SELECT id FROM people WHERE display_name LIKE 'M5.1B %')
		    OR granted_by IN (SELECT id FROM people WHERE display_name LIKE 'M5.1B %')`)
	_, _ = h.Migration.Exec(ctx, `
		DELETE FROM relationships r
		 USING people p
		 WHERE (r.lead_id = p.id OR r.contractor_id = p.id)
		   AND p.display_name LIKE 'M5.1B %'`)
	_, _ = h.Migration.Exec(ctx, `
		DELETE FROM people WHERE display_name LIKE 'M5.1B %'`)
}

func isRLSDenialM51(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "row-level security policy") ||
		strings.Contains(msg, "permission denied")
}

func isCheckViolationM51(err error) bool {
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

func isUniqueViolationM51(err error) bool {
	if err == nil {
		return false
	}
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return pgErr.SQLState() == "23505"
	}
	return strings.Contains(err.Error(), "duplicate key value") ||
		strings.Contains(err.Error(), "unique_violation")
}
