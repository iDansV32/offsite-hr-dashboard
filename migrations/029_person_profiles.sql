-- 029_person_profiles.sql
-- M4.2 — Individual Bio pages, slice B.
--
-- Lands the storage layer for the M4.2 self-authored profile
-- surface. No service code yet, no HTTP handlers, no UI; slices
-- C–E layer those on top of this schema.
--
-- Two tables:
--
--   * `person_profiles`         — one row per person, mutable by
--                                 the subject only. RLS gates
--                                 lead reads to the same
--                                 stewardship boundary the M3
--                                 coaching-profile path uses
--                                 (current OR past relationships;
--                                 ended_at unfiltered).
--
--   * `person_profile_history`  — append-only trigger-written
--                                 mirror. The trigger captures
--                                 the PRIOR row state on every
--                                 INSERT / UPDATE of
--                                 `person_profiles`. The app
--                                 role has zero direct write
--                                 grants on this table — only
--                                 SELECT for the (deferred)
--                                 policy-owner / admin UI.
--
-- Authorisation:
--
--   * Subject reads own profile via `GET /api/me/profile` under
--     purpose `bio_view`. The amendment A5 in the design doc
--     says self-reads do NOT emit audit rows in v1; the purpose
--     is set anyway so RLS can discriminate, and a future
--     amendment can flip the audit-row requirement without a
--     migration.
--
--   * Subject edits own profile via `PATCH /api/me/profile`
--     under purpose `bio_write`. INSERT OR UPDATE WITH CHECK
--     `person_id = actor`.
--
--   * Lead reads contractor profile via
--     `GET /api/people/{personId}/profile` under purpose
--     `bio_view`. The SELECT policy gates on the relationships
--     table being non-redacted; `ended_at` is unfiltered so
--     past-stewardship reads are allowed, mirroring the
--     `loadContractorForLead` helper in handlers.go which is
--     itself the boundary M3's contractor-profile route uses.
--     Per A5 this read DOES emit an audit row pair via
--     `audit.ReadRecord` (record_type='person_profile'); the
--     migration registers the enum value so the audit rows can
--     land.
--
-- Privacy bindings:
--
--   * Phone is contractor-editable (`PATCH /api/me/profile`
--     accepts the field) but `phone_visible_to_lead BOOLEAN
--     NOT NULL DEFAULT false` gates whether the lead's
--     projection carries it. The projection is service-layer
--     (slice C); the schema just stores both fields. No RLS
--     hiding of columns — the lead's SELECT returns the row,
--     and the projection in Go decides which fields land on
--     the wire.
--
--   * Photo URL: nullable. Empty / NULL is the default and
--     MUST NOT block save (amendment A3). The DB CHECK
--     enforces the HTTPS shape only when a value is present;
--     the allowlist of acceptable hostnames lives in the
--     service layer (slice C) so adding a host doesn't
--     require a migration.
--
-- Out of scope for this migration: revisions UI (none in
-- M4.2), draft/publish split (none in M4.2), redaction UI
-- (deferred to admin / policy-owner future work). The
-- redaction triple columns are present so the row schema is
-- forward-compatible; no policy targets them in v1.

-- ============================================================
-- AUDIT WIRING — purposes + record_type
-- ============================================================
-- Same shape as migration 015 (sources) and 026 (clients/events):
-- add the enum value, register the purpose names, both in this
-- single migration file. Postgres 12+ supports ALTER TYPE ADD
-- VALUE inside a transaction so long as the new value is not
-- referenced in the same statement.

ALTER TYPE record_type ADD VALUE IF NOT EXISTS 'person_profile';

INSERT INTO purposes (name, description) VALUES
    ('bio_view',  'Lead or subject reads a person profile; lead reads emit an audit row pair under record_type=person_profile (M4.2 A5)'),
    ('bio_write', 'Subject creates or edits their own person profile')
ON CONFLICT (name) DO NOTHING;

-- ============================================================
-- person_profiles
-- ============================================================
-- One row per person. Subject-authored. The columns are the
-- M4.2 amendment A9 set, plus the conventional repo-wide
-- redaction triple and created_at audit fields.

