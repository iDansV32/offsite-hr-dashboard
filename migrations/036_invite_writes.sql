-- 036_invite_writes.sql
-- M5.1 slice D — minimal write-grants on people / relationships for
-- the invite-create + invite-claim flows.
--
-- Slice B (migration 034) defined account_invites + person_capabilities
-- + their RLS, but the upstream `people` and `relationships` tables
-- still only had SELECT for hr_dashboard_app (migration 005). Slice D
-- needs to:
--
--   1. INSERT a pre-created `people` row (auth_active=false) for every
--      account invite — the invitee-row pre-creation per design §3.6
--      and A1 binding.
--   2. INSERT a `relationships` row alongside contractor invites.
--   3. UPDATE `people.auth_active` from false to true on claim
--      (A1 binding: the flip happens inside the same tx as the
--      account_invites status='claimed' move).
--
-- These three writes are not in the legitimate surface for any
-- earlier slice, so the cleanest move is to add them now with
-- tightly-scoped RLS rather than back-fill them into 005.
--
-- Scope guards (binding):
--   * Every new policy is gated on purpose='account_invite_create'
--     or purpose='account_invite_claim' — the two purposes
--     registered by migration 034. No other code path can use these
--     grants.
--   * The people INSERT policy forces auth_active=false so the
--     invite-create path cannot mint a self-active row.
--   * The people UPDATE policy forces id=actor_id AND
--     auth_active=true (i.e. only the new sign-in self-flip; an
--     attacker who claims an invite cannot deactivate any other
--     person via the same purpose).
--   * The relationships INSERT policy requires lead_id=actor
--     (lead-invites-own-contractor) OR actor is admin/invite_manager.
--
-- We do NOT widen email_deliveries_select to include
-- "sent_by IS NULL" in this slice — that follow-up is on the
-- slice-C backlog noted in internal/email/deliveries.go and can be
-- addressed when a future slice has a concrete need for a SELECT
-- with NULL sent_by. The dev-time mailer never needs to re-read its
-- own row.

-- ============================================================
-- people INSERT under account_invite_create
-- ============================================================
-- Pre-creates the invitee row. The downstream account_invites
-- INSERT policy (migration 034) is the gating piece for "who can
-- invite whom" — this policy is just the "structurally legitimate
-- under this purpose" gate. The auth_active=false invariant pins
-- the row into the "claimed-only" state until the OAuth flow
-- flips it.
--
-- Note: this policy does NOT separately re-check admin/lead/cap
-- because the account_invites_insert policy already does. Both
-- rows land in the same tx; an unauthorized actor whose
-- account_invites INSERT fails leaves the people INSERT rolled
-- back by tx atomicity.

CREATE POLICY people_invite_insert ON people
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        current_setting('app.purpose', true) = 'account_invite_create'
        AND auth_active = false
    );

-- ============================================================
-- people UPDATE under account_invite_claim
-- ============================================================
-- Only the to-be-claimed person can flip THEIR OWN auth_active
-- from false to true. The WITH CHECK pins the post-state; the
-- USING pins the pre-state by matching id=actor_id.
--
-- An attacker who claims a stranger's invite (impossible by the
-- account_invites_update policy, but defense-in-depth here) cannot
-- piggyback on this policy to flip any other person row.

CREATE POLICY people_claim_update ON people
    FOR UPDATE TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'account_invite_claim'
        AND id::text = current_setting('app.actor_id', true)
    )
    WITH CHECK (
        current_setting('app.purpose', true) = 'account_invite_claim'
        AND id::text = current_setting('app.actor_id', true)
        AND auth_active = true
    );

GRANT INSERT, UPDATE ON people TO hr_dashboard_app;
-- DELETE explicitly NOT granted. People rows are append-with-
-- tombstone everywhere else; the invite flow doesn't change that.
REVOKE DELETE ON people FROM hr_dashboard_app;

