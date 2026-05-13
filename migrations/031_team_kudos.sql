-- 031_team_kudos.sql
-- M4.1 slice B — Team / pod page substrate.
--
-- Lands the storage layer for the M4.1 team-page surfaces.
-- No service code, no HTTP handlers, no UI; slices C–F build
-- on top of this schema per the design doc's §12.
--
-- Two surface additions:
--
--   * `person_profiles.team_name` — nullable lead-editable
--     team display name. The team is identified on the wire
--     by the lead's `person_id` in v1 (an A1 convenience —
--     see docs/M4.1-team-pod-page-design.md §0 A1 for the
--     conceptual / technical split); when the lead has
--     filled in this column, the team header renders
--     "Dolphin Pod" instead of the default-derived
--     "Madison's Pod".
--
--   * `team_kudos_posts` — append-only-at-the-product-level
--     kudos thread storage. INSERTs are wide-open within the
--     team boundary; UPDATEs are TOMBSTONE-ONLY per the A2
--     binding (no body edits in v1). The DB enforces the
--     tombstone-only constraint at two layers: RLS for who
--     may UPDATE, plus a BEFORE-UPDATE trigger for which
--     columns may change.
--
--     The trigger is the load-bearing edit-window defense.
--     A2 defers PATCH/edit-body entirely — there is no
--     application code that should ever mutate body /
--     mentioned_person_id / created_at / author_id /
--     team_id / edited_at. The trigger rejects every such
--     mutation; the application code therefore can't
--     accidentally regress A2 without changing the DB
--     trigger too.
--
-- Bindings honoured here:
--
--   * A1 — `team_id = lead.person_id` is the v1 wire shape;
--     the column is plain UUID (not FK'd to a `teams`
--     table) so the future migration that introduces an
--     explicit teams table only needs to flip the FK
--     target.
--
--   * A2 — Tombstone-only UPDATE. The trigger refuses
--     mutations to body / mention / author / team /
--     created_at / edited_at; only the redacted_* triple
--     may change.
--
--   * A3 — Audit purposes registered: `team_view` (read
--     pair on the team page + standalone kudos thread
--     fetches), `team_kudos_write` (one row per
--     POST/DELETE).
--
-- Migration inventory at apply time: 030 is the latest
-- applied migration (M4.2 self-select fill-up); 031 lands
-- here additively with no destructive changes to existing
-- tables.

-- ============================================================
-- AUDIT WIRING — purposes + record_type
-- ============================================================
-- Same shape as migrations 015 (sources) / 026 (M4.3) /
-- 029 (M4.2): add the enum values, register the purpose
-- names, both in this single migration file. ALTER TYPE
-- ADD VALUE in PG 12+ is transactional as long as the new
-- value isn't referenced in the same statement; the
-- purposes INSERT below references neither enum.

ALTER TYPE record_type ADD VALUE IF NOT EXISTS 'team';
ALTER TYPE record_type ADD VALUE IF NOT EXISTS 'team_kudos_post';

INSERT INTO purposes (name, description) VALUES
    ('team_view',
     'Internal user reads their team page (roster + pulse + kudos thread); one audit row pair per fetch under record_type=team (M4.1 A3)'),
    ('team_kudos_write',
     'Internal user creates or tombstones a kudos post; one row per POST (outcome=created) or DELETE (outcome=redacted) under record_type=team_kudos_post (M4.1 A3)')
ON CONFLICT (name) DO NOTHING;

-- ============================================================
-- person_profiles.team_name
-- ============================================================
-- Single new column on the M4.2-owned person_profiles
-- table. The DB allows up to 80 chars; the M4.1 UI will
-- enforce a tighter 60-char ceiling per the design doc §2.2.1
-- but the DB cap is the floor.

ALTER TABLE person_profiles
    ADD COLUMN team_name TEXT;

ALTER TABLE person_profiles
    ADD CONSTRAINT ck_team_name_len
    CHECK (team_name IS NULL OR length(team_name) <= 80);

COMMENT ON COLUMN person_profiles.team_name IS
'M4.1 — Lead-editable display name for the team this person leads. NULL when unset (the team header renders the default-derived "{first name}''s Pod" string instead). Only meaningful when the row''s person is a lead; ignored when the row''s person is a contractor.';

