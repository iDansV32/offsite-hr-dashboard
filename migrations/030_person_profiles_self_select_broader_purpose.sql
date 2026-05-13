-- 030_person_profiles_self_select_broader_purpose.sql
-- M4.2 slice C fix-up: broaden person_profiles_self_select.
--
-- Migration 029 created the self-SELECT policy gated to
-- `current_setting('app.purpose') = 'bio_view'`. That works
-- for read paths, but the subject's UpdateMyProfile call
-- runs under `bio_write` and needs to SELECT the row back
-- inside the same tx to project the response. With the
-- bio_view-only gate, the load-back returns zero rows even
-- though the row was just INSERTed in the same tx.
--
-- The precedent is migration 026's `offers_lead_select`
-- policy, which accepts `client_view OR client_write OR
-- ledger_append`. This migration extends `bio_view` to also
-- accept `bio_write` for the same-subject case — the SELECT
-- still only returns the actor's own row, just under either
-- purpose.
--
-- Same shape as migration 027 (the M4.3 commit C fill-in
-- that added the lead-update policies the AddContact
-- is_primary toggle needed).

DROP POLICY person_profiles_self_select ON person_profiles;

CREATE POLICY person_profiles_self_select ON person_profiles
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) IN ('bio_view', 'bio_write')
        AND person_id::text = current_setting('app.actor_id', true)
        AND redacted_at IS NULL
    );
