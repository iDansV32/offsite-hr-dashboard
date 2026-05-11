-- 015_sources.sql
-- M2.3a: source attachment for coaching notes.
--
-- A "source" is a piece of evidence attached to a coaching note
-- (timeline_entry). Three kinds in v0.5:
--   * link        — external URL; cleartext.
--   * excerpt     — a quoted text fragment from somewhere; encrypted.
--   * observation — a direct observation by the author; encrypted.
--
-- File upload, transcript ranges, Fireflies integration, AI analysis,
-- bulk upload, and contractor-facing source views are explicitly out
-- of scope for M2.3 — schema is shaped not to preclude them.
--
-- Visibility model: a source is readable iff the parent timeline_entry
-- is readable. The SELECT policy below defers to timeline_entries'
-- existing grant + policy_owner-purpose RLS via an EXISTS, so adding
-- this table doesn't introduce a new visibility surface — it inherits
-- the one the coaching note already establishes.
--
-- Audit:
--   * source_view  — lead or policy_owner reads source content
--                    (body decrypted for excerpt/observation, or URL
--                    for link). One audit row pair per call.
--   * note_redact  — already exists; policy_owner uses it to redact a
--                    source (independent of the parent note redaction).

-- ----------------------------------------------------------------------------
-- record_type + purpose additions
-- ----------------------------------------------------------------------------
ALTER TYPE record_type ADD VALUE 'source';

INSERT INTO purposes (name, description) VALUES
    ('source_view', 'Lead or policy_owner reads a source attached to a coaching note');

-- ----------------------------------------------------------------------------
-- Domain enum
-- ----------------------------------------------------------------------------
CREATE TYPE source_kind AS ENUM ('link', 'excerpt', 'observation');

-- ----------------------------------------------------------------------------
-- sources
-- ----------------------------------------------------------------------------
CREATE TABLE sources (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    timeline_entry_id UUID NOT NULL REFERENCES timeline_entries(id),
    kind              source_kind NOT NULL,
    -- Cleartext metadata. label is a short author-supplied title used
    -- in the list view; surface for kind=link is "Q2 dashboard PR
    -- review", for kind=excerpt "From Notion doc", etc.
    label             TEXT,
    -- url is cleartext, used only when kind='link'. NOT encrypted —
    -- the URL itself is the audit target for /api/sources/{id}/open,
    -- and pgcrypto-encrypting it would block server-side redirect
    -- generation without doing a key fetch on every navigation.
    url               TEXT,
    -- body is encrypted with pgcrypto, populated only when
    -- kind in ('excerpt','observation'). Same key (HR_COACHING_NOTE_KEY)
    -- as note bodies and resolution notes for M1; per-purpose subkeys
    -- are on the post-M2 hardening list.
    body              BYTEA,
    author_id         UUID NOT NULL REFERENCES people(id),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    redacted_at       TIMESTAMPTZ,
    redacted_by       UUID REFERENCES people(id),
    redacted_reason   TEXT,
    retention_class   TEXT NOT NULL DEFAULT 'standard',

    -- Exactly one of (url) or (body) is populated, matching the kind.
    CONSTRAINT sources_kind_columns_consistency CHECK (
        (kind = 'link' AND url IS NOT NULL AND body IS NULL)
        OR (kind IN ('excerpt', 'observation') AND body IS NOT NULL AND url IS NULL)
    ),
    -- Same redaction-completeness pattern as timeline_entries.
    CONSTRAINT sources_redaction_completeness CHECK (
        (redacted_at IS NULL AND redacted_by IS NULL)
        OR (redacted_at IS NOT NULL AND redacted_by IS NOT NULL)
    )
);

CREATE INDEX sources_timeline_entry ON sources (timeline_entry_id);
CREATE INDEX sources_author         ON sources (author_id);
CREATE INDEX sources_created        ON sources (created_at);

-- ----------------------------------------------------------------------------
-- RLS policies
-- ----------------------------------------------------------------------------
-- SELECT: visible iff the parent timeline_entry is visible. The
-- EXISTS subquery re-enters the timeline_entries RLS, so all the
-- existing visibility rules apply transitively — grant-based for
-- leads (M1), and the policy_owner-under-note_redact escape hatch
-- from migration 008. No new visibility surface here.
CREATE POLICY sources_app_select ON sources
    FOR SELECT TO hr_dashboard_app
    USING (
        EXISTS (
            SELECT 1 FROM timeline_entries te
            WHERE te.id = sources.timeline_entry_id
        )
    );

-- INSERT: the lead author of the parent note can attach a source.
-- Same author identity check as on the parent timeline_entry. v0.5
-- restricts source attachment to the original note's author; a
-- future correction-style flow could let other authorised actors
-- add sources, but that needs its own policy decision first.
CREATE POLICY sources_app_insert ON sources
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        author_id::text = current_setting('app.actor_id', true)
        AND current_setting('app.purpose', true) = 'manual_coaching_note'
        AND EXISTS (
            SELECT 1 FROM timeline_entries te
            WHERE te.id = sources.timeline_entry_id
              AND te.author_id::text = current_setting('app.actor_id', true)
              AND te.redacted_at IS NULL
        )
    );

-- UPDATE: policy_owner under purpose=note_redact, mirroring the
-- existing timeline_entries policy_owner_update from migration 008.
-- Used to set redacted_at + redacted_by + redacted_reason on a
-- source. Note: source redaction is INDEPENDENT of the parent note's
-- redaction state — a source can be tombstoned while its parent
-- note remains visible, and vice versa.
CREATE POLICY sources_policy_owner_update ON sources
    FOR UPDATE TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'note_redact'
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'policy_owner'
              AND auth_active = true
        )
    )
    WITH CHECK (
        current_setting('app.purpose', true) = 'note_redact'
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'policy_owner'
              AND auth_active = true
        )
    );

CREATE POLICY sources_migration_select ON sources
    FOR SELECT TO hr_dashboard_migration USING (true);

GRANT SELECT, INSERT, UPDATE ON sources TO hr_dashboard_app;

ALTER TABLE sources ENABLE ROW LEVEL SECURITY;
ALTER TABLE sources FORCE ROW LEVEL SECURITY;
