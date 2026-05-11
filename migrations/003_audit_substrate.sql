-- 003_audit_substrate.sql
-- Audit substrate: read_authorization_decisions and read_delivery_results,
-- in a dedicated `audit` schema owned by hr_dashboard_audit. Plus the
-- audit_decision and audit_outcome enums from Doc 3.
--
-- Properties enforced at the schema layer:
--   * Append-only. App role has INSERT only — no SELECT, UPDATE, or DELETE
--     grant. No UPDATE/DELETE policies on either table. Even the audit role
--     (the owner) is bound by FORCE RLS without an UPDATE/DELETE policy.
--   * Forge-proof. The INSERT policy compares the row's actor_id,
--     request_id, and purpose_name against the connection's
--     transaction-scoped settings. An app role connection cannot write
--     audit rows claiming a different actor or request.
--   * Terminal-delivery invariant. The unique index on request_id in
--     read_delivery_results enforces "at most one terminal delivery per
--     authorized request" at the database layer, not just by application
--     convention.
--   * Namespace separation. Audit data lives in `audit` schema, distinct
--     from `public` where personnel tables live. App role gets USAGE on
--     audit schema plus INSERT on specific tables; no broader access.
--
-- Ownership: the audit schema and its tables are owned by
-- hr_dashboard_audit, distinct from the schema-owning
-- hr_dashboard_migration. The migration role is GRANTed membership in
-- audit role so it can manage objects and read them in tests, but the
-- visible owner is audit.

GRANT hr_dashboard_audit TO hr_dashboard_migration;

CREATE SCHEMA audit AUTHORIZATION hr_dashboard_audit;

-- App role needs USAGE on the schema to reference objects inside it.
-- Without USAGE, even table-level INSERT grants are unusable.
GRANT USAGE ON SCHEMA audit TO hr_dashboard_app;

-- ----------------------------------------------------------------------------
-- Canonical decision and outcome enums (from Doc 3)
-- ----------------------------------------------------------------------------
CREATE TYPE audit.audit_decision AS ENUM (
    'allow',
    'allow_redacted',
    'allow_break_glass',
    'allow_redacted_break_glass',
    'allow_subject_audit_view',
    'deny_no_grant',
    'deny_inactive_auth',
    'deny_no_break_glass',
    'deny_break_glass_read_only',
    'deny_purpose_invalid_for_kind',
    'deny_policy_review_required',
    'deny_consent_missing'
);

CREATE TYPE audit.audit_outcome AS ENUM (
    'delivered', 'failed', 'partial', 'timeout', 'cancelled'
);

-- ----------------------------------------------------------------------------
-- audit.read_authorization_decisions
-- ----------------------------------------------------------------------------
-- One row per access attempt, recorded BEFORE any data is fetched. Commits
-- in its own short transaction so the row survives any failure in the read
-- path that follows. Denied reads have only this row; allowed reads have
-- this row plus a matching delivery row.
CREATE TABLE audit.read_authorization_decisions (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    request_id        UUID NOT NULL,
    actor_id          UUID NOT NULL REFERENCES public.people(id),
    purpose_name      TEXT NOT NULL REFERENCES public.purposes(name),
    record_type       public.record_type NOT NULL,
    record_id         UUID NOT NULL,
    subject_person_id UUID REFERENCES public.people(id),
    decision          audit.audit_decision NOT NULL,
    justification     TEXT,
    retention_class   TEXT NOT NULL DEFAULT 'standard',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX read_authz_request_id
    ON audit.read_authorization_decisions (request_id);
CREATE INDEX read_authz_actor
    ON audit.read_authorization_decisions (actor_id);
CREATE INDEX read_authz_subject
    ON audit.read_authorization_decisions (subject_person_id)
    WHERE subject_person_id IS NOT NULL;
CREATE INDEX read_authz_created
    ON audit.read_authorization_decisions (created_at);

-- ----------------------------------------------------------------------------
-- audit.read_delivery_results
-- ----------------------------------------------------------------------------
-- One row per allowed read attempt, recorded AFTER the retrieval completes
-- or fails. The unique index on request_id is the terminal-delivery
-- invariant.
CREATE TABLE audit.read_delivery_results (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    request_id        UUID NOT NULL,
    actor_id          UUID NOT NULL REFERENCES public.people(id),
    purpose_name      TEXT NOT NULL REFERENCES public.purposes(name),
    subject_person_id UUID REFERENCES public.people(id),
    outcome           audit.audit_outcome NOT NULL,
    detail            TEXT,
    retention_class   TEXT NOT NULL DEFAULT 'standard',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX read_delivery_one_per_request
    ON audit.read_delivery_results (request_id);
CREATE INDEX read_delivery_actor
    ON audit.read_delivery_results (actor_id);
CREATE INDEX read_delivery_subject
    ON audit.read_delivery_results (subject_person_id)
    WHERE subject_person_id IS NOT NULL;
CREATE INDEX read_delivery_created
    ON audit.read_delivery_results (created_at);

-- ----------------------------------------------------------------------------
-- Policies and grants
-- ----------------------------------------------------------------------------
-- INSERT: app role can write audit rows only if they match the actor
-- context bound on the connection. The comparison uses ::text to avoid
-- runtime cast failures when context vars are empty strings; an empty
-- string never equals a UUID's canonical text form, so missing context
-- correctly fails the policy check.
CREATE POLICY read_authz_insert ON audit.read_authorization_decisions
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        actor_id::text   = current_setting('app.actor_id', true)
        AND request_id::text = current_setting('app.request_id', true)
        AND purpose_name    = current_setting('app.purpose', true)
    );

CREATE POLICY read_delivery_insert ON audit.read_delivery_results
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        actor_id::text   = current_setting('app.actor_id', true)
        AND request_id::text = current_setting('app.request_id', true)
        AND purpose_name    = current_setting('app.purpose', true)
    );

-- SELECT: audit role and its members. Migration role inherits this via
-- the GRANT above. Subject-scoped audit views (Later) will get their own
-- narrower policy.
CREATE POLICY read_authz_select ON audit.read_authorization_decisions
    FOR SELECT TO hr_dashboard_audit
    USING (true);

CREATE POLICY read_delivery_select ON audit.read_delivery_results
    FOR SELECT TO hr_dashboard_audit
    USING (true);

-- No UPDATE or DELETE policy on either table. Combined with FORCE RLS,
-- this denies UPDATE and DELETE for every role including the owner —
-- audit is append-only at the database layer, not just by privilege.

GRANT INSERT ON audit.read_authorization_decisions TO hr_dashboard_app;
GRANT INSERT ON audit.read_delivery_results        TO hr_dashboard_app;

ALTER TABLE audit.read_authorization_decisions ENABLE ROW LEVEL SECURITY;
ALTER TABLE audit.read_authorization_decisions FORCE ROW LEVEL SECURITY;
ALTER TABLE audit.read_delivery_results        ENABLE ROW LEVEL SECURITY;
ALTER TABLE audit.read_delivery_results        FORCE ROW LEVEL SECURITY;