-- ============================================================
-- team_kudos_posts
-- ============================================================
-- One row per kudos post. The team_id column carries the
-- lead's person_id in v1 (A1 binding); the FK target is
-- people(id) for the v1 schema and will flip to teams(id)
-- in a future migration if/when explicit teams land.
--
-- Tombstones are inlined on the row (`redacted_*` triple)
-- rather than living in a separate table. Mirrors M4.3's
-- event_ledger tombstone shape (rendered as `[redacted]`)
-- and M2's coaching_notes tombstone shape. No new pattern.

CREATE TABLE team_kudos_posts (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    -- team_id IS the lead's person_id at post time. A1
    -- pins this as a v1 convenience; the column TYPE is
    -- UUID so the future FK retarget is non-destructive.
    team_id              UUID NOT NULL REFERENCES people(id),
    author_id            UUID NOT NULL REFERENCES people(id),
    -- 1..1200 char body. UI cap is the same; DB CHECK is
    -- defense in depth.
    body                 TEXT NOT NULL
        CHECK (length(body) BETWEEN 1 AND 1200),
    -- Optional single mention. The service layer (slice D)
    -- validates the mentioned person is a current team
    -- member at post time; the DB only enforces the FK.
    mentioned_person_id  UUID REFERENCES people(id),
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Forward-compat column for a future post-v1 edit
    -- amendment (A2). v1 NEVER writes a non-NULL value;
    -- the BEFORE-UPDATE trigger below rejects any UPDATE
    -- that would set this to non-NULL.
    edited_at            TIMESTAMPTZ,
    -- Tombstone triple. Set together via the v1 DELETE
    -- handler (slice D); the trigger below permits this
    -- shape and only this shape on UPDATE.
    redacted_at          TIMESTAMPTZ,
    redacted_by          UUID REFERENCES people(id),
    redacted_reason      TEXT,

    -- Tombstone-completeness CHECK. Same shape as
    -- people / coaching_notes / person_profiles —
    -- redacted_at + redacted_by must be set together. We
    -- allow redacted_reason to be NULL even when
    -- redacted_at is set so the v1 DELETE handler can
    -- omit the reason when not specified (it will populate
    -- 'author_deleted' / 'lead_moderated' in code instead;
    -- the DB constraint covers the dual-NULL case for the
    -- pre-tombstone row).
    CONSTRAINT team_kudos_posts_redaction_completeness CHECK (
        (redacted_at IS NULL AND redacted_by IS NULL)
        OR (redacted_at IS NOT NULL AND redacted_by IS NOT NULL)
    )
);

CREATE INDEX team_kudos_team_time   ON team_kudos_posts (team_id, created_at DESC);
CREATE INDEX team_kudos_author      ON team_kudos_posts (author_id);
-- Partial index on the optional mention column — saves
-- space when most posts don't mention anyone.
CREATE INDEX team_kudos_mention
    ON team_kudos_posts (mentioned_person_id)
    WHERE mentioned_person_id IS NOT NULL;

COMMENT ON TABLE team_kudos_posts IS
'M4.1 — One row per team-page kudos post. team_id is the lead''s person_id in v1 (A1). UPDATEs are tombstone-only at the DB layer — the team_kudos_tombstone_only_trigger BEFORE UPDATE function rejects mutations to body / mention / author / team / created_at / edited_at. A2 defers PATCH/edit-body entirely; the trigger is the load-bearing defense. DELETE is forbidden by GRANT shape; removals are tombstones (redacted_at / redacted_by / redacted_reason).';

