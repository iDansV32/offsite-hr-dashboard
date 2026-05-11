-- 009_redaction_request_flow.sql
-- Step 7.1: redaction-request flow.
--
-- A lead can submit a redaction request on a coaching note they have
-- visibility on; the request lives as a pending intent until a
-- policy_owner actions it via RedactCoachingNote with the request_id.
-- Two append-only tables: `redaction_requests` (submissions) and
-- `redaction_request_resolutions` (policy-owner decisions). A request
-- is "pending" iff no resolution row exists for it. The resolution
-- table's UNIQUE constraint on request_id makes double-resolution
-- impossible at the DB layer.
--
-- Design points worth pinning here:
--   * No consent check on submission. Redaction is a safety/correction
--     action on an existing visible note, not new coaching-note
--     collection. Gating on consent would trap problematic records
--     behind a revoked-consent state.
--   * Justification is encrypted at rest via the same pgcrypto key as
--     note bodies (HR_COACHING_NOTE_KEY for M1). Separate keys for
--     bodies vs justifications is a future hardening item — would
--     allow distinct rotation policies.
--   * Reason category is canonical (enum) and visible; detailed
--     justification is encrypted and never displayed on the
--     v0.5 lead UI's tombstone. The category is what surfaces.
--
-- Doc 3 amendments tracked here (written amendments by definition,
-- since each new enum value/purpose is a code-level commitment):
--   * audit_decision: + deny_already_pending, + deny_already_redacted
--   * purposes: + request_redaction

-- ----------------------------------------------------------------------------
-- New audit decision codes
-- ----------------------------------------------------------------------------
ALTER TYPE audit.audit_decision ADD VALUE 'deny_already_pending';
ALTER TYPE audit.audit_decision ADD VALUE 'deny_already_redacted';

-- ----------------------------------------------------------------------------
-- New purpose for the redaction-request flow
-- ----------------------------------------------------------------------------
INSERT INTO purposes (name, description) VALUES
    ('request_redaction', 'Lead submits a redaction request on a visible coaching note for policy review');

-- ----------------------------------------------------------------------------
-- Domain types
-- ----------------------------------------------------------------------------
CREATE TYPE redaction_reason_category AS ENUM (
    'inaccurate',
    'inappropriate',
    'subject_request',
    'policy_correction',
    'other'
);

CREATE TYPE redaction_resolution_outcome AS ENUM (
    'redacted',
    'rejected'
);

-- ----------------------------------------------------------------------------
-- redaction_requests
-- ----------------------------------------------------------------------------
-- Submission record. Append-only — no UPDATE or DELETE policies, ever.
-- "Pending" status is derived from the absence of a matching
-- redaction_request_resolutions row.
CREATE TABLE redaction_requests (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    timeline_entry_id UUID NOT NULL REFERENCES timeline_entries(id),
    requested_by      UUID NOT NULL REFERENCES people(id),
    requested_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    reason_category   redaction_reason_category NOT NULL,
    justification     BYTEA,
    retention_class   TEXT NOT NULL DEFAULT 'standard',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    redacted_at       TIMESTAMPTZ,
    redacted_by       UUID REFERENCES people(id),

    CONSTRAINT redaction_requests_redaction_completeness CHECK (
        (redacted_at IS NULL AND redacted_by IS NULL)
        OR (redacted_at IS NOT NULL AND redacted_by IS NOT NULL)
    )
);

CREATE INDEX redaction_requests_timeline_entry ON redaction_requests (timeline_entry_id);
CREATE INDEX redaction_requests_requested_by   ON redaction_requests (requested_by);
CREATE INDEX redaction_requests_created        ON redaction_requests (created_at);