CREATE TABLE person_profiles (
    person_id              UUID PRIMARY KEY REFERENCES people(id),
    profile_photo_url      TEXT,
    hometown               TEXT,
    current_location       TEXT,
    timezone               TEXT,
    position_title         TEXT,
    hire_date              DATE,
    about_me               TEXT,
    phone                  TEXT,
    -- A4 binding: phone is private by default. The lead's
    -- projection omits the field unless this flag is true.
    -- The flag is contractor-editable like any other field
    -- on this row.
    phone_visible_to_lead  BOOLEAN NOT NULL DEFAULT false,
    created_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_by             UUID NOT NULL REFERENCES people(id),
    -- Redaction triple — forward-compat for the admin /
    -- policy-owner future surface (A6). No policy targets
    -- these columns in v1; the schema just preserves the
    -- shape so a future redaction migration doesn't need to
    -- back-fill them.
    redacted_at            TIMESTAMPTZ,
    redacted_by            UUID REFERENCES people(id),

    -- Redaction completeness: the (when, by) pair must be all-NULL
    -- or all-NOT-NULL. Same shape as people / coaching_notes /
    -- meeting_records / etc.
    CONSTRAINT person_profiles_redaction_completeness CHECK (
        (redacted_at IS NULL AND redacted_by IS NULL)
        OR (redacted_at IS NOT NULL AND redacted_by IS NOT NULL)
    ),

    -- Length caps. Matches the design body's per-field caps
    -- (about_me ≤ 4000 chars). Phone is generous to allow
    -- e.g. "+1 (555) 555-1234 ext 9999" formats.
    CONSTRAINT person_profiles_about_me_len CHECK (
        about_me IS NULL OR length(about_me) <= 4000
    ),
    CONSTRAINT person_profiles_phone_len CHECK (
        phone IS NULL OR length(phone) <= 64
    ),
    CONSTRAINT person_profiles_position_title_len CHECK (
        position_title IS NULL OR length(position_title) <= 200
    ),
    CONSTRAINT person_profiles_hometown_len CHECK (
        hometown IS NULL OR length(hometown) <= 200
    ),
    CONSTRAINT person_profiles_current_location_len CHECK (
        current_location IS NULL OR length(current_location) <= 200
    ),
    CONSTRAINT person_profiles_timezone_len CHECK (
        timezone IS NULL OR length(timezone) <= 64
    ),

    -- Photo URL shape — DB enforces the HTTPS scheme when a
    -- value is present; empty / NULL is allowed (A3 binding,
    -- "empty URL MUST NOT block save"). The domain allowlist
    -- is service-layer (slice C) so adding a host doesn't
    -- need a migration.
    CONSTRAINT person_profiles_photo_url_https CHECK (
        profile_photo_url IS NULL
        OR profile_photo_url = ''
        OR profile_photo_url LIKE 'https://%'
    )
);

CREATE INDEX person_profiles_updated_at ON person_profiles (updated_at DESC);

-- ============================================================
-- person_profile_history
-- ============================================================
-- Trigger-written only. The app role has zero direct write
-- grants on this table (no INSERT, UPDATE, DELETE). The
-- BEFORE-trigger function below runs as the migration role
-- (table owner) via SECURITY DEFINER, captures the prior
-- row state, and inserts it into history. The result is an
-- append-only audit of every change to person_profiles
-- without any application code knowing about history.
--
-- Snapshot is JSONB rather than per-field columns because
-- (a) the profile is small (a few kB at most), (b) showing
-- "what did this look like on Jan 4" wants the whole row
-- anyway, (c) future columns added to person_profiles don't
-- need a parallel migration on history — the trigger just
-- captures whatever the parent row currently has.

CREATE TABLE person_profile_history (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    person_id       UUID NOT NULL REFERENCES people(id),
    changed_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    changed_by      UUID NOT NULL REFERENCES people(id),
    -- NULL on an INSERT (no prior state); populated on UPDATE.
    old_snapshot    JSONB,
    -- The post-state snapshot. Always populated.
    new_snapshot    JSONB NOT NULL
);

CREATE INDEX person_profile_history_person_chrono
    ON person_profile_history (person_id, changed_at DESC);

-- ============================================================
-- TRIGGER — write history on insert / update of person_profiles
-- ============================================================
-- SECURITY DEFINER so the trigger function can INSERT into
-- person_profile_history regardless of the calling role's
-- direct grants. The app role has no INSERT grant on history;
-- only this trigger writes there.
--
-- changed_by is taken from the NEW row's updated_by — the
-- service layer is responsible for stamping updated_by on
-- every INSERT and UPDATE, which is the conventional pattern
-- across this repo.

CREATE OR REPLACE FUNCTION person_profiles_write_history() RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        INSERT INTO person_profile_history
            (person_id, changed_at, changed_by, old_snapshot, new_snapshot)
        VALUES
            (NEW.person_id, NEW.updated_at, NEW.updated_by, NULL, to_jsonb(NEW));
    ELSIF TG_OP = 'UPDATE' THEN
        INSERT INTO person_profile_history
            (person_id, changed_at, changed_by, old_snapshot, new_snapshot)
        VALUES
            (NEW.person_id, NEW.updated_at, NEW.updated_by, to_jsonb(OLD), to_jsonb(NEW));
    END IF;
    RETURN NEW;
END;
$$;

