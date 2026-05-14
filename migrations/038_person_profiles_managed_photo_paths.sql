-- 038_person_profiles_managed_photo_paths.sql
-- M5.x profile photos slice 1 — extend the profile_photo_url
-- CHECK so first-party managed-upload paths are allowed in
-- addition to the existing HTTPS-shape allowlist.
--
-- Background:
--   Migration 029 added person_profiles_photo_url_https which
--   pinned profile_photo_url to NULL | '' | 'https://%'.  The
--   service-level allowlist in internal/profiles/photo_url.go
--   further restricts the host to gravatar.com /
--   googleusercontent.com / offsite.com.  That was correct for
--   the URL-paste path; it blocks first-party managed uploads.
--
-- This migration:
--   * Drops person_profiles_photo_url_https.
--   * Adds person_profiles_photo_url_shape which permits:
--       - NULL  (default)
--       - ''    (cleared)
--       - 'https://...'                   (URL-paste path)
--       - '/api/profile-photos/...'       (managed upload path)
--
-- The managed-path branch is the authenticated GET serving
-- route added in slice 2 (POST /api/me/profile/photo writes the
-- row, GET /api/profile-photos/{personId}/{filename} serves the
-- bytes).  The path shape is enforced at the service layer
-- (internal/profiles/photo_url.go) — the DB CHECK is the floor.
--
-- Reversible: dropping the new CHECK and re-adding the old one
-- works because the only new rows it would reject are
-- managed-path values which can be NULL'd from the row first.

BEGIN;

ALTER TABLE person_profiles
    DROP CONSTRAINT person_profiles_photo_url_https;

ALTER TABLE person_profiles
    ADD CONSTRAINT person_profiles_photo_url_shape CHECK (
        profile_photo_url IS NULL
        OR profile_photo_url = ''
        OR profile_photo_url LIKE 'https://%'
        OR profile_photo_url LIKE '/api/profile-photos/%'
    );

COMMENT ON CONSTRAINT person_profiles_photo_url_shape ON person_profiles IS
'M5.x slice 1 — replaces person_profiles_photo_url_https.  Permits NULL / empty / https:// / /api/profile-photos/ paths.  Service layer (internal/profiles/photo_url.go) enforces the tighter shape — DB CHECK is the floor.';

COMMIT;
