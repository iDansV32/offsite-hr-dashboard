-- 039_security_definer_search_path.sql
-- M5.x PR B — pin search_path on every SECURITY DEFINER helper.
--
-- Background:
--   The first SECURITY DEFINER helper that landed in the schema
--   (policy_helpers.is_authored_by_current_actor in migration
--   007) was correctly declared with
--       SET search_path = pg_catalog, public
--   so that unqualified table references inside the function
--   body resolve in the canonical public schema regardless of
--   the caller's search_path. Without that pin, any role with
--   CREATE on a schema earlier in the search_path can shadow
--   public.people / public.person_capabilities / etc., causing
--   SECURITY DEFINER helpers called from RLS policies to consult
--   attacker-controlled tables and either bypass RLS gates or
--   forge authorization decisions.
--
--   That precedent was not carried forward. Migrations 026 /
--   029 / 034 / 036 introduced eight further SECURITY DEFINER
--   helpers without pinning search_path:
--     * m4_client_org_visible_to_contractor      (026)
--     * m4_event_visible_to_contractor           (026)
--     * person_profiles_write_history            (029, trigger)
--     * m5_actor_is_active_admin                 (034)
--     * m5_actor_has_active_capability           (034)
--     * invites_lookup_by_token_digest           (036)
--     * invites_lookup_pending_by_email          (036)
--     * invites_mark_seen                        (036)
--
--   See Doc 2 (threat model) v1.3 "(M5.x PR B)" abuse paths and
--   Doc 3 (fixture matrix) v2.4 changelog for the binding
--   contract.
--
-- This migration:
--   * Uses ALTER FUNCTION ... SET search_path = pg_catalog, public
--     to add the proconfig setting WITHOUT touching the function
--     body. No CREATE OR REPLACE is used because re-declaring the
--     body would re-introduce drift risk between this migration
--     and the eight source-of-truth migrations. The proconfig
--     entry is the only change.
--
-- Durable invariant:
--   The Go-level test TestSecurityDefinerFunctionsPinSearchPath
--   queries pg_proc + unnest(proconfig) and fails the build if
--   any prosecdef=true function in a non-system schema lacks a
--   search_path= entry. Future SECURITY DEFINER functions must
--   pin search_path at creation or the next CI run fails. This
--   is the durable mitigation; this migration is the one-shot
--   catch-up.
--
-- Reversible:
--   `ALTER FUNCTION name(args) RESET search_path` reverts each
--   helper to caller-search-path resolution. The invariant test
--   would then immediately fail, which is the correct posture:
--   reverting this migration without disabling the lint is a
--   loud signal.

BEGIN;

ALTER FUNCTION public.m4_client_org_visible_to_contractor(target_org_id uuid, target_contractor_id uuid)
    SET search_path = pg_catalog, public;

ALTER FUNCTION public.m4_event_visible_to_contractor(target_event_id uuid, target_contractor_id uuid)
    SET search_path = pg_catalog, public;

ALTER FUNCTION public.person_profiles_write_history()
    SET search_path = pg_catalog, public;

ALTER FUNCTION public.m5_actor_is_active_admin(p_actor_id uuid)
    SET search_path = pg_catalog, public;

ALTER FUNCTION public.m5_actor_has_active_capability(p_actor_id uuid, p_capability text)
    SET search_path = pg_catalog, public;

ALTER FUNCTION public.invites_lookup_by_token_digest(p_token_digest bytea)
    SET search_path = pg_catalog, public;

ALTER FUNCTION public.invites_lookup_pending_by_email(p_email text)
    SET search_path = pg_catalog, public;

ALTER FUNCTION public.invites_mark_seen(p_token_digest bytea)
    SET search_path = pg_catalog, public;

COMMIT;
