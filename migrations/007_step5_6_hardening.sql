-- 007_step5_6_hardening.sql
-- Step 5.6 corrections to the step-5.5 SECURITY DEFINER setup.
--
-- Two fixes:
--
--   1. Pin a safe search_path on the policy helper function. SECURITY
--      DEFINER functions inherit the caller's search_path by default,
--      which is a classic privilege-escalation vector: a caller can
--      create a same-named object in a schema earlier on the path and
--      shadow what the function reads. Setting `search_path = pg_catalog,
--      public` and writing `public.timeline_entries` closes that vector.
--
--   2. Companion to the init-script change that removed
--      hr_dashboard_function_owner. The function stays owned by the
--      migration role; it works correctly because the migration role
--      has the timeline_entries_migration_select policy (granted in
--      005) which lets it SELECT the table. The function is therefore
--      not bypassing RLS via BYPASSRLS — it's reading through a
--      permissive policy. Defense-in-depth via BYPASSRLS is deferred
--      until a privileged-bootstrap path exists.
--
-- Note (forward-only history): 006 was edited in step 5.6 to drop the
-- AUTHORIZATION clause on CREATE SCHEMA so the migration succeeds
-- without the function_owner role. This is a deliberate local-only
-- edit; no production deployments exist, and the DB is reset before
-- replay. Future iterations should NOT edit committed migrations.

-- The visibility_grants INSERT policy from 006 references the function;
-- drop it first so the function can be replaced, then re-create with the
-- same shape.
DROP POLICY visibility_grants_app_insert ON visibility_grants;

DROP FUNCTION policy_helpers.is_authored_by_current_actor(uuid);

CREATE FUNCTION policy_helpers.is_authored_by_current_actor(p_record_id uuid)
RETURNS boolean
LANGUAGE sql
SECURITY DEFINER
STABLE
SET search_path = pg_catalog, public
AS $$
    SELECT EXISTS (
        SELECT 1 FROM public.timeline_entries
        WHERE id = p_record_id
          AND author_id::text = current_setting('app.actor_id', true)
    );
$$;

REVOKE ALL ON FUNCTION policy_helpers.is_authored_by_current_actor(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION policy_helpers.is_authored_by_current_actor(uuid)
    TO hr_dashboard_app;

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