-- ============================================================
-- TRIGGER — tombstone-only UPDATE enforcement (A2 binding)
-- ============================================================
-- The engineering note from the slice-B prompt: RLS answers
-- "who can touch the row"; this trigger answers "which
-- columns may change."
--
-- The trigger refuses any UPDATE that:
--   1. Mutates body / mentioned_person_id / team_id /
--      author_id / created_at (the post's "what was said
--      and when" identity), OR
--   2. Sets edited_at to non-NULL (A2 forward-compat pin:
--      v1 must never light up the edit-at-time stamp).
--
-- Mutations to the redacted_* triple are the ONLY changes
-- the trigger permits. The redaction-completeness CHECK on
-- the table itself ensures (redacted_at, redacted_by) are
-- set together; the trigger doesn't repeat that gate.
--
-- The trigger does NOT discriminate by current_user — both
-- the app role and the migration role are subject to it.
-- Test fixtures that need to seed rows do so via INSERT
-- (where the trigger doesn't fire) rather than UPDATE.

CREATE OR REPLACE FUNCTION team_kudos_tombstone_only() RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    -- The post's identity fields are immutable. A2 binding.
    IF NEW.body IS DISTINCT FROM OLD.body THEN
        RAISE EXCEPTION 'M4.1 A2: team_kudos_posts.body is immutable; v1 supports tombstone-only UPDATE'
            USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.mentioned_person_id IS DISTINCT FROM OLD.mentioned_person_id THEN
        RAISE EXCEPTION 'M4.1 A2: team_kudos_posts.mentioned_person_id is immutable; v1 supports tombstone-only UPDATE'
            USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.team_id IS DISTINCT FROM OLD.team_id THEN
        RAISE EXCEPTION 'M4.1 A2: team_kudos_posts.team_id is immutable'
            USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.author_id IS DISTINCT FROM OLD.author_id THEN
        RAISE EXCEPTION 'M4.1 A2: team_kudos_posts.author_id is immutable'
            USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'M4.1 A2: team_kudos_posts.created_at is immutable'
            USING ERRCODE = 'check_violation';
    END IF;

    -- A2 forward-compat pin: v1 must never set edited_at.
    -- A future PATCH amendment will land its own trigger
    -- change that loosens this; until then, NEW.edited_at
    -- MUST stay NULL on every UPDATE.
    IF NEW.edited_at IS NOT NULL THEN
        RAISE EXCEPTION 'M4.1 A2: team_kudos_posts.edited_at must be NULL in v1 (PATCH/edit-body is deferred)'
            USING ERRCODE = 'check_violation';
    END IF;

    RETURN NEW;
END;
$$;

CREATE TRIGGER team_kudos_tombstone_only_trigger
    BEFORE UPDATE ON team_kudos_posts
    FOR EACH ROW EXECUTE FUNCTION team_kudos_tombstone_only();

REVOKE ALL ON FUNCTION team_kudos_tombstone_only() FROM PUBLIC;

-- ============================================================
-- ROW LEVEL SECURITY
-- ============================================================
-- Read predicate: actor is the team's lead (actor.id ==
-- team_id) OR actor has an active relationship as a
-- contractor on the team. Past contractors and strangers
-- see zero rows.
--
-- Insert predicate: same membership rule, AND author_id =
-- actor.id (the wire-supplied author is ignored; the service
-- always sets it to actor.id, and the RLS WITH CHECK is the
-- DB-side wall).
--
-- Update predicate: author tombstones own post any time;
-- lead tombstones any post in their team any time. The
-- "which columns may change" gate is the trigger above;
-- this RLS predicate is just "who can touch the row."

ALTER TABLE team_kudos_posts ENABLE ROW LEVEL SECURITY;
ALTER TABLE team_kudos_posts FORCE  ROW LEVEL SECURITY;

-- ----------------------------------------------------------------
-- App-role policies
-- ----------------------------------------------------------------

-- SELECT predicate accepts BOTH the read purpose
-- (team_view) and the write purpose (team_kudos_write).
-- The write purpose needs SELECT visibility too — PG's
-- RLS for UPDATE requires the row to satisfy both the
-- SELECT USING (so the UPDATE can find the row) AND the
-- UPDATE USING (so the actor can mutate it). A team_view-
-- only SELECT policy would block the write tx from
-- seeing its own target row.
--
-- Same shape as M4.2's migration 030 fill-up which
-- broadened person_profiles_self_select to accept
-- 'bio_view' OR 'bio_write' for the upsert load-back.
-- We do this in 031 directly (no separate fill-up
-- migration needed since 031 hasn't shipped yet).
CREATE POLICY team_kudos_select_member ON team_kudos_posts
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) IN ('team_view', 'team_kudos_write')
        AND (
            -- Actor is the team's lead.
            team_id::text = current_setting('app.actor_id', true)
            OR
            -- Actor is an active contractor on the team.
            EXISTS (
                SELECT 1 FROM relationships r
                WHERE r.lead_id = team_kudos_posts.team_id
                  AND r.contractor_id::text = current_setting('app.actor_id', true)
                  AND r.ended_at IS NULL
                  AND r.redacted_at IS NULL
            )
        )
    );

