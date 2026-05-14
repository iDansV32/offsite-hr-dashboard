-- 034_account_invites_and_capabilities.sql
-- M5.1 slice B — account invite + capability substrate.
--
-- Lands the storage layer for the M5.1 account-invite + email
-- delivery surfaces. No service code, no HTTP handlers, no UI,
-- no auth handler changes; slices C–F build on top of this
-- schema per the design doc's §14 staging plan.
--
-- This migration adds:
--
--   * `person_capabilities` — additive permissions beyond
--     `person_role`. The set of valid capability names is
--     enforced by a CHECK rather than an enum so adding one
--     is a written amendment + a single migration line.
--     v1 ships exactly one capability: `invite_manager`
--     (the Madison-shape resolution, see design §4).
--
--   * `account_invite_status` enum + `account_invites` table.
--     One row per pending / claimed / expired / revoked
--     invite. Token bookkeeping mirrors pulse_invitations
--     exactly: `token_hash` is sha256(raw_token); the raw
--     token is handed to the Mailer and never persisted.
--
-- Bindings honoured here:
--
--   * A1 — `account_invites.invitee_person_id` is NOT NULL.
--     The invite is always inserted alongside the
--     pre-created `people` row (auth_active=false) in the
--     same tx; LookupBySubject + LinkByEmail in the auth
--     callback then need a third branch
--     LinkPendingInviteByEmail (slice C / D). The schema
--     itself doesn't enforce auth_active=false on the
--     invitee — that's a service-layer invariant — but the
--     unique-pending-per-invitee index ensures the invite
--     can't be double-issued.
--
--   * A2 — The DB shape supports the "commit invite, then
--     send email" sequence. There is NO ON DELETE CASCADE
--     between account_invites and people; an email-send
--     failure leaves the invite row intact with a separate
--     `email_deliveries` row recording the failure (the
--     `email_deliveries` table lands in migration 035).
--
-- RLS recursion avoidance:
--
--   The natural RLS shape for `account_invites_select` is
--   "actor is admin OR actor has active invite_manager OR
--   actor is the inviter OR ...". Inlined as nested EXISTS,
--   the policy bodies become noisy and each cross-table
--   subquery triggers the target table's RLS evaluation in
--   turn. To keep policy bodies short AND to short-circuit
--   the nested RLS chain (mirrors M4.3's
--   `m4_event_visible_to_contractor` pattern), we expose
--   two SECURITY DEFINER helpers:
--
--     * `m5_actor_is_active_admin(p_actor_id)` — true iff
--       the actor is an `admin` with auth_active=true. The
--       function executes as the migration role and so
--       reads `people` without re-applying the caller's
--       RLS context.
--     * `m5_actor_has_active_capability(p_actor_id, p_cap)`
--       — true iff the actor has a non-revoked row in
--       `person_capabilities` for the named capability.
--       Same SECURITY DEFINER posture.
--
--   These helpers expose only a boolean — no row data —
--   so the privilege escalation is bounded to visibility
--   tests, exactly as M4.3 documents at migration
--   026:299-323.
--
-- Migration inventory at apply time: 033 (pulse_team_view_purpose)
-- is the latest applied migration. 034 lands additively;
-- the only mutations to pre-existing schema are:
--
--   * `ALTER TYPE record_type ADD VALUE` (×3) — additive,
--     PG12+ transactional.
--   * `INSERT INTO purposes` (×4) — additive registry rows.

-- ============================================================
-- AUDIT WIRING — record_type + purposes
-- ============================================================
-- Same shape as 015 / 026 / 029 / 031: register the enum
-- values + purpose rows in this single migration file.
-- ALTER TYPE ADD VALUE in PG 12+ is transactional as long as
-- the new value isn't referenced in the same statement; the
-- purposes INSERT below references neither enum.

ALTER TYPE record_type ADD VALUE IF NOT EXISTS 'account_invite';
ALTER TYPE record_type ADD VALUE IF NOT EXISTS 'email_delivery';
ALTER TYPE record_type ADD VALUE IF NOT EXISTS 'admin_invite';

