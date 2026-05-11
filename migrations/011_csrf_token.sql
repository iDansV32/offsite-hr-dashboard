-- 011_csrf_token.sql
-- M2.0b: per-session CSRF token.
--
-- The browser holds the opaque session token in an HttpOnly cookie;
-- the CSRF token is read by the front-end via /api/me and attached
-- as X-CSRF-Token on state-changing requests. RequireCSRFForWrites
-- middleware compares the header to this column.
--
-- Stored in plaintext (not hashed): a DB leak that exposes session
-- token_hash already exposes the matching session. The CSRF token is
-- a same-row companion value; hashing it adds no defence-in-depth
-- here.

ALTER TABLE sessions
    ADD COLUMN csrf_token TEXT;

-- Backfill any pre-existing rows so the NOT NULL we'll add below holds.
-- New deploys have no rows; existing local-dev sessions get a fresh
-- token. The next /api/me call will pick it up.
UPDATE sessions
SET csrf_token = encode(gen_random_bytes(32), 'base64')
WHERE csrf_token IS NULL;

ALTER TABLE sessions
    ALTER COLUMN csrf_token SET NOT NULL;