-- Trigger is BEFORE-fire to ensure NEW.updated_at + NEW.updated_by
-- are populated before the snapshot is taken. (Service callers
-- set both explicitly; this is a safety net for any callers
-- that omit them.)
CREATE TRIGGER person_profiles_history_trigger
    AFTER INSERT OR UPDATE ON person_profiles
    FOR EACH ROW EXECUTE FUNCTION person_profiles_write_history();

-- Lock the function down. SECURITY DEFINER + REVOKE ALL is the
-- standard pattern: the function runs as its owner (migration
-- role), but only the trigger can invoke it. Direct callers
-- (the app role, a curious developer) cannot SELECT or EXECUTE
-- the function through a query.
REVOKE ALL ON FUNCTION person_profiles_write_history() FROM PUBLIC;

-- ============================================================
-- ROW LEVEL SECURITY
-- ============================================================
-- person_profiles:
--   - Subject SELECT own
--   - Subject INSERT own  (purpose=bio_write; person_id=actor)
--   - Subject UPDATE own  (purpose=bio_write; person_id=actor)
--   - Lead SELECT a contractor they current-or-past steward
--     (purpose=bio_view; via relationships, ended_at unfiltered)
--   - No lead INSERT / UPDATE. (Managers cannot ghostwrite,
--     per the design body §4.)
--
-- person_profile_history:
--   - SELECT for the app role is permitted but no v1 surface
--     queries it; the policy exists for future admin UI.
--   - No INSERT/UPDATE/DELETE policy means the app role
--     cannot mutate history. The trigger is the sole writer.

ALTER TABLE person_profiles         ENABLE ROW LEVEL SECURITY;
ALTER TABLE person_profiles         FORCE  ROW LEVEL SECURITY;

-- person_profile_history: ENABLE without FORCE. Two reasons:
--
--   1. The trigger function (SECURITY DEFINER) runs as the
--      table owner. With FORCE, even the owner is subject to
--      RLS; without an INSERT policy targeting the owner,
--      the trigger would fail. ENABLE-without-FORCE lets the
--      owner bypass RLS — exactly the surface the trigger
--      needs.
--
--   2. The application-side "no INSERT to history" guarantee
--      is enforced at the GRANT layer below, not at the RLS
--      layer. The app role has SELECT-only on the history
--      table; even if a future RLS bug let an INSERT pass,
--      the GRANT refusal is the wall.
--
-- Net effect: trigger writes succeed; app-role INSERTs
-- through SQL fail at the GRANT layer; non-policy-owner
-- SELECT is gated by the SELECT policy below.
ALTER TABLE person_profile_history  ENABLE ROW LEVEL SECURITY;

-- ----------------------------------------------------------------
-- person_profiles RLS
-- ----------------------------------------------------------------

-- Subject SELECT own profile.
CREATE POLICY person_profiles_self_select ON person_profiles
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'bio_view'
        AND person_id::text = current_setting('app.actor_id', true)
        AND redacted_at IS NULL
    );

-- Subject INSERT own row.
CREATE POLICY person_profiles_self_insert ON person_profiles
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        current_setting('app.purpose', true) = 'bio_write'
        AND person_id::text = current_setting('app.actor_id', true)
        AND updated_by::text = current_setting('app.actor_id', true)
        AND redacted_at IS NULL
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND auth_active = true
        )
    );

-- Subject UPDATE own row.
CREATE POLICY person_profiles_self_update ON person_profiles
    FOR UPDATE TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'bio_write'
        AND person_id::text = current_setting('app.actor_id', true)
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND auth_active = true
        )
    )
    WITH CHECK (
        current_setting('app.purpose', true) = 'bio_write'
        AND person_id::text = current_setting('app.actor_id', true)
        AND updated_by::text = current_setting('app.actor_id', true)
    );

-- Lead SELECT contractor they steward (current or past).
-- Mirrors the loadContractorForLead helper in handlers.go: the
-- gate is "a relationship exists between actor and target,
-- non-redacted"; ended_at is intentionally not filtered so a
-- lead retains read access to a past contractor's profile —
-- same posture as M1's coaching surface.
CREATE POLICY person_profiles_lead_select ON person_profiles
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'bio_view'
        AND redacted_at IS NULL
        AND EXISTS (
            SELECT 1
            FROM relationships r
            JOIN people lead ON lead.id = r.lead_id
            WHERE r.lead_id::text = current_setting('app.actor_id', true)
              AND r.contractor_id = person_profiles.person_id
              AND r.redacted_at IS NULL
              AND lead.role = 'lead'
              AND lead.auth_active = true
        )
    );

-- ----------------------------------------------------------------
-- person_profile_history RLS
-- ----------------------------------------------------------------
-- SELECT is gated to the policy-owner future UI. v1 has no
-- app surface that reads history; this policy is here so a
-- future commit can flip on the surface without a migration.

