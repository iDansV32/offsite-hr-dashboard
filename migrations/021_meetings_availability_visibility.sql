-- migration 021 — M3.6 mark-unavailable visibility for leads.
--
-- The M3.1a lead SELECT policy on meeting_records (migration 018)
-- explicitly required `availability_status = 'available'` so an
-- unavailable meeting was structurally invisible to a lead. That
-- was the right shape at the time: M3.1a never marked anything
-- unavailable, so the predicate was a defensive guard.
--
-- M3.6 changes that contract. The mirror-on-deletion sweep flips
-- rows to 'unavailable' AS A TOMBSTONE — the row is preserved
-- precisely so the lead can still see what they had:
--
--   * Meeting card carries an "Unavailable" badge.
--   * Detail page renders the metadata + a neutral banner.
--   * "Open in Fireflies" becomes a disabled control.
--
-- For ANY of that to work, the lead's SELECT policy has to allow
-- unavailable rows through. The M3.4 v1.1 hard-constraint axes
-- (subject_person_id IS NOT NULL, mapping_status='matched',
-- redacted_at IS NULL, active-relationship join) are PRESERVED;
-- only the availability_status filter is removed.
--
-- DROP + CREATE rather than ALTER POLICY because Postgres's
-- ALTER POLICY only supports adding/removing roles, not changing
-- the USING expression. The drop is safe because we're
-- immediately recreating with a strictly-wider predicate; there
-- is no window where the policy is missing.

DROP POLICY meeting_records_lead_select ON meeting_records;

CREATE POLICY meeting_records_lead_select ON meeting_records
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'meeting_view'
        AND subject_person_id IS NOT NULL
        AND mapping_status = 'matched'
        -- M3.6: removed `AND availability_status = 'available'`.
        -- Unavailable rows remain visible to the lead so the
        -- detail page + card can render the tombstone state.
        AND redacted_at IS NULL
        AND EXISTS (
            SELECT 1
            FROM relationships r
            JOIN people p ON p.id = r.lead_id
            WHERE r.lead_id::text = current_setting('app.actor_id', true)
              AND r.contractor_id = meeting_records.subject_person_id
              AND r.ended_at IS NULL
              AND r.redacted_at IS NULL
              AND p.role = 'lead'
              AND p.auth_active = true
        )
    );

-- The service principal's INSERT/UPDATE policies (lines 260-290
-- of migration 018) and the policy_owner's intake-review SELECT
-- policy (line 236) are unchanged — neither depends on the
-- availability axis and both should continue to operate
-- regardless of M3.6's state transitions.

COMMENT ON POLICY meeting_records_lead_select ON meeting_records IS
'M3.1a + M3.6 — lead SELECT under meeting_view. Joins through active relationships; matches only mapping_status=matched + redacted_at IS NULL. Allows BOTH available and unavailable rows so M3.6 tombstones remain visible. M3.4 v1.1 hard-constraint axes (verified-email subject mapping) preserved.';