-- ----------------------------------------------------------------------------
-- redaction_request_resolutions
-- ----------------------------------------------------------------------------
-- Decision record. Append-only. UNIQUE on request_id means at most one
-- resolution per request — double-resolution fails at the DB layer.
CREATE TABLE redaction_request_resolutions (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    request_id      UUID NOT NULL UNIQUE REFERENCES redaction_requests(id),
    resolved_by     UUID NOT NULL REFERENCES people(id),
    resolved_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    outcome         redaction_resolution_outcome NOT NULL,
    detail          TEXT,
    retention_class TEXT NOT NULL DEFAULT 'standard',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX redaction_request_resolutions_request ON redaction_request_resolutions (request_id);
CREATE INDEX redaction_request_resolutions_resolved_by ON redaction_request_resolutions (resolved_by);

-- ----------------------------------------------------------------------------
-- Policies — redaction_requests
-- ----------------------------------------------------------------------------
-- SELECT: lead sees their own submissions; policy_owner sees all
-- requests during the note_redact purpose (so the policy-owner action
-- can find the request to resolve).
CREATE POLICY redaction_requests_app_select ON redaction_requests
    FOR SELECT TO hr_dashboard_app
    USING (
        requested_by::text = current_setting('app.actor_id', true)
        OR (
            current_setting('app.purpose', true) = 'note_redact'
            AND EXISTS (
                SELECT 1 FROM people
                WHERE id::text = current_setting('app.actor_id', true)
                  AND role = 'policy_owner'
                  AND auth_active = true
            )
        )
    );

-- INSERT: only by the lead themselves, during request_redaction purpose,
-- and only for a record they have an active visibility grant on. The
-- consent check is deliberately absent — redaction is a safety/correction
-- action, not new collection.
CREATE POLICY redaction_requests_app_insert ON redaction_requests
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        requested_by::text = current_setting('app.actor_id', true)
        AND current_setting('app.purpose', true) = 'request_redaction'
        AND EXISTS (
            SELECT 1 FROM visibility_grants vg
            WHERE vg.record_type = 'coaching_note'
              AND vg.record_id = timeline_entry_id
              AND vg.grantee_person_id::text = current_setting('app.actor_id', true)
              AND vg.ended_at IS NULL
              AND vg.redacted_at IS NULL
        )
    );

-- Migration-scoped SELECT for tests (matches the pattern from prior steps).
CREATE POLICY redaction_requests_migration_select ON redaction_requests
    FOR SELECT TO hr_dashboard_migration USING (true);

GRANT SELECT, INSERT ON redaction_requests TO hr_dashboard_app;

ALTER TABLE redaction_requests ENABLE ROW LEVEL SECURITY;
ALTER TABLE redaction_requests FORCE ROW LEVEL SECURITY;

-- ----------------------------------------------------------------------------
-- Policies — redaction_request_resolutions
-- ----------------------------------------------------------------------------
-- SELECT: lead sees resolutions of their own requests (so the UI can
-- show "redacted" or "rejected" status); policy_owner sees all during
-- note_redact.
CREATE POLICY redaction_request_resolutions_app_select ON redaction_request_resolutions
    FOR SELECT TO hr_dashboard_app
    USING (
        EXISTS (
            SELECT 1 FROM redaction_requests rr
            WHERE rr.id = request_id
              AND rr.requested_by::text = current_setting('app.actor_id', true)
        )
        OR (
            current_setting('app.purpose', true) = 'note_redact'
            AND EXISTS (
                SELECT 1 FROM people
                WHERE id::text = current_setting('app.actor_id', true)
                  AND role = 'policy_owner'
                  AND auth_active = true
            )
        )
    );

-- INSERT: only policy_owner, during the note_redact purpose. Pairs with
-- the policy-owner UPDATE on timeline_entries from step 6 so a redaction
-- and its resolution land in the same transaction.
CREATE POLICY redaction_request_resolutions_app_insert ON redaction_request_resolutions
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        resolved_by::text = current_setting('app.actor_id', true)
        AND current_setting('app.purpose', true) = 'note_redact'
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'policy_owner'
              AND auth_active = true
        )
    );

CREATE POLICY redaction_request_resolutions_migration_select ON redaction_request_resolutions
    FOR SELECT TO hr_dashboard_migration USING (true);

GRANT SELECT, INSERT ON redaction_request_resolutions TO hr_dashboard_app;

ALTER TABLE redaction_request_resolutions ENABLE ROW LEVEL SECURITY;
ALTER TABLE redaction_request_resolutions FORCE ROW LEVEL SECURITY;
