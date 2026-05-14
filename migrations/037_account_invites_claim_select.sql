-- 037_account_invites_claim_select.sql
-- M5.1 slice D — fill-up: extend account_invites SELECT policy so
-- the invitee can read their own pending row during the claim tx.
--
-- Slice B's account_invites_select (migration 034) permits the
-- invitee to read their own row ONLY when status='claimed'. But
-- the claim tx itself needs to:
--   1. SELECT the pending invite by id (via runTx, actor=invitee,
--      purpose=account_invite_claim).
--   2. UPDATE status='pending' → 'claimed' on that row.
--
-- The UPDATE's RLS USING permits the (invitee, purpose=claim)
-- branch — but PG also materializes the row through the SELECT
-- policy before applying UPDATE. With the SELECT policy gated on
-- status='claimed' only, the pre-claim row is invisible and the
-- UPDATE silently affects 0 rows.
--
-- Slice D's fix-up adds an additional SELECT branch:
--   (invitee_person_id = actor AND purpose = 'account_invite_claim')
--
-- This keeps the SELECT envelope narrow:
--   * The branch only opens during the claim tx (purpose-bound).
--   * The branch only opens for the specific invitee (id match).
--   * Other purposes (e.g. account_invite_create) cannot use it
--     to read other invitees' pending rows.
--
-- The matching UPDATE-USING branch already exists in migration
-- 034 with the same shape; this just aligns SELECT to match.

DROP POLICY IF EXISTS account_invites_select ON account_invites;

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
        -- Invitee self-read AFTER claim.
        OR (
            invitee_person_id::text = current_setting('app.actor_id', true)
            AND status = 'claimed'
        )
        -- Slice D — invitee self-read DURING the claim tx (status
        -- is still 'pending' at this point). Bounded by the
        -- account_invite_claim purpose so other read paths cannot
        -- piggyback on this branch.
        OR (
            invitee_person_id::text = current_setting('app.actor_id', true)
            AND current_setting('app.purpose', true) = 'account_invite_claim'
        )
    );
