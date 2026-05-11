-- 005_coaching_note_substrate.sql
-- Coaching note substrate plus write-attempt audit, plus policies that
-- finally make the personnel tables usable by the app role.
--
-- What this migration adds:
--   * pgcrypto extension for body encryption
--   * timeline_entries (envelope, polymorphic across record kinds via `kind`)
--   * coaching_notes (payload, with encrypted body)
--   * audit.write_attempts (single-event audit for the write path; reads
--     stay on the two-event read_authorization/read_delivery model)
--   * SELECT policies on personnel tables for the app role
--   * SELECT/INSERT policies on timeline_entries, coaching_notes,
--     visibility_grants for the app role
--   * GRANTs to hr_dashboard_app
--   * FORCE RLS on timeline_entries, coaching_notes, and visibility_grants
--     (the tables with full app-side read+write paths now)
--
-- What this migration explicitly does NOT do:
--   * FORCE RLS on people/relationships/consents/purposes. Those tables
--     have no app-side write path yet; production onboarding will land
--     later. Until then, the migration role keeps the owner-bypass it
--     needs to seed and manage them. RLS is still ENABLE-d (from step 3),
--     so the app role's access is bounded by the SELECT policies below.
--   * Contractor read surfaces. Lead-only per v0.5. Policies are scoped
--     to leads via visibility_grants and the actor context.
--   * Note redaction path. Tombstoning exists in the schema but no app
--     write path for it yet.

CREATE EXTENSION IF NOT EXISTS pgcrypto;

-- ----------------------------------------------------------------------------
-- Domain types
-- ----------------------------------------------------------------------------

-- Kinds of records carried by the timeline_entries envelope. Extend via
-- ALTER TYPE in future migrations as new record kinds (pulse, packet,
-- draft) come online.
CREATE TYPE timeline_entry_kind AS ENUM ('coaching_note');

-- Coaching notes are either shared (visible to the subject in v1.0+) or
-- private (lead-private; subject access requires policy review).
CREATE TYPE coaching_note_kind AS ENUM ('shared', 'private');

-- ----------------------------------------------------------------------------
-- timeline_entries (envelope)
-- ----------------------------------------------------------------------------
-- The envelope table for all timeline records. Kind-specific data lives in
-- payload tables (coaching_notes, future: pulse_responses, etc.).
-- Corrections are timeline_entries with corrects_id set; they are new rows,
-- never mutations of the row being corrected (Doc 1 principle 5).
CREATE TABLE timeline_entries (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    kind               timeline_entry_kind NOT NULL,
    subject_person_id  UUID NOT NULL REFERENCES people(id),
    author_id          UUID NOT NULL REFERENCES people(id),
    corrects_id        UUID REFERENCES timeline_entries(id),
    retention_class    TEXT NOT NULL DEFAULT 'standard',
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    redacted_at        TIMESTAMPTZ,
    redacted_by        UUID REFERENCES people(id),

    CONSTRAINT timeline_entries_redaction_completeness CHECK (
        (redacted_at IS NULL AND redacted_by IS NULL)
        OR (redacted_at IS NOT NULL AND redacted_by IS NOT NULL)
    ),
    CONSTRAINT timeline_entries_no_self_correction CHECK (
        corrects_id IS NULL OR corrects_id <> id
    )
);

CREATE INDEX timeline_entries_subject  ON timeline_entries (subject_person_id);
CREATE INDEX timeline_entries_author   ON timeline_entries (author_id);
CREATE INDEX timeline_entries_corrects ON timeline_entries (corrects_id)
    WHERE corrects_id IS NOT NULL;

-- ----------------------------------------------------------------------------
-- coaching_notes (payload)
-- ----------------------------------------------------------------------------
-- Payload for kind='coaching_note' timeline entries. body is encrypted via
-- pgp_sym_encrypt(plaintext, key); the key is passed as a parameter at
-- query time and never appears in SQL text. Metadata (kind, timestamps,
-- author) stays cleartext so search, retention, and audit can operate on
-- it without decrypting.
CREATE TABLE coaching_notes (
    timeline_entry_id  UUID PRIMARY KEY REFERENCES timeline_entries(id),
    kind               coaching_note_kind NOT NULL,
    body               BYTEA NOT NULL
);

