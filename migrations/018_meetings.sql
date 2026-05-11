-- 018_meetings.sql
-- M3.1a part 2 of 2: meeting_records, meeting_participants, RLS, and
-- the service principal row used by the Fireflies sync.
--
-- Design source: docs/M3.0-fireflies-design.md v1.1.
--
-- What this migration adds:
--   * meeting_type / meeting_mapping_status / meeting_availability enums
--   * meeting_records — one row per Fireflies meeting, idempotent by
--     fireflies_meeting_id. Metadata only; no AI-derived content. The
--     M3.1b migration will add encrypted summary + action_items columns.
--   * meeting_participants — one row per attendee email. The is_internal
--     flag captures the meeting-type classification input ("is this
--     email a known person in our DB?"); person_id links to that row
--     when matched.
--   * RLS so the sync service can upsert via the app role under
--     purpose=fireflies_ingest, leads can SELECT meetings for their
--     current contractors under purpose=meeting_view, and policy_owners
--     can review unassigned / ambiguous meetings under
--     purpose=meeting_intake_review.
--   * A canonical service principal person row, used as the
--     app.actor_id for every fireflies_ingest call.
--
-- What this migration explicitly does NOT do:
--   * Copy AI-derived content (summary, action items, sentiment,
--     keywords, transcript body). M3.1b adds those columns gated on
--     the M3.0a provider-posture CI check.
--   * Add a meeting redaction surface. The redacted_* columns are
--     present so future migrations can land an UPDATE policy without
--     a schema change, but the policy itself is deferred.
--   * Wire visibility_grants. Visibility for leads is derived from
--     the active relationships table (lead_id, contractor_id), not
--     from per-meeting grant rows. This mirrors how a lead's
--     timeline view of a contractor scopes by relationship.

-- ----------------------------------------------------------------------------
-- Domain enums
-- ----------------------------------------------------------------------------

CREATE TYPE meeting_type AS ENUM (
    'one_on_one',   -- 2 participants, one lead + one contractor (both in DB)
    'internal',     -- >2 participants, all internal (matched to a people row)
    'client_call',  -- at least one external participant (no matching people row)
    'unknown'       -- doesn't fit the rules (e.g., zero in-DB participants)
);

-- Status of mapping a Fireflies meeting to a contractor (subject) in our DB.
-- 'matched' rows expose to leads via RLS; 'ambiguous' / 'unmatched' rows
-- stay invisible to leads and surface to policy_owner under
-- purpose=meeting_intake_review for resolution.
CREATE TYPE meeting_mapping_status AS ENUM (
    'matched',
    'ambiguous',
    'unmatched'
);

-- Tracks Fireflies-side availability. 'unavailable' means the meeting
-- is no longer reachable in Fireflies (deleted, permission revoked,
-- transcript removed). The row stays for audit / provenance — the UI
-- hides it — and no copied content is ever surfaced again.
CREATE TYPE meeting_availability AS ENUM (
    'available',
    'unavailable'
);

-- ----------------------------------------------------------------------------
-- meeting_records
-- ----------------------------------------------------------------------------

CREATE TABLE meeting_records (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    -- Fireflies-side primary key. UNIQUE is the idempotency wall: the
    -- sync runs INSERT ... ON CONFLICT (fireflies_meeting_id) DO UPDATE
    -- to refresh last_seen_at and availability_status.
    fireflies_meeting_id  TEXT NOT NULL UNIQUE,

    -- NULL when mapping_status IN ('ambiguous','unmatched'). Lead-side
    -- RLS requires subject_person_id IS NOT NULL, so NULL-subject rows
    -- are invisible to leads.
    subject_person_id     UUID REFERENCES people(id),

    -- Cleartext metadata. Per design v1.1 §"Fields ingested — M3.1a":
    -- title, dateString (started_at), duration, organizer_email,
    -- transcript_url (fireflies_url), meeting_link.
    started_at            TIMESTAMPTZ NOT NULL,
    duration_minutes      INT,
    title                 TEXT NOT NULL,
    organizer_email       TEXT,
    -- Derived from meeting_attendees[] at ingest time; storing it here
    -- avoids a join on every list/detail read.
    organizer_name        TEXT,
    -- transcript_url — the Fireflies dashboard view of the meeting.
    -- This is the canonical "open in Fireflies" link used by the
    -- audited interstitial.
    fireflies_url         TEXT NOT NULL,
    -- meeting_link — the original conferencing URL (Zoom / Meet / etc.).
    -- Optional; older meetings may not have it.
    meeting_link          TEXT,

    -- Classification + availability tracking.
    meeting_type          meeting_type NOT NULL,
    mapping_status        meeting_mapping_status NOT NULL,
    availability_status   meeting_availability NOT NULL DEFAULT 'available',
    last_seen_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    unavailable_since     TIMESTAMPTZ,

    ingested_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    -- Independent redaction surface (mirrors notes + sources). The
    -- UPDATE policy that uses these columns is intentionally not in
    -- M3.1a; a later slice adds it.
    redacted_at           TIMESTAMPTZ,
    redacted_by           UUID REFERENCES people(id),
    redacted_reason       TEXT,
    retention_class       TEXT NOT NULL DEFAULT 'standard',

    CONSTRAINT meeting_records_redaction_completeness CHECK (
        (redacted_at IS NULL AND redacted_by IS NULL)
        OR (redacted_at IS NOT NULL AND redacted_by IS NOT NULL)
    ),
    -- subject_person_id IS NULL iff mapping_status indicates the
    -- meeting could not be uniquely assigned to a contractor.
    CONSTRAINT meeting_records_mapping_subject_consistency CHECK (
        (mapping_status = 'matched' AND subject_person_id IS NOT NULL)
        OR (mapping_status IN ('ambiguous','unmatched') AND subject_person_id IS NULL)
    ),
    -- unavailable_since is set iff availability_status='unavailable'.
    CONSTRAINT meeting_records_availability_timestamp_consistency CHECK (
        (availability_status = 'available' AND unavailable_since IS NULL)
        OR (availability_status = 'unavailable' AND unavailable_since IS NOT NULL)
    )
);

CREATE INDEX meeting_records_subject ON meeting_records (subject_person_id)
    WHERE subject_person_id IS NOT NULL;
CREATE INDEX meeting_records_started ON meeting_records (started_at);
CREATE INDEX meeting_records_mapping ON meeting_records (mapping_status);

-- ----------------------------------------------------------------------------
-- meeting_participants
-- ----------------------------------------------------------------------------
-- One row per (meeting, attendee email). is_internal is true iff the
-- email matched a people row at ingest time. person_id is the matched
-- row's id (NULL when is_internal=false).
--
-- Re-keyed by (meeting_record_id, email) so upserts on re-sync are a
-- single ON CONFLICT clause. The sync deletes-then-reinserts the
-- participant set for an updated meeting to handle attendee changes.

CREATE TABLE meeting_participants (
    meeting_record_id  UUID NOT NULL REFERENCES meeting_records(id),
    email              TEXT NOT NULL,
    display_name       TEXT,
    person_id          UUID REFERENCES people(id),
    is_internal        BOOLEAN NOT NULL,
    is_organizer       BOOLEAN NOT NULL DEFAULT false,
    PRIMARY KEY (meeting_record_id, email)
);

CREATE INDEX meeting_participants_person ON meeting_participants (person_id)
    WHERE person_id IS NOT NULL;

-- ----------------------------------------------------------------------------
-- Service principal seed
-- ----------------------------------------------------------------------------
-- Canonical sync identity. The deterministic UUID lets the sync CLI
-- hard-code the actor id (or read it from HR_FIREFLIES_SERVICE_ACTOR_ID
-- with this as the default) without needing a bootstrap step in prod.
--
-- identity_source='magic_link' is a placeholder — the service principal
-- never logs in via SSO. role='service' is the real differentiator;
-- the fireflies_ingest INSERT policy checks role='service' and rejects
-- everything else.

INSERT INTO people (id, role, display_name, identity_source, auth_active, email)
VALUES (
    '5e7e1ce0-0000-0000-0000-000000000001',
    'service',
    'Fireflies Sync Service',
    'magic_link',
    true,
    NULL
);

-- ----------------------------------------------------------------------------
-- RLS policies — meeting_records
-- ----------------------------------------------------------------------------
--
-- SELECT (lead): a lead can read any meeting whose subject is a
-- contractor they currently lead, under purpose=meeting_view. The
-- relationship-derived visibility model means leads do not need a
-- per-meeting visibility_grants row — they see meetings while the
-- relationship is active and stop seeing them when it ends.
--
-- SELECT (policy_owner): only under purpose=meeting_intake_review.
-- This is the surface that surfaces NULL-subject rows for manual
-- resolution. The policy lets policy_owner see ALL meeting records
-- (matched + ambiguous + unmatched) so they can also drop into a
-- specific meeting via direct id (future slice). M3.1a's UI only
-- exposes the unmatched/ambiguous list.
--
-- INSERT (service): only the service principal, under
-- purpose=fireflies_ingest, can write. The actor must have an active
-- people row with role='service'. The new row's redacted_* columns
-- must be empty and availability_status='available' (idempotency
-- updates flip these only via UPDATE).
--
-- UPDATE (service): the same actor + purpose can refresh
-- last_seen_at, mapping_status, availability_status, unavailable_since,
-- and the participant-set-driven derived columns (organizer_name,
-- meeting_type) on every sync. WITH CHECK forbids flipping
-- redacted_at via the sync — only a future redaction surface owns
-- that transition.

CREATE POLICY meeting_records_lead_select ON meeting_records
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'meeting_view'
        AND subject_person_id IS NOT NULL
        AND mapping_status = 'matched'
        AND availability_status = 'available'
        AND redacted_at IS NULL
        AND EXISTS (
            SELECT 1
            FROM relationships r
            JOIN people p ON p.id = r.lead_id
            WHERE r.lead_id::text = current_setting('app.actor_id', true)
              AND r.contractor_id = meeting_records.subject_person_id
              AND r.ended_at IS NULL
              AND r.redacted_at IS NULL
              AND p.role = 'lead'
              AND p.auth_active = true
        )
    );

