-- 016_policy_owner_source_view.sql
-- M2.4: let policy_owner reach source detail under purpose=source_view.
--
-- M2.3 added the sources table with a SELECT policy that defers to
-- timeline_entries visibility (EXISTS-subquery into timeline_entries).
-- For a lead reading their own sources under purpose=source_view,
-- the grant-based SELECT on timeline_entries already matches.
--
-- For policy_owner, timeline_entries SELECT only matches under
-- purpose='note_redact' (see migration 008). The M2.3 ReadSource
-- service binds purpose='source_view'. Without this change, a
-- policy_owner clicking a source chip in the queue detail panel
-- (M2.4 UI work) would get DenyNoGrant — the source EXISTS-subquery
-- can't find the parent timeline_entry.
--
-- Fix: broaden the policy_owner timeline_entries SELECT to allow
-- the source_view purpose too. The policy_owner-only EXISTS clause
-- is unchanged, so the role check is still the gate. Audit rows
-- written from a policy_owner's GET /api/sources/{id} call now
-- record purpose=source_view, which is the canonical name for
-- "I read source content" — same purpose the audit trail uses for
-- every other source read.

ALTER POLICY timeline_entries_policy_owner_select ON timeline_entries
    USING (
        current_setting('app.purpose', true) IN ('note_redact', 'source_view')
        AND EXISTS (
            SELECT 1 FROM people p
            WHERE p.id::text = current_setting('app.actor_id', true)
              AND p.role = 'policy_owner'
              AND p.auth_active = true
        )
    );