INSERT INTO purposes (name, description) VALUES
    ('account_invite_create',
     'Authenticated actor creates an account-invite row + pre-created person + optional relationship; one audit row pair per POST /api/invites under record_type=account_invite (M5.1 §8.2)'),
    ('account_invite_claim',
     'Invitee completes Google SSO and claims a pending invite (auth_active flips true); one pair per claim, actor=just-resolved person (M5.1 §8.2)'),
    ('account_invite_revoke',
     'Inviter or admin revokes a pending invite before claim; one pair per revoke action (M5.1 §8.2)'),
    ('email_deliveries_view',
     'Admin / policy_owner reads the email send log under a single audit pair; per-row reads inside that fetch are not separately audited (M5.1 §8.2)')
ON CONFLICT (name) DO NOTHING;

-- ============================================================
-- person_capabilities
-- ============================================================
-- Additive permissions beyond person_role. The capability
-- column is TEXT + CHECK rather than ENUM so adding a new
-- capability is a written amendment + a single CHECK clause
-- update (vs. ALTER TYPE on an enum).
--
-- v1 ships exactly one capability: `invite_manager`.

CREATE TABLE person_capabilities (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    person_id       UUID NOT NULL REFERENCES people(id),
    capability      TEXT NOT NULL,
    granted_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    granted_by      UUID NOT NULL REFERENCES people(id),
    -- Short rationale; mandatory. Mirrors M2's coaching_notes
    -- "you must say why" pattern.
    granted_reason  TEXT NOT NULL
        CHECK (length(granted_reason) BETWEEN 1 AND 500),
    revoked_at      TIMESTAMPTZ,
    revoked_by      UUID REFERENCES people(id),
    revoked_reason  TEXT,

    -- Closed enumeration of valid capability names. Adding
    -- a capability is a migration that extends this CHECK.
    CONSTRAINT pc_known_capability CHECK (capability IN (
        'invite_manager'
    )),

    -- Nobody self-grants invite_manager. The check is
    -- structured as an OR so future non-self-grant-blocked
    -- capabilities can be added without restructuring.
    CONSTRAINT pc_grantor_distinct CHECK (
        granted_by <> person_id
        OR capability NOT IN ('invite_manager')
    ),

    -- Revocation completeness — at + by are set together;
    -- reason may be NULL.
    CONSTRAINT pc_revocation_completeness CHECK (
        (revoked_at IS NULL AND revoked_by IS NULL)
        OR (revoked_at IS NOT NULL AND revoked_by IS NOT NULL)
    )
);

-- Hot path: does actor X have capability C right now?
-- Partial unique index doubles as "at most one active grant
-- per (person, capability)" — re-granting after revoke is a
-- new row.
CREATE UNIQUE INDEX person_capabilities_active
    ON person_capabilities (person_id, capability)
    WHERE revoked_at IS NULL;

-- Lookup-by-person for admin surfaces (future capability
-- management UI; reserved for post-M5.1).
CREATE INDEX person_capabilities_person ON person_capabilities (person_id);

COMMENT ON TABLE person_capabilities IS
'M5.1 — additive permissions beyond person_role. v1 ships only `invite_manager` (resolves the Madison-shape problem, design §4). Grants are recorded with a mandatory reason; revocation is a lifecycle column flip, not DELETE. The pc_grantor_distinct CHECK prevents self-grant of invite_manager.';

COMMENT ON COLUMN person_capabilities.capability IS
'M5.1 — capability name. The pc_known_capability CHECK enumerates the valid set; adding a capability is a migration that extends the CHECK.';

-- ============================================================
-- account_invite_status enum
-- ============================================================
CREATE TYPE account_invite_status AS ENUM (
    'pending',  -- created; awaiting first sign-in
    'claimed',  -- invitee signed in via Google; auth_active flipped
    'expired',  -- past expires_at without claim
    'revoked'   -- inviter or admin revoked before claim
);