CREATE POLICY meeting_records_policy_owner_select ON meeting_records
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'meeting_intake_review'
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'policy_owner'
              AND auth_active = true
        )
    );

CREATE POLICY meeting_records_service_select ON meeting_records
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'fireflies_ingest'
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'service'
              AND auth_active = true
        )
    );

CREATE POLICY meeting_records_service_insert ON meeting_records
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        current_setting('app.purpose', true) = 'fireflies_ingest'
        AND redacted_at IS NULL
        AND redacted_by IS NULL
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'service'
              AND auth_active = true
        )
    );

CREATE POLICY meeting_records_service_update ON meeting_records
    FOR UPDATE TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'fireflies_ingest'
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'service'
              AND auth_active = true
        )
    )
    WITH CHECK (
        current_setting('app.purpose', true) = 'fireflies_ingest'
        -- Sync never sets the redaction columns; only a future
        -- policy_owner redaction surface owns that transition.
        AND redacted_at IS NULL
        AND redacted_by IS NULL
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'service'
              AND auth_active = true
        )
    );

-- Migration-scoped policies for test/ops convenience (see source pattern
-- in migration 015). M1-style: lets the migration role inspect tables
-- and apply manual updates in tests / one-off ops.
CREATE POLICY meeting_records_migration_select ON meeting_records
    FOR SELECT TO hr_dashboard_migration USING (true);
