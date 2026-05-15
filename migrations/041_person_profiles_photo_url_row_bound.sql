-- 041_person_profiles_photo_url_row_bound.sql
-- M5.x PR C — bind person_profiles.profile_photo_url to the row's
-- own person_id for managed-path URLs.
--
-- Background (Doc 2 threat model v1.4 "(M5.x PR C) plant-a-row
-- attack"):
--   Migration 038 (`person_profiles_photo_url_shape`) accepts any
--   `/api/profile-photos/%` path regardless of which row the URL
--   refers to. A SQL-injection elsewhere, an admin-tool bug, or a
--   faulty backfill could write a row where
--     person_profiles.person_id = X
--     profile_photo_url        = '/api/profile-photos/Y/<file>'
--   The runtime GET handler's defense-in-depth check on the
--   stored URL refuses to serve the file (so the bytes are not
--   leaked), but the DATABASE ROW is in an internally
--   inconsistent state. A future caller that trusts the column
--   without re-validating could leak it. The constraint should
--   structurally prevent the row from existing.
--
-- This migration:
--   * Drops `person_profiles_photo_url_shape`.
--   * Adds `person_profiles_photo_url_row_bound` with the
--     same external-URL + null/empty allowances, but the
--     managed-path branch is now bound to the row's own
--     `person_id`:
--       profile_photo_url LIKE '/api/profile-photos/' || person_id::text || '/%'
--   * Postgres evaluates this per-row at INSERT / UPDATE time,
--     so a row that points at another person's path is
--     rejected at write time. The LIKE operator with a
--     concatenated literal works as expected; `%` is the
--     trailing-wildcard for the filename segment.
--
-- Compatibility:
--   The service-level photo-URL validator at
--   internal/profiles/photo_url.go has always emitted paths in
--   the shape `/api/profile-photos/<person_id>/<filename>` where
--   <person_id> matches the writing actor's id (for self-edit)
--   or the subject's id (for managed uploads on behalf of
--   another). Existing rows in any environment that has applied
--   migrations 038 + the service layer satisfy the new CHECK.
--   The migration validates the new constraint on existing
--   rows when it lands; any row that doesn't match aborts the
--   migration loudly (stop-and-report trigger #3 — would need
--   backfill before retry). In a fresh-DB-from-zero run there
--   are no existing rows, so the validation is trivial.
--
-- Service layer + runtime handler:
--   internal/profiles/photo_url.go remains the tighter shape
--   gate (filename regex, single-segment path). The runtime GET
--   handler still does an exact match on the stored URL as
--   defense in depth. This migration adds the third layer: the
--   structural floor that no INSERT / UPDATE path can bypass.
--
-- Reversible:
--   `ALTER TABLE person_profiles DROP CONSTRAINT
--    person_profiles_photo_url_row_bound` and re-add the looser
--   `person_profiles_photo_url_shape` from migration 038 would
--   revert. Doing so would also fail the new `pg_constraint`
--   invariant test, which is the correct loud signal.

BEGIN;

ALTER TABLE person_profiles
    DROP CONSTRAINT person_profiles_photo_url_shape;

ALTER TABLE person_profiles
    ADD CONSTRAINT person_profiles_photo_url_row_bound CHECK (
        profile_photo_url IS NULL
        OR profile_photo_url = ''
        OR profile_photo_url LIKE 'https://%'
        OR profile_photo_url LIKE '/api/profile-photos/' || person_id::text || '/%'
    );

COMMENT ON CONSTRAINT person_profiles_photo_url_row_bound ON person_profiles IS
'M5.x PR C — replaces person_profiles_photo_url_shape. Permits NULL / empty / https:// / /api/profile-photos/<this row''s person_id>/<filename>. The managed-path branch is bound to the row''s own person_id so a plant-a-row write referencing another person''s path is rejected at INSERT / UPDATE time. Service layer (internal/profiles/photo_url.go) enforces the tighter shape — DB CHECK is the floor.';

COMMIT;