CREATE POLICY team_kudos_insert_member ON team_kudos_posts
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        current_setting('app.purpose', true) = 'team_kudos_write'
        AND author_id::text = current_setting('app.actor_id', true)
        AND (
            team_id::text = current_setting('app.actor_id', true)
            OR EXISTS (
                SELECT 1 FROM relationships r
                WHERE r.lead_id = team_kudos_posts.team_id
                  AND r.contractor_id::text = current_setting('app.actor_id', true)
                  AND r.ended_at IS NULL
                  AND r.redacted_at IS NULL
            )
        )
        -- A2 forward-compat pin at the INSERT layer too —
        -- the table default is NULL but a future caller
        -- could try to seed a non-NULL edited_at via
        -- INSERT. The trigger only fires on UPDATE; this
        -- WITH CHECK closes the INSERT-side hole.
        AND edited_at IS NULL
    );

-- UPDATE policy — author tombstones own row OR lead
-- tombstones any team row. The "which columns may change"
-- gate is the trigger; this policy enumerates "who."
CREATE POLICY team_kudos_update_tombstone ON team_kudos_posts
    FOR UPDATE TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'team_kudos_write'
        AND (
            -- Author tombstoning own post (any time).
            author_id::text = current_setting('app.actor_id', true)
            OR
            -- Team lead tombstoning any post in their team.
            team_id::text = current_setting('app.actor_id', true)
        )
    )
    WITH CHECK (
        current_setting('app.purpose', true) = 'team_kudos_write'
        AND (
            author_id::text = current_setting('app.actor_id', true)
            OR team_id::text = current_setting('app.actor_id', true)
        )
    );

-- No DELETE policy. The GRANT shape below also revokes
-- DELETE from the app role; tombstones are the only removal
-- path. Both layers guard the contract.

-- ----------------------------------------------------------------
-- Migration-role policies (test convenience)
-- ----------------------------------------------------------------
-- Same shape as 026 / 029: SELECT + INSERT + UPDATE + DELETE
-- for the migration role so test fixtures can seed rows and
-- clean them up between runs. The tombstone-only trigger
-- still fires for migration-role UPDATEs — tests use INSERT
-- for setup and DELETE for cleanup, not UPDATE.

CREATE POLICY team_kudos_migration_select ON team_kudos_posts FOR SELECT TO hr_dashboard_migration USING (true);
CREATE POLICY team_kudos_migration_insert ON team_kudos_posts FOR INSERT TO hr_dashboard_migration WITH CHECK (true);
CREATE POLICY team_kudos_migration_update ON team_kudos_posts FOR UPDATE TO hr_dashboard_migration USING (true) WITH CHECK (true);
CREATE POLICY team_kudos_migration_delete ON team_kudos_posts FOR DELETE TO hr_dashboard_migration USING (true);

-- ============================================================
-- GRANTS
-- ============================================================
-- App role:
--   * SELECT + INSERT + UPDATE on team_kudos_posts.
--   * NO DELETE — ever. Tombstones are the only removal
--     path. Two layers: this REVOKE + the absent RLS DELETE
--     policy above.
--
-- Migration role:
--   * SELECT + INSERT + UPDATE + DELETE for test fixtures.

GRANT SELECT, INSERT, UPDATE ON team_kudos_posts TO hr_dashboard_app;
REVOKE DELETE              ON team_kudos_posts FROM hr_dashboard_app;

GRANT SELECT, INSERT, UPDATE, DELETE ON team_kudos_posts TO hr_dashboard_migration;

-- ============================================================
-- COMMENTS
-- ============================================================
COMMENT ON COLUMN team_kudos_posts.team_id IS
'M4.1 A1 — v1 carries the lead''s person_id; the column is plain UUID (no FK to a teams table). Future migration may flip the FK target to teams(id).';

COMMENT ON COLUMN team_kudos_posts.edited_at IS
'M4.1 A2 — forward-compat column. v1 NEVER writes a non-NULL value here; the BEFORE-UPDATE trigger raises if NEW.edited_at IS NOT NULL. A future PATCH amendment will loosen the trigger.';

COMMENT ON COLUMN team_kudos_posts.redacted_reason IS
'M4.1 — set by the DELETE handler to ''author_deleted'' (author self-tombstone) or ''lead_moderated'' (lead moderation). Verbatim user-supplied reasons land here if provided.';