CREATE POLICY meeting_records_migration_update ON meeting_records
    FOR UPDATE TO hr_dashboard_migration USING (true) WITH CHECK (true);

GRANT SELECT, INSERT, UPDATE ON meeting_records TO hr_dashboard_app;
GRANT UPDATE                 ON meeting_records TO hr_dashboard_migration;

ALTER TABLE meeting_records ENABLE ROW LEVEL SECURITY;
ALTER TABLE meeting_records FORCE ROW LEVEL SECURITY;

-- ----------------------------------------------------------------------------
-- RLS policies — meeting_participants
-- ----------------------------------------------------------------------------
--
-- Visibility piggybacks on the parent meeting_records row, via an
-- EXISTS subquery. This means anyone who can SELECT a meeting can
-- SELECT its participants, and no participant is visible without
-- its meeting being visible too. No new visibility surface.
--
-- INSERT / DELETE: service principal under purpose=fireflies_ingest.
-- DELETE is needed because the sync handles attendee changes by
-- deleting the existing participant set for a meeting and reinserting.

CREATE POLICY meeting_participants_app_select ON meeting_participants
    FOR SELECT TO hr_dashboard_app
    USING (
        EXISTS (
            SELECT 1 FROM meeting_records mr
            WHERE mr.id = meeting_participants.meeting_record_id
        )
    );

CREATE POLICY meeting_participants_service_insert ON meeting_participants
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        current_setting('app.purpose', true) = 'fireflies_ingest'
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'service'
              AND auth_active = true
        )
    );

CREATE POLICY meeting_participants_service_delete ON meeting_participants
    FOR DELETE TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'fireflies_ingest'
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'service'
              AND auth_active = true
        )
    );

CREATE POLICY meeting_participants_migration_select ON meeting_participants
    FOR SELECT TO hr_dashboard_migration USING (true);

GRANT SELECT, INSERT, DELETE ON meeting_participants TO hr_dashboard_app;

ALTER TABLE meeting_participants ENABLE ROW LEVEL SECURITY;
ALTER TABLE meeting_participants FORCE ROW LEVEL SECURITY;