-- ----------------------------------------------------------------------------
-- audit.write_attempts
-- ----------------------------------------------------------------------------
-- Single-event audit for writes. Reads use the two-event read_authz +
-- read_delivery model because retrieval has async semantics (partial,
-- timeout, etc.); writes are atomic, so one row per attempt suffices.
--
-- Fields mirror read_authorization_decisions plus a write-specific
-- outcome. record_id is nullable: on deny, no record was created.
CREATE TYPE audit.write_outcome AS ENUM ('created', 'denied', 'create_failed');

CREATE TABLE audit.write_attempts (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    request_id         UUID NOT NULL UNIQUE,
    actor_id           UUID NOT NULL REFERENCES public.people(id),
    purpose_name       TEXT NOT NULL REFERENCES public.purposes(name),
    record_type        public.record_type NOT NULL,
    record_id          UUID,
    subject_person_id  UUID REFERENCES public.people(id),
    decision           audit.audit_decision NOT NULL,
    outcome            audit.write_outcome NOT NULL,
    justification      TEXT,
    detail             TEXT,
    retention_class    TEXT NOT NULL DEFAULT 'standard',
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT write_attempts_decision_outcome_consistency CHECK (
        -- Allow + created or create_failed (write attempted).
        -- Deny + denied (no write attempted).
        (decision::text LIKE 'allow%' AND outcome IN ('created', 'create_failed'))
        OR (decision::text LIKE 'deny%' AND outcome = 'denied')
    )
);

CREATE INDEX write_attempts_actor   ON audit.write_attempts (actor_id);
CREATE INDEX write_attempts_subject ON audit.write_attempts (subject_person_id)
    WHERE subject_person_id IS NOT NULL;
CREATE INDEX write_attempts_created ON audit.write_attempts (created_at);

ALTER TABLE audit.write_attempts OWNER TO hr_dashboard_audit;

CREATE POLICY write_attempts_insert ON audit.write_attempts
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        actor_id::text   = current_setting('app.actor_id', true)
        AND request_id::text = current_setting('app.request_id', true)
        AND purpose_name    = current_setting('app.purpose', true)
    );

CREATE POLICY write_attempts_select ON audit.write_attempts
    FOR SELECT TO hr_dashboard_audit USING (true);

GRANT INSERT ON audit.write_attempts TO hr_dashboard_app;

ALTER TABLE audit.write_attempts ENABLE ROW LEVEL SECURITY;
ALTER TABLE audit.write_attempts FORCE ROW LEVEL SECURITY;

-- ----------------------------------------------------------------------------
-- Personnel SELECT policies for the app role
-- ----------------------------------------------------------------------------
-- M1 lead-only. App role can SELECT all rows from these tables — the
-- substantive constraint on what an actor can do is enforced by
-- visibility_grants + consent checks, not by hiding personnel metadata.
-- Future hardening can scope these (e.g., a contractor only sees their
-- own consent rows) when the contractor surface ships.

CREATE POLICY people_app_select ON people
    FOR SELECT TO hr_dashboard_app USING (true);
GRANT SELECT ON people TO hr_dashboard_app;

CREATE POLICY relationships_app_select ON relationships
    FOR SELECT TO hr_dashboard_app USING (true);
GRANT SELECT ON relationships TO hr_dashboard_app;

CREATE POLICY consents_app_select ON consents
    FOR SELECT TO hr_dashboard_app USING (true);
GRANT SELECT ON consents TO hr_dashboard_app;

CREATE POLICY purposes_app_select ON purposes
    FOR SELECT TO hr_dashboard_app USING (true);
GRANT SELECT ON purposes TO hr_dashboard_app;

-- ----------------------------------------------------------------------------
-- visibility_grants policies (SELECT + INSERT for app role)
-- ----------------------------------------------------------------------------
-- App role can SELECT grants where it is the grantee — the policy that
-- gates timeline reads uses this. App role can INSERT grants where it is
-- the granter; this happens when WriteManualCoachingNote creates a note
-- and grants the author visibility over it.

CREATE POLICY visibility_grants_app_select ON visibility_grants
    FOR SELECT TO hr_dashboard_app
    USING (
        grantee_person_id::text = current_setting('app.actor_id', true)
    );

CREATE POLICY visibility_grants_app_insert ON visibility_grants
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        granted_by::text = current_setting('app.actor_id', true)
        AND ended_at IS NULL
        AND redacted_at IS NULL
    );

-- Migration-scoped SELECT for test/ops convenience (see timeline_entries).
CREATE POLICY visibility_grants_migration_select ON visibility_grants
    FOR SELECT TO hr_dashboard_migration USING (true);

GRANT SELECT, INSERT ON visibility_grants TO hr_dashboard_app;

