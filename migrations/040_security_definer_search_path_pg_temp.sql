-- 040_security_definer_search_path_pg_temp.sql
-- M5.x PR B revision — fix incomplete search_path on every
-- SECURITY DEFINER helper.
--
-- Background (review finding, P1):
--   Migration 039 pinned every SECURITY DEFINER helper to
--       SET search_path = pg_catalog, public
--   matching the convention from migration 007's
--   policy_helpers.is_authored_by_current_actor. That convention
--   was itself incomplete: when pg_temp is NOT mentioned in the
--   path, Postgres implicitly searches the caller's temporary
--   schema FIRST, ahead of every listed entry. From the
--   Postgres documentation:
--
--     "If pg_temp is not listed in the path, it is implicitly
--      searched ahead of search_path's schemas. The search is
--      not done if pg_temp is explicitly present."
--
--   For SECURITY DEFINER functions, the implicit-first behaviour
--   is the bug: any role with TEMP privilege on the database
--   (default for every role unless explicitly revoked) can
--   CREATE TEMP TABLE people / events / etc. and shadow the
--   public tables the helpers reference unqualified. The
--   helpers then consult attacker-controlled rows.
--
--   `pg_catalog, public` therefore reduces — but does NOT
--   eliminate — the shadowing surface. The defended shape is
--       SET search_path = pg_catalog, public, pg_temp
--   which forces pg_temp to be searched LAST.
--
-- This migration:
--   * Re-ALTERs every existing SECURITY DEFINER helper in user
--     schemas (8 from migration 039 + 1 from migration 007) to
--     the correct shape `pg_catalog, public, pg_temp`. Body
--     untouched — proconfig setting only.
--
-- Durable invariant:
--   TestSecurityDefinerFunctionsPinSearchPath now requires the
--   proconfig entry to (a) start with `search_path=` AND
--   (b) contain `pg_temp`. The migration-007 convention is no
--   longer sufficient; the lint enforces the corrected shape on
--   all future SECURITY DEFINER functions.
--
-- Why a NEW migration instead of rewriting 039:
--   The migration runner skips by version-name match without
--   checksums. Rewriting 039 in place would leave any DB that
--   has already applied 039 in the half-pinned state until a
--   destructive db-reset. Adding 040 lets every environment
--   pick up the correction on the next `make migrate`. The
--   audit trail of "039 pinned to pg_catalog,public → 040
--   re-pinned with pg_temp explicit" is also a faithful record
--   of the post-review correction.

BEGIN;

-- The original migration-007 helper. Was pinned to
-- `pg_catalog, public`; needs `pg_temp` explicit.
ALTER FUNCTION policy_helpers.is_authored_by_current_actor(uuid)
    SET search_path = pg_catalog, public, pg_temp;

-- The eight helpers caught by migration 039.
ALTER FUNCTION public.m4_client_org_visible_to_contractor(target_org_id uuid, target_contractor_id uuid)
    SET search_path = pg_catalog, public, pg_temp;

ALTER FUNCTION public.m4_event_visible_to_contractor(target_event_id uuid, target_contractor_id uuid)
    SET search_path = pg_catalog, public, pg_temp;

ALTER FUNCTION public.person_profiles_write_history()
    SET search_path = pg_catalog, public, pg_temp;

ALTER FUNCTION public.m5_actor_is_active_admin(p_actor_id uuid)
    SET search_path = pg_catalog, public, pg_temp;

ALTER FUNCTION public.m5_actor_has_active_capability(p_actor_id uuid, p_capability text)
    SET search_path = pg_catalog, public, pg_temp;

ALTER FUNCTION public.invites_lookup_by_token_digest(p_token_digest bytea)
    SET search_path = pg_catalog, public, pg_temp;

ALTER FUNCTION public.invites_lookup_pending_by_email(p_email text)
    SET search_path = pg_catalog, public, pg_temp;

ALTER FUNCTION public.invites_mark_seen(p_token_digest bytea)
    SET search_path = pg_catalog, public, pg_temp;

COMMIT;