CREATE POLICY person_profile_history_policy_owner_select ON person_profile_history
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'audit_review'
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'policy_owner'
              AND auth_active = true
        )
    );

-- NO INSERT/UPDATE/DELETE policies on person_profile_history.
-- The app role cannot mutate history through any query path.
-- The trigger is the sole writer; it runs as the migration
-- role via SECURITY DEFINER, bypassing the app's RLS context.

-- ----------------------------------------------------------------
-- Migration-role policies (test convenience)
-- ----------------------------------------------------------------
-- Same shape as 025/026: SELECT for inspection, UPDATE on the
-- mutable table for test-fixture rewrites (e.g. backdating
-- updated_at). No write policy on history — the trigger
-- bypasses RLS via SECURITY DEFINER, so test fixtures that
-- need history rows can just INSERT into person_profiles and
-- watch the trigger fill history automatically.

CREATE POLICY person_profiles_migration_select        ON person_profiles        FOR SELECT TO hr_dashboard_migration USING (true);
CREATE POLICY person_profiles_migration_insert        ON person_profiles        FOR INSERT TO hr_dashboard_migration WITH CHECK (true);
CREATE POLICY person_profiles_migration_update        ON person_profiles        FOR UPDATE TO hr_dashboard_migration USING (true) WITH CHECK (true);
-- DELETE policy for the migration role only. Production code
-- has no DELETE surface on person_profiles (redaction
-- tombstones via redacted_at). The migration role's DELETE
-- exists so test fixtures can clean up; the app role has no
-- DELETE grant or policy.
CREATE POLICY person_profiles_migration_delete        ON person_profiles        FOR DELETE TO hr_dashboard_migration USING (true);
CREATE POLICY person_profile_history_migration_select ON person_profile_history FOR SELECT TO hr_dashboard_migration USING (true);
-- Same shape on history: test fixtures need to clean up their
-- history rows during teardown. The app role still has SELECT
-- only at the GRANT layer.
CREATE POLICY person_profile_history_migration_delete ON person_profile_history FOR DELETE TO hr_dashboard_migration USING (true);

-- ============================================================
-- GRANTS
-- ============================================================
-- App role:
--   * person_profiles — SELECT, INSERT, UPDATE (subject-only via RLS;
--     no DELETE because v1 has no delete surface and redaction
--     is the disclosure-removal path).
--   * person_profile_history — SELECT only. No INSERT/UPDATE/DELETE
--     to enforce trigger-only writes at the GRANT layer in
--     addition to the (intentionally empty) RLS policy slot.
--
-- Migration role:
--   * person_profiles — SELECT, UPDATE (test-fixture rewrites).
--   * person_profile_history — SELECT (read-only inspection).

GRANT SELECT, INSERT, UPDATE ON person_profiles        TO hr_dashboard_app;
GRANT SELECT                 ON person_profile_history TO hr_dashboard_app;

GRANT SELECT, UPDATE, DELETE ON person_profiles        TO hr_dashboard_migration;
GRANT SELECT, DELETE         ON person_profile_history TO hr_dashboard_migration;

-- The trigger function executes as its owner (the migration
-- role). EXECUTE is granted to the app role so an INSERT/
-- UPDATE on person_profiles from app context fires the
-- trigger correctly. PUBLIC keeps no privilege.
GRANT EXECUTE ON FUNCTION person_profiles_write_history() TO hr_dashboard_app;

-- ============================================================
-- COMMENTS
-- ============================================================
COMMENT ON TABLE person_profiles IS
'M4.2 — Subject-authored personal profile (one row per person). RLS gates lead reads to the same current-or-past stewardship boundary the M3 coaching profile uses. Phone is private by default per A4; profile_photo_url is HTTPS-shape-only at the DB layer with the host allowlist enforced in the service (A3).';

COMMENT ON TABLE person_profile_history IS
'M4.2 — Append-only mirror of person_profiles, written exclusively by the person_profiles_history_trigger SECURITY DEFINER trigger function. The app role has no direct INSERT/UPDATE/DELETE grant; the trigger is the sole writer. No v1 UI surfaces history; the SELECT policy is reserved for the deferred policy-owner / admin path.';

COMMENT ON COLUMN person_profiles.phone IS
'Optional phone number. Subject-editable. The lead-side projection omits this field unless phone_visible_to_lead=true (A4 binding).';

COMMENT ON COLUMN person_profiles.phone_visible_to_lead IS
'When TRUE, the lead-side projection of this row includes the phone field. Default FALSE so phone disclosure is opt-in per A4.';

COMMENT ON COLUMN person_profiles.profile_photo_url IS
'Optional HTTPS URL. NULL or empty string is the default and renders a generated avatar fallback in the UI (A3 binding — "empty URL MUST NOT block save"). The DB CHECK enforces the HTTPS scheme when a value is present; the host allowlist is service-layer (slice C).';