ALTER TABLE visibility_grants FORCE ROW LEVEL SECURITY;

-- ----------------------------------------------------------------------------
-- timeline_entries policies
-- ----------------------------------------------------------------------------
-- SELECT: actor must have an active grant for this record. The policy
-- references visibility_grants via the actor context; the grants table
-- itself has its own SELECT policy that limits the actor to their own
-- grants, so a hostile policy probe can't enumerate other actors' rows.
--
-- INSERT: actor must be the author (no proxy writes), purpose must be
-- manual_coaching_note, and the subject must have active consent for
-- that purpose. Consent missing → policy fails → write blocked at the
-- DB layer (defense in depth; the app-side decider also pre-checks).

-- Author has implicit SELECT access to their own writes; this lets the
-- write path's coaching_notes INSERT and visibility_grants INSERT
-- reference the timeline_entry just inserted (same tx, no grant yet).
-- For non-authors, the grant table is the only path to visibility, so
-- "grants table is the source of truth" still holds for everyone else.
CREATE POLICY timeline_entries_app_select ON timeline_entries
    FOR SELECT TO hr_dashboard_app
    USING (
        author_id::text = current_setting('app.actor_id', true)
        OR EXISTS (
            SELECT 1
            FROM visibility_grants vg
            WHERE vg.record_type = 'coaching_note'
              AND vg.record_id = timeline_entries.id
              AND vg.grantee_person_id::text = current_setting('app.actor_id', true)
              AND vg.ended_at IS NULL
              AND vg.redacted_at IS NULL
        )
    );

CREATE POLICY timeline_entries_app_insert ON timeline_entries
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        author_id::text = current_setting('app.actor_id', true)
        AND current_setting('app.purpose', true) = 'manual_coaching_note'
        AND kind = 'coaching_note'
        AND EXISTS (
            SELECT 1
            FROM consents c
            WHERE c.person_id = timeline_entries.subject_person_id
              AND c.purpose_name = 'manual_coaching_note'
              AND c.revoked_at IS NULL
              AND c.redacted_at IS NULL
        )
    );

-- Migration-scoped policies for test/ops convenience. M1-only: lets the
-- migration role verify state in tests and apply manual redactions
-- before the redaction write path lands. Production should NOT rely on
-- the migration role for content access — its credentials are deployment-
-- level and short-lived. When the redaction app path ships, the UPDATE
-- policy can narrow to redaction columns only or be revoked entirely.
CREATE POLICY timeline_entries_migration_select ON timeline_entries
    FOR SELECT TO hr_dashboard_migration USING (true);
CREATE POLICY timeline_entries_migration_update ON timeline_entries
    FOR UPDATE TO hr_dashboard_migration USING (true) WITH CHECK (true);
GRANT UPDATE ON timeline_entries TO hr_dashboard_migration;

GRANT SELECT, INSERT ON timeline_entries TO hr_dashboard_app;

ALTER TABLE timeline_entries ENABLE ROW LEVEL SECURITY;
ALTER TABLE timeline_entries FORCE ROW LEVEL SECURITY;

-- ----------------------------------------------------------------------------
-- coaching_notes policies
-- ----------------------------------------------------------------------------
-- SELECT: piggyback on timeline_entries RLS. The EXISTS subquery joins
-- against timeline_entries, whose own RLS filters out rows the actor can't
-- see. So a coaching_notes SELECT can only return payloads whose envelope
-- is visible.
--
-- INSERT: the envelope must already exist (created earlier in the same
-- transaction by the app role) and the actor must be its author.

CREATE POLICY coaching_notes_app_select ON coaching_notes
    FOR SELECT TO hr_dashboard_app
    USING (
        EXISTS (
            SELECT 1 FROM timeline_entries te
            WHERE te.id = coaching_notes.timeline_entry_id
        )
    );

CREATE POLICY coaching_notes_app_insert ON coaching_notes
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM timeline_entries te
            WHERE te.id = coaching_notes.timeline_entry_id
              AND te.author_id::text = current_setting('app.actor_id', true)
        )
    );

-- Migration-scoped SELECT for test/ops convenience (see timeline_entries).
CREATE POLICY coaching_notes_migration_select ON coaching_notes
    FOR SELECT TO hr_dashboard_migration USING (true);

GRANT SELECT, INSERT ON coaching_notes TO hr_dashboard_app;

ALTER TABLE coaching_notes ENABLE ROW LEVEL SECURITY;
ALTER TABLE coaching_notes FORCE ROW LEVEL SECURITY;