-- ============================================================
-- account_invites
-- ============================================================
-- One row per invite. Created in the same tx as a
-- pre-created `people` row (auth_active=false) and, for
-- contractor invites, a `relationships` row.

CREATE TABLE account_invites (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),

    -- The new person being onboarded. Pre-created in the
    -- same tx; auth_active=false on people until claim flips
    -- it true. NOT NULL: A1 binding — there is no
    -- invite-without-person path.
    invitee_person_id  UUID NOT NULL REFERENCES people(id),

    -- Verbatim from the invite body. Must match the eventual
    -- Google claims.Email (case-insensitive) for the
    -- LinkPendingInviteByEmail branch (A1) to pick up the
    -- pre-created people row.
    invite_email       TEXT NOT NULL,

    -- Role the invitee will have. Snapshotted on the row so
    -- a post-create change to people.role doesn't silently
    -- rewrite the invite intent.
    invitee_role       person_role NOT NULL,

    -- The relationship row created alongside this invite
    -- (only for contractor invites). NULL for lead/admin
    -- invites. The ai_relationship_when_contractor CHECK
    -- enforces the role-relationship pairing.
    relationship_id    UUID REFERENCES relationships(id),

    -- The inviter (the human who clicked Send).
    inviter_id         UUID NOT NULL REFERENCES people(id),

    -- Token bookkeeping. Mirrors pulse_invitations exactly:
    -- sha256(raw_token) lives here; the raw token is handed
    -- to the Mailer and never persisted. The
    -- ai_token_hash_size CHECK pins this to 32 bytes (sha256).
    token_hash         BYTEA NOT NULL,

    -- Lifecycle.
    status             account_invite_status NOT NULL DEFAULT 'pending',
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at         TIMESTAMPTZ NOT NULL,
    seen_at            TIMESTAMPTZ,           -- first GET /invite/{token}
    claimed_at         TIMESTAMPTZ,
    claimed_identity   UUID REFERENCES person_identities(id),
    revoked_at         TIMESTAMPTZ,
    revoked_by         UUID REFERENCES people(id),
    revoked_reason     TEXT,

    -- Optional inviter-supplied message rendered in the
    -- email body. Cap at 500 chars (handler enforces a
    -- tighter limit; DB is defense in depth).
    inviter_message    TEXT,

    -- Email shape — structural defense net. The handler
    -- rejects bad-shape emails before the tx; the DB CHECK
    -- ensures no row ever lands with a malformed email.
    CONSTRAINT ai_email_at_offsite CHECK (
        invite_email ~* '^[^@]+@offsite\.com$'
    ),

    -- Token hash size — sha256 is exactly 32 bytes.
    CONSTRAINT ai_token_hash_size CHECK (octet_length(token_hash) = 32),

    -- Inviter message length cap.
    CONSTRAINT ai_inviter_message_len CHECK (
        inviter_message IS NULL OR length(inviter_message) <= 500
    ),

    -- Claim consistency — when status='claimed', claimed_at
    -- AND claimed_identity must both be set; otherwise both
    -- must be NULL.
    CONSTRAINT ai_claim_consistency CHECK (
        (status = 'claimed' AND claimed_at IS NOT NULL AND claimed_identity IS NOT NULL)
        OR (status <> 'claimed' AND claimed_at IS NULL AND claimed_identity IS NULL)
    ),

    -- Revoke consistency — when status='revoked', revoked_at
    -- AND revoked_by must both be set.
    CONSTRAINT ai_revoke_consistency CHECK (
        (status = 'revoked' AND revoked_at IS NOT NULL AND revoked_by IS NOT NULL)
        OR (status <> 'revoked')
    ),

    -- expires_at is strictly after created_at.
    CONSTRAINT ai_expires_after_create CHECK (expires_at > created_at),

    -- Contractor invites carry a relationship row; lead/admin
    -- invites do not.
    CONSTRAINT ai_relationship_when_contractor CHECK (
        (invitee_role = 'contractor' AND relationship_id IS NOT NULL)
        OR (invitee_role <> 'contractor' AND relationship_id IS NULL)
    )
);

