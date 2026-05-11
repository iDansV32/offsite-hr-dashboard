-- 010_auth_substrate.sql
-- Step 8: server-side OAuth + session substrate.
--
-- Three new tables and one column addition. The shapes are constrained
-- by two amendments to the original SSO plan:
--
--   * The session cookie carries an opaque 256-bit random token; only
--     sha256(token) lives in the DB. If the database leaks, browser
--     sessions are not immediately replayable.
--   * OAuth flow state lives in its own table, not as "pending" rows
--     in `sessions`. Login state/nonce isn't an authenticated session.
--
-- Identity linking policy (enforced by the auth handlers, not the DB):
--   * Google sub is the stable identity key.
--   * On callback, require email_verified=true and the configured
--     Workspace domain when one is set.
--   * Look up person_identities by (provider, provider_subject).
--   * If absent, attempt one-time link by exact verified email to an
--     existing people row that has no existing google identity.
--   * If neither path matches: deny. People are never auto-created.

-- ----------------------------------------------------------------------------
-- email on people (for one-time link-by-email at first login)
-- ----------------------------------------------------------------------------
ALTER TABLE people ADD COLUMN email TEXT;
-- Partial unique index: enforce email uniqueness for non-redacted, non-null
-- rows. Allows multiple NULL emails (back-compat for seed data without
-- email) while still preventing duplicates among rows that do supply one.
CREATE UNIQUE INDEX people_email_unique
    ON people (lower(email))
    WHERE email IS NOT NULL AND redacted_at IS NULL;

-- ----------------------------------------------------------------------------
-- person_identities
-- ----------------------------------------------------------------------------
-- Maps an external identity provider's stable identifier to a local
-- person. Currently only 'google' is used. The `email` snapshot is
-- recorded at sign-in time; it can change in the provider and we don't
-- chase the change — provider_subject is the stable key.
CREATE TABLE person_identities (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    provider          TEXT NOT NULL,
    provider_subject  TEXT NOT NULL,
    person_id         UUID NOT NULL REFERENCES people(id),
    email             TEXT NOT NULL,
    email_verified    BOOLEAN NOT NULL,
    last_seen_at      TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    retention_class   TEXT NOT NULL DEFAULT 'standard',
    redacted_at       TIMESTAMPTZ,
    redacted_by       UUID REFERENCES people(id),

    CONSTRAINT person_identities_redaction_completeness CHECK (
        (redacted_at IS NULL AND redacted_by IS NULL)
        OR (redacted_at IS NOT NULL AND redacted_by IS NOT NULL)
    )
);

CREATE UNIQUE INDEX person_identities_provider_subject
    ON person_identities (provider, provider_subject)
    WHERE redacted_at IS NULL;
CREATE INDEX person_identities_person ON person_identities (person_id);

-- App role can SELECT/INSERT/UPDATE for the auth handlers. The auth
-- subsystem is the security boundary; RLS is permissive here.
CREATE POLICY person_identities_app_select ON person_identities
    FOR SELECT TO hr_dashboard_app USING (true);
CREATE POLICY person_identities_app_insert ON person_identities
    FOR INSERT TO hr_dashboard_app WITH CHECK (true);
CREATE POLICY person_identities_app_update ON person_identities
    FOR UPDATE TO hr_dashboard_app USING (true) WITH CHECK (true);
CREATE POLICY person_identities_migration_select ON person_identities
    FOR SELECT TO hr_dashboard_migration USING (true);

GRANT SELECT, INSERT, UPDATE ON person_identities TO hr_dashboard_app;

ALTER TABLE person_identities ENABLE ROW LEVEL SECURITY;
ALTER TABLE person_identities FORCE ROW LEVEL SECURITY;

