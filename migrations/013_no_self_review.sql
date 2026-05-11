-- 013_no_self_review.sql
-- M2.2a: a policy_owner cannot resolve a redaction request they
-- themselves submitted. Even though the v0.5 role enum disallows
-- multi-role actors today, the safety check belongs at the DB layer
-- so any future role-model change (multi-role actors, role tier
-- "policy_owner_senior", etc.) doesn't silently re-open the self-
-- review hole.
--
-- Mechanism: extend the existing INSERT policy on
-- redaction_request_resolutions so the new row's resolved_by must not
-- equal the originating request's requested_by. RLS WITH CHECK runs
-- at INSERT time and has access to both NEW columns and joinable rows.
--
-- Pairs with a service-layer decider check that produces the same
-- decision under audit before the INSERT is attempted. The DB check
-- is the defence-in-depth wall: if the service-layer check ever
-- drifts, the INSERT fails and the whole resolution tx rolls back —
-- no half-written tombstone, no half-written resolution.

ALTER POLICY redaction_request_resolutions_app_insert ON redaction_request_resolutions
    WITH CHECK (
        resolved_by::text = current_setting('app.actor_id', true)
        AND current_setting('app.purpose', true) = 'note_redact'
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'policy_owner'
              AND auth_active = true
        )
        AND NOT EXISTS (
            SELECT 1 FROM redaction_requests rr
            WHERE rr.id = redaction_request_resolutions.request_id
              AND rr.requested_by = redaction_request_resolutions.resolved_by
        )
    );