-- Hot path: token lookup at GET /invite/{token}. Unique
-- across all rows (collision would be a sha256 break).
CREATE UNIQUE INDEX account_invites_token_hash
    ON account_invites (token_hash);

-- Hot path: inviter sees their outstanding invites.
CREATE INDEX account_invites_inviter_pending
    ON account_invites (inviter_id)
    WHERE status = 'pending';

-- "All invites for this person" — used by the admin
-- invite-list filter and the SAR path.
CREATE INDEX account_invites_invitee
    ON account_invites (invitee_person_id);

-- At most one active (pending) invite per invitee at any
-- time. A subsequent invite to the same person requires the
-- previous one to be expired/revoked/claimed.
CREATE UNIQUE INDEX account_invites_one_pending_per_invitee
    ON account_invites (invitee_person_id)
    WHERE status = 'pending';

COMMENT ON TABLE account_invites IS
'M5.1 — one row per account invite. invitee_person_id is NOT NULL — the people row (auth_active=false until claim) is created in the same tx. token_hash is sha256(raw) and is unique; the raw token is handed to the Mailer and never persisted (mirrors pulse_invitations). Lifecycle moves are status flips; no DELETE on the app role.';

COMMENT ON COLUMN account_invites.token_hash IS
'M5.1 — sha256(raw_token). The raw token lives only in the email body + a single Mailer call. ai_token_hash_size pins this to 32 bytes.';

COMMENT ON COLUMN account_invites.invitee_role IS
'M5.1 — the role the invitee will have once claimed. Snapshotted on the row so a post-create change to people.role does not silently rewrite the invite intent.';

-- ============================================================
-- SECURITY DEFINER VISIBILITY HELPERS
-- ============================================================
-- The natural RLS shape for `account_invites_select` is
-- "actor is admin OR actor has invite_manager OR ...".
-- Inlined as nested EXISTS, each cross-table subquery
-- triggers the target table's RLS evaluation. We avoid that
-- chain (and the policy-body noise) with two SECURITY
-- DEFINER helpers — they execute as the function owner
-- (migration role) and so read `people` / `person_capabilities`
-- without re-applying the caller's RLS.
--
-- The functions return only a boolean — no row leaks — so
-- the privilege escalation is bounded to visibility tests.
-- Mirrors the M4.3 pattern at migration 026:299-323.
--
-- Permissions: REVOKE FROM PUBLIC + GRANT EXECUTE to the
-- app + migration roles so the helpers are unavailable to
-- unintended principals.

CREATE OR REPLACE FUNCTION m5_actor_is_active_admin(
    p_actor_id UUID
) RETURNS BOOLEAN
LANGUAGE SQL
SECURITY DEFINER
STABLE
AS $$
    SELECT EXISTS (
        SELECT 1 FROM people p
         WHERE p.id = p_actor_id
           AND p.role = 'admin'
           AND p.auth_active = true
           AND p.redacted_at IS NULL
    );
$$;

CREATE OR REPLACE FUNCTION m5_actor_has_active_capability(
    p_actor_id  UUID,
    p_capability TEXT
) RETURNS BOOLEAN
LANGUAGE SQL
SECURITY DEFINER
STABLE
AS $$
    SELECT EXISTS (
        SELECT 1
          FROM person_capabilities pc
          JOIN people p ON p.id = pc.person_id
         WHERE pc.person_id = p_actor_id
           AND pc.capability = p_capability
           AND pc.revoked_at IS NULL
           AND p.auth_active = true
           AND p.redacted_at IS NULL
    );
$$;

REVOKE ALL ON FUNCTION m5_actor_is_active_admin(UUID)              FROM PUBLIC;
REVOKE ALL ON FUNCTION m5_actor_has_active_capability(UUID, TEXT)  FROM PUBLIC;
GRANT EXECUTE ON FUNCTION m5_actor_is_active_admin(UUID)
    TO hr_dashboard_app, hr_dashboard_migration;
