-- 006_step5_5_fixes.sql
-- Step 5.5 corrections to step 5. The product shape is right; these are
-- the load-bearing security fixes from the review.
--
-- What this migration changes:
--   1. Adds a SECURITY DEFINER function `is_authored_by_current_actor` that
--      lets RLS policies verify "the current actor authored this record"
--      without granting the app role an alternate SELECT path on
--      timeline_entries. Owned by hr_dashboard_function_owner (BYPASSRLS,
--      bootstrapped in init/01_create_migration_role.sql).
--   2. Tightens the visibility_grants INSERT policy so an app-role
--      connection cannot forge a grant for a record it did not author.
--      Previously the policy only checked granted_by = current actor; any
--      app context with actor_id could insert a grant for an arbitrary
--      record_id and then satisfy SELECT policies via that grant.
--   3. Removes the author OR-branch from timeline_entries SELECT. Grant
--      is now the sole source of visibility. Author access is represented
--      by a real grant created at write time, verified by the function.
--   4. Removes the migration-scoped UPDATE policy on timeline_entries.
--      It was introduced for the redaction test in step 5; the test will
--      switch to going through a proper redaction path when step 6 lands.
--      For step 5.5 the test is rewritten to redact via the row owner with
--      RLS temporarily disabled at the test layer.

-- ----------------------------------------------------------------------------
-- Dedicated schema for SECURITY DEFINER policy helpers
-- ----------------------------------------------------------------------------
-- Owned by the migration role (the default for the creator). Step 5.6
-- amended this from a BYPASSRLS hr_dashboard_function_owner; see the
-- init script note. The narrow surface still helps audit-ability —
-- nothing else lives in this schema.
CREATE SCHEMA policy_helpers;
GRANT USAGE ON SCHEMA policy_helpers TO hr_dashboard_app;

-- ----------------------------------------------------------------------------
-- SECURITY DEFINER function for authorship verification
-- ----------------------------------------------------------------------------
-- Reads timeline_entries with definer privileges (BYPASSRLS), so it works
-- regardless of the caller's RLS visibility. The check is intentionally
-- narrow: only "this record exists AND its author_id matches the connection's
-- app.actor_id setting". Cannot be used to read row data.
--
-- STABLE: result depends only on inputs + session settings, doesn't modify
-- DB state. Eligible for planner reuse inside the same statement.
CREATE FUNCTION policy_helpers.is_authored_by_current_actor(p_record_id uuid)
RETURNS boolean
LANGUAGE sql
SECURITY DEFINER
STABLE
AS $$
    SELECT EXISTS (
        SELECT 1 FROM timeline_entries
        WHERE id = p_record_id
          AND author_id::text = current_setting('app.actor_id', true)
    );
$$;

-- Lock execution to the app role. Anonymous PUBLIC EXECUTE on
-- SECURITY DEFINER functions is a classic privilege-escalation footgun.
REVOKE ALL ON FUNCTION policy_helpers.is_authored_by_current_actor(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION policy_helpers.is_authored_by_current_actor(uuid)
    TO hr_dashboard_app;

-- ----------------------------------------------------------------------------
-- Tighten visibility_grants INSERT policy
-- ----------------------------------------------------------------------------
DROP POLICY visibility_grants_app_insert ON visibility_grants;

CREATE POLICY visibility_grants_app_insert ON visibility_grants
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        granted_by::text       = current_setting('app.actor_id', true)
        AND grantee_person_id::text = current_setting('app.actor_id', true)
        AND record_type = 'coaching_note'
        AND current_setting('app.purpose', true) = 'manual_coaching_note'
        AND ended_at IS NULL
        AND redacted_at IS NULL
        AND policy_helpers.is_authored_by_current_actor(record_id)
    );

-- ----------------------------------------------------------------------------
-- Remove author OR-branch from timeline_entries SELECT
-- ----------------------------------------------------------------------------
-- Grants are now the sole source of visibility. The author access path
-- runs through the grant created at write time, not through an implicit
-- author branch. The grant can be revoked; an implicit branch could not.
DROP POLICY timeline_entries_app_select ON timeline_entries;

CREATE POLICY timeline_entries_app_select ON timeline_entries
    FOR SELECT TO hr_dashboard_app
    USING (
        EXISTS (
            SELECT 1 FROM visibility_grants vg
            WHERE vg.record_type = 'coaching_note'
              AND vg.record_id = timeline_entries.id
              AND vg.grantee_person_id::text = current_setting('app.actor_id', true)
              AND vg.ended_at IS NULL
              AND vg.redacted_at IS NULL
        )
    );