-- ----------------------------------------------------------------------------
-- sessions
-- ----------------------------------------------------------------------------
-- A row exists per active browser session. The cookie carries an opaque
-- 256-bit random token; only sha256(token) is stored here. Lookups by
-- token are: SELECT ... WHERE token_hash = sha256($1) AND revoked_at
-- IS NULL AND NOW() < expires_at AND NOW() < absolute_expires_at.
--
-- Sliding 12-hour inactivity window (expires_at extended on each
-- authenticated request). Absolute 30-day ceiling (absolute_expires_at
-- not extended).
CREATE TABLE sessions (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    token_hash            BYTEA NOT NULL,
    person_id             UUID NOT NULL REFERENCES people(id),
    identity_id           UUID NOT NULL REFERENCES person_identities(id),
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at            TIMESTAMPTZ NOT NULL,
    absolute_expires_at   TIMESTAMPTZ NOT NULL,
    last_used_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at            TIMESTAMPTZ,
    user_agent            TEXT,
    retention_class       TEXT NOT NULL DEFAULT 'standard',

    CONSTRAINT sessions_expires_within_absolute CHECK (
        expires_at <= absolute_expires_at
    )
);

CREATE UNIQUE INDEX sessions_token_hash_active
    ON sessions (token_hash)
    WHERE revoked_at IS NULL;
CREATE INDEX sessions_person   ON sessions (person_id);
CREATE INDEX sessions_identity ON sessions (identity_id);
CREATE INDEX sessions_expiry   ON sessions (expires_at, absolute_expires_at);

CREATE POLICY sessions_app_select ON sessions
    FOR SELECT TO hr_dashboard_app USING (true);
CREATE POLICY sessions_app_insert ON sessions
    FOR INSERT TO hr_dashboard_app WITH CHECK (true);
CREATE POLICY sessions_app_update ON sessions
    FOR UPDATE TO hr_dashboard_app USING (true) WITH CHECK (true);
CREATE POLICY sessions_migration_select ON sessions
    FOR SELECT TO hr_dashboard_migration USING (true);

GRANT SELECT, INSERT, UPDATE ON sessions TO hr_dashboard_app;

ALTER TABLE sessions ENABLE ROW LEVEL SECURITY;
ALTER TABLE sessions FORCE ROW LEVEL SECURITY;

-- ----------------------------------------------------------------------------
-- oauth_states
-- ----------------------------------------------------------------------------
-- Short-TTL one-time-use rows for the in-flight OAuth callback. State
-- and nonce are stored as sha256 hashes (the raw values go in the
-- auth URL and the corresponding state cookie / ID-token nonce claim
-- respectively). After successful callback validation, used_at is set
-- and the row cannot be reused.
CREATE TABLE oauth_states (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    state_hash      BYTEA NOT NULL,
    nonce_hash      BYTEA NOT NULL,
    return_to       TEXT NOT NULL DEFAULT '/',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at      TIMESTAMPTZ NOT NULL,
    used_at         TIMESTAMPTZ,
    retention_class TEXT NOT NULL DEFAULT 'standard'
);

CREATE UNIQUE INDEX oauth_states_state_hash
    ON oauth_states (state_hash);
CREATE INDEX oauth_states_expires ON oauth_states (expires_at);

CREATE POLICY oauth_states_app_select ON oauth_states
    FOR SELECT TO hr_dashboard_app USING (true);
CREATE POLICY oauth_states_app_insert ON oauth_states
    FOR INSERT TO hr_dashboard_app WITH CHECK (true);
CREATE POLICY oauth_states_app_update ON oauth_states
    FOR UPDATE TO hr_dashboard_app USING (true) WITH CHECK (true);
CREATE POLICY oauth_states_migration_select ON oauth_states
    FOR SELECT TO hr_dashboard_migration USING (true);

GRANT SELECT, INSERT, UPDATE ON oauth_states TO hr_dashboard_app;

ALTER TABLE oauth_states ENABLE ROW LEVEL SECURITY;
ALTER TABLE oauth_states FORCE ROW LEVEL SECURITY;