GRANT EXECUTE ON FUNCTION m5_actor_has_active_capability(UUID, TEXT)
    TO hr_dashboard_app, hr_dashboard_migration;

-- ============================================================
-- ROW LEVEL SECURITY
-- ============================================================

ALTER TABLE person_capabilities ENABLE ROW LEVEL SECURITY;
ALTER TABLE person_capabilities FORCE  ROW LEVEL SECURITY;

ALTER TABLE account_invites     ENABLE ROW LEVEL SECURITY;
ALTER TABLE account_invites     FORCE  ROW LEVEL SECURITY;

-- ----------------------------------------------------------------
-- person_capabilities — app role policies
-- ----------------------------------------------------------------

-- SELECT: actor reads their own capabilities; admin reads any.
CREATE POLICY person_capabilities_select ON person_capabilities
    FOR SELECT TO hr_dashboard_app
    USING (
        person_id::text = current_setting('app.actor_id', true)
        OR m5_actor_is_active_admin(
            NULLIF(current_setting('app.actor_id', true), '')::uuid
        )
    );

-- INSERT: only admin can grant capabilities. granted_by must
-- match the actor. The pc_grantor_distinct CHECK on the row
-- still applies — admin can't self-grant invite_manager.
-- The purpose is reserved (no capability-management UI in
-- v1); the slice-D admin onboarding seed uses the migration
-- role for fixture loads, not the app role.
CREATE POLICY person_capabilities_insert ON person_capabilities
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        m5_actor_is_active_admin(
            NULLIF(current_setting('app.actor_id', true), '')::uuid
        )
        AND granted_by::text = current_setting('app.actor_id', true)
    );

-- UPDATE: only admin can revoke. App code restricts the
-- columns it touches (revoked_at, revoked_by,
-- revoked_reason); RLS restricts the WHO.
CREATE POLICY person_capabilities_update ON person_capabilities
    FOR UPDATE TO hr_dashboard_app
    USING (
        m5_actor_is_active_admin(
            NULLIF(current_setting('app.actor_id', true), '')::uuid
        )
    )
    WITH CHECK (
        m5_actor_is_active_admin(
            NULLIF(current_setting('app.actor_id', true), '')::uuid
        )
    );

-- ----------------------------------------------------------------
-- account_invites — app role policies
-- ----------------------------------------------------------------

-- SELECT predicate, in plain English (design §8.4):
--   Actor is admin OR has active invite_manager, OR actor is
--   the inviter, OR actor is the invitee and the invite is
--   already claimed.
CREATE POLICY account_invites_select ON account_invites
    FOR SELECT TO hr_dashboard_app
    USING (
        m5_actor_is_active_admin(
            NULLIF(current_setting('app.actor_id', true), '')::uuid
        )
        OR m5_actor_has_active_capability(
            NULLIF(current_setting('app.actor_id', true), '')::uuid,
            'invite_manager'
        )
        OR inviter_id::text = current_setting('app.actor_id', true)
        OR (
            invitee_person_id::text = current_setting('app.actor_id', true)
            AND status = 'claimed'
        )
    );

-- INSERT predicate:
--   inviter_id must equal actor_id; purpose must be
--   account_invite_create; AND either
--     (a) actor is admin / invite_manager, OR
--     (b) invitee_role = 'contractor' AND actor is a lead
--         AND the new relationship row's lead_id = actor.
CREATE POLICY account_invites_insert ON account_invites
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        inviter_id::text = current_setting('app.actor_id', true)
        AND current_setting('app.purpose', true) = 'account_invite_create'
        AND (
            m5_actor_is_active_admin(
                NULLIF(current_setting('app.actor_id', true), '')::uuid
            )
            OR m5_actor_has_active_capability(
                NULLIF(current_setting('app.actor_id', true), '')::uuid,
                'invite_manager'
            )
            OR (
                invitee_role = 'contractor'
                AND EXISTS (
                    SELECT 1 FROM people p
                     WHERE p.id = inviter_id
                       AND p.role = 'lead'
                       AND p.auth_active = true
                       AND p.redacted_at IS NULL
                )
                AND EXISTS (
                    SELECT 1 FROM relationships r
                     WHERE r.id = relationship_id
                       AND r.lead_id = inviter_id
                       AND r.ended_at IS NULL
                       AND r.redacted_at IS NULL
                )
            )
        )
    );