-- ============================================================
-- relationships INSERT under account_invite_create
-- ============================================================
-- Contractor invites carry a new relationships row (the
-- account_invites.ai_relationship_when_contractor CHECK requires
-- it). The relationship's lead_id is either the actor (lead
-- invites own contractor) or any lead (admin / invite_manager
-- invites a contractor to anyone's team).
--
-- The check mirrors the lead branch of account_invites_insert
-- (migration 034) so the two policies stay consistent.

CREATE POLICY relationships_invite_insert ON relationships
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        current_setting('app.purpose', true) = 'account_invite_create'
        AND (
            m5_actor_is_active_admin(
                NULLIF(current_setting('app.actor_id', true), '')::uuid
            )
            OR m5_actor_has_active_capability(
                NULLIF(current_setting('app.actor_id', true), '')::uuid,
                'invite_manager'
            )
            OR lead_id::text = current_setting('app.actor_id', true)
        )
        AND ended_at IS NULL
        AND redacted_at IS NULL
    );

GRANT INSERT ON relationships TO hr_dashboard_app;
-- relationships_app_select (migration 005) already grants SELECT;
-- nothing to add for reads.

-- ============================================================
-- SECURITY DEFINER lookups for the public invite landing
-- ============================================================
-- /invite/{token} is unauthenticated — no actor context, no
-- purpose. The handler needs to:
--
--   1. Look up an invite by sha256 of the URL-supplied token
--      and read its lifecycle state (without exposing email,
--      inviter, or any other PII).
--   2. Mark seen_at on first view.
--
-- Both reads/writes would be denied by the account_invites RLS
-- policies (no matching actor branch). The clean pattern is the
-- same one M4.3 / M5.1 slice B uses for cross-table predicates:
-- SECURITY DEFINER helpers that return only the minimum shape
-- the caller needs.
--
-- Similarly, the OAuth callback's A1 branch needs to probe a
-- pending invite by email BEFORE binding an actor — it doesn't
-- yet know which person_id to claim. invites_lookup_pending_by_email
-- returns the (invite_id, person_id) pair scoped to a pending,
-- non-expired row with matching email.

CREATE OR REPLACE FUNCTION invites_lookup_by_token_digest(
    p_token_digest BYTEA
) RETURNS TABLE (
    id          UUID,
    status      TEXT,
    expires_at  TIMESTAMPTZ,
    seen_at     TIMESTAMPTZ
)
LANGUAGE SQL
SECURITY DEFINER
STABLE
AS $$
    SELECT ai.id, ai.status::text, ai.expires_at, ai.seen_at
      FROM account_invites ai
     WHERE ai.token_hash = p_token_digest
     LIMIT 1;
$$;

CREATE OR REPLACE FUNCTION invites_mark_seen(
    p_token_digest BYTEA
) RETURNS BOOLEAN
LANGUAGE SQL
SECURITY DEFINER
AS $$
    UPDATE account_invites
       SET seen_at = NOW()
     WHERE token_hash = p_token_digest
       AND seen_at IS NULL
       AND status = 'pending';
    SELECT true;
$$;

CREATE OR REPLACE FUNCTION invites_lookup_pending_by_email(
    p_email TEXT
) RETURNS TABLE (
    person_id  UUID,
    invite_id  UUID
)
LANGUAGE SQL
SECURITY DEFINER
STABLE
AS $$
    SELECT ai.invitee_person_id, ai.id
      FROM account_invites ai
     WHERE lower(ai.invite_email) = lower(p_email)
       AND ai.status = 'pending'
       AND ai.expires_at > NOW()
     ORDER BY ai.created_at DESC
     LIMIT 1;
$$;

REVOKE ALL ON FUNCTION invites_lookup_by_token_digest(BYTEA)     FROM PUBLIC;
REVOKE ALL ON FUNCTION invites_mark_seen(BYTEA)                  FROM PUBLIC;
REVOKE ALL ON FUNCTION invites_lookup_pending_by_email(TEXT)     FROM PUBLIC;
GRANT EXECUTE ON FUNCTION invites_lookup_by_token_digest(BYTEA)  TO hr_dashboard_app, hr_dashboard_migration;
GRANT EXECUTE ON FUNCTION invites_mark_seen(BYTEA)               TO hr_dashboard_app, hr_dashboard_migration;
GRANT EXECUTE ON FUNCTION invites_lookup_pending_by_email(TEXT)  TO hr_dashboard_app, hr_dashboard_migration;

-- ============================================================
-- audit shape
-- ============================================================
-- One write_attempts row per invite create / claim / revoke is
-- emitted by the service-layer code in internal/invites (slice D).
-- The audit purpose_name comes from current_setting('app.purpose',
-- true) and is required to match by the write_attempts_insert
-- policy (migration 005); no change needed here.