-- UPDATE predicate — lifecycle moves only (revoke, claim).
-- The app code restricts the columns; RLS restricts the WHO.
CREATE POLICY account_invites_update ON account_invites
    FOR UPDATE TO hr_dashboard_app
    USING (
        m5_actor_is_active_admin(
            NULLIF(current_setting('app.actor_id', true), '')::uuid
        )
        OR m5_actor_has_active_capability(
            NULLIF(current_setting('app.actor_id', true), '')::uuid,
            'invite_manager'
        )
        OR inviter_id::text = current_setting('app.actor_id', true)
        -- Claim path: the to-be-claimed person flips status
        -- pending → claimed under purpose
        -- account_invite_claim.
        OR (
            invitee_person_id::text = current_setting('app.actor_id', true)
            AND current_setting('app.purpose', true) = 'account_invite_claim'
        )
    )
    WITH CHECK (
        m5_actor_is_active_admin(
            NULLIF(current_setting('app.actor_id', true), '')::uuid
        )
        OR m5_actor_has_active_capability(
            NULLIF(current_setting('app.actor_id', true), '')::uuid,
            'invite_manager'
        )
        OR inviter_id::text = current_setting('app.actor_id', true)
        OR (
            invitee_person_id::text = current_setting('app.actor_id', true)
            AND current_setting('app.purpose', true) = 'account_invite_claim'
        )
    );

-- ----------------------------------------------------------------
-- Migration-role policies (test convenience)
-- ----------------------------------------------------------------
-- Same shape as 026 / 029 / 031: SELECT + INSERT + UPDATE +
-- DELETE for the migration role so test fixtures can seed
-- rows and clean up between runs.

CREATE POLICY person_capabilities_migration_select ON person_capabilities
    FOR SELECT TO hr_dashboard_migration USING (true);
CREATE POLICY person_capabilities_migration_insert ON person_capabilities
    FOR INSERT TO hr_dashboard_migration WITH CHECK (true);
CREATE POLICY person_capabilities_migration_update ON person_capabilities
    FOR UPDATE TO hr_dashboard_migration USING (true) WITH CHECK (true);
CREATE POLICY person_capabilities_migration_delete ON person_capabilities
    FOR DELETE TO hr_dashboard_migration USING (true);

CREATE POLICY account_invites_migration_select ON account_invites
    FOR SELECT TO hr_dashboard_migration USING (true);
CREATE POLICY account_invites_migration_insert ON account_invites
    FOR INSERT TO hr_dashboard_migration WITH CHECK (true);
CREATE POLICY account_invites_migration_update ON account_invites
    FOR UPDATE TO hr_dashboard_migration USING (true) WITH CHECK (true);
CREATE POLICY account_invites_migration_delete ON account_invites
    FOR DELETE TO hr_dashboard_migration USING (true);

-- ============================================================
-- GRANTS
-- ============================================================
-- App role:
--   * SELECT + INSERT + UPDATE on both tables.
--   * NO DELETE — ever. Lifecycle columns model removals.
--     Two layers: this REVOKE + the absent app-role DELETE
--     policy above.
--
-- Migration role:
--   * SELECT + INSERT + UPDATE + DELETE for test fixtures.

GRANT SELECT, INSERT, UPDATE ON person_capabilities TO hr_dashboard_app;
GRANT SELECT, INSERT, UPDATE ON account_invites     TO hr_dashboard_app;
REVOKE DELETE ON person_capabilities, account_invites FROM hr_dashboard_app;

GRANT SELECT, INSERT, UPDATE, DELETE ON person_capabilities TO hr_dashboard_migration;
GRANT SELECT, INSERT, UPDATE, DELETE ON account_invites     TO hr_dashboard_migration;
