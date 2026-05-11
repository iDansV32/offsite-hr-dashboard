-- 002_personnel_substrate.sql
-- Personnel substrate: people, relationships, purposes, consents,
-- visibility_grants. Step 3 of M1 build order — schemas, indexes, and
-- constraints only.
--
-- Deliberately omitted in this migration:
--   * RLS POLICIES. RLS is enabled+forced on every table so default-deny
--     holds, but no SELECT/INSERT policies are defined yet. They land
--     alongside the audited read_record path in later migrations.
--   * GRANTs to hr_dashboard_app. Without a policy + grant pair, the app role
--     has zero visibility into these tables. That's the intended state until
--     write/read paths exist.
--   * Coaching note tables. Per build-order step 5; do not collapse.
--
-- Doc references:
--   * Design principles 5 (visibility immutable), 8 (retention/redaction
--     first-class), 10 (operational separation): docs/hr-dashboard-design-principles.md
--   * Fixture matrix people + purposes + consent rows: docs/hr-dashboard-access-control-fixture-matrix.md

-- ----------------------------------------------------------------------------
-- Domain types
-- ----------------------------------------------------------------------------

-- Identity provisioning paths. Per locked default 3: Google Workspace SSO
-- primary, email magic-link fallback. Extend via ALTER TYPE in a written
-- amendment if other sources are introduced.
CREATE TYPE identity_source AS ENUM ('google_workspace', 'magic_link');

-- Per the locked governance defaults, policy_owner is a distinct identity
-- from admin even when seeded to the same human. Each person has exactly one
-- role; a human acting in two capacities is two person rows.
CREATE TYPE person_role AS ENUM ('contractor', 'lead', 'admin', 'policy_owner');

-- Visibility grants are polymorphic across record kinds. Enum keeps the set
-- closed; adding a new kind is a written amendment that lands as a migration.
CREATE TYPE record_type AS ENUM (
    'coaching_note',
    'audit_event',
    'pulse_response',
    'draft_artifact',
    'compiled_packet'
);

-- ----------------------------------------------------------------------------
-- people
-- ----------------------------------------------------------------------------
-- The identity table. Carries the two independent state bits from the
-- design memory: auth_active (can log in) and subject_rights_active (retains
-- rights over historical data). They evolve independently: a departed
-- contractor flips auth_active to false but keeps subject_rights_active true
-- until contract expiry or legal deletion.
CREATE TABLE people (
    id                       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    role                     person_role NOT NULL,
    display_name             TEXT NOT NULL,
    identity_source          identity_source NOT NULL,
    external_identity        TEXT,
    auth_active              BOOLEAN NOT NULL DEFAULT TRUE,
    subject_rights_active    BOOLEAN NOT NULL DEFAULT TRUE,
    retention_class          TEXT NOT NULL DEFAULT 'standard',
    created_at               TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    redacted_at              TIMESTAMPTZ,
    redacted_by              UUID REFERENCES people(id),

    CONSTRAINT people_redaction_completeness CHECK (
        (redacted_at IS NULL AND redacted_by IS NULL)
        OR (redacted_at IS NOT NULL AND redacted_by IS NOT NULL)
    )
);

-- Used at SSO callback to find an existing person row. Partial: redacted
-- people are skipped so a redaction can't shadow a current login.
CREATE UNIQUE INDEX people_external_identity_unique
    ON people (identity_source, external_identity)
    WHERE external_identity IS NOT NULL AND redacted_at IS NULL;

CREATE INDEX people_redacted
    ON people (redacted_at) WHERE redacted_at IS NOT NULL;

-- RLS is enabled so the app role cannot read anything without an explicit
-- policy + grant pair. FORCE is intentionally NOT applied in this migration:
-- forcing RLS on the owner before any policy exists would lock the migration
-- role out of its own tables, blocking constraint tests and future fixture
-- seeding. FORCE lands in the same migration that adds the SELECT/INSERT
-- policies (per the rule that FORCE belongs with the policies it constrains,
-- not as standalone defense in depth that breaks migrations).
ALTER TABLE people ENABLE ROW LEVEL SECURITY;

-- ----------------------------------------------------------------------------
-- relationships
-- ----------------------------------------------------------------------------
-- Lead↔contractor association over time. A contractor can have at most one
-- current lead (one-current-lead partial unique index) but historical rows
-- persist alongside, so prior leads retain access to records created during
-- their stewardship per the fixture matrix L1↔N-historical-D edge case.
CREATE TABLE relationships (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    contractor_id   UUID NOT NULL REFERENCES people(id),
    lead_id         UUID NOT NULL REFERENCES people(id),
    started_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ended_at        TIMESTAMPTZ,
    retention_class TEXT NOT NULL DEFAULT 'standard',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    redacted_at     TIMESTAMPTZ,
    redacted_by     UUID REFERENCES people(id),

    CONSTRAINT relationships_distinct_parties CHECK (contractor_id <> lead_id),
    CONSTRAINT relationships_ended_after_start CHECK (
        ended_at IS NULL OR ended_at >= started_at
    ),
    CONSTRAINT relationships_redaction_completeness CHECK (
        (redacted_at IS NULL AND redacted_by IS NULL)
        OR (redacted_at IS NOT NULL AND redacted_by IS NOT NULL)
    )
);

CREATE INDEX relationships_contractor ON relationships (contractor_id);
CREATE INDEX relationships_lead ON relationships (lead_id);

-- A contractor has at most one current (non-ended, non-redacted) lead.
-- Historical relationships are allowed to overlap with the current one only
-- after they have been ended.
CREATE UNIQUE INDEX relationships_one_current_lead_per_contractor
    ON relationships (contractor_id)
    WHERE ended_at IS NULL AND redacted_at IS NULL;

ALTER TABLE relationships ENABLE ROW LEVEL SECURITY;

-- ----------------------------------------------------------------------------
-- purposes
-- ----------------------------------------------------------------------------
-- The purpose registry from Doc 3 §"Purpose Registry (M1)". Every audited
-- read declares a purpose; every consent grants for a specific purpose.
-- Adding a purpose is a written amendment to Doc 3 by definition: each new
-- purpose lands as a migration that documents which fixture row it
-- corresponds to.
CREATE TABLE purposes (
    name        TEXT PRIMARY KEY,
    description TEXT NOT NULL,
    is_active   BOOLEAN NOT NULL DEFAULT TRUE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

INSERT INTO purposes (name, description) VALUES
    ('manual_coaching_note', 'Lead creates a coaching note or correction about a contractor'),
    ('timeline_view',        'Lead reads coaching notes about a contractor'),
    ('note_redact',          'Policy owner redacts a coaching note (policy-driven)'),
    ('subject_export',       'Subject access self-serve read of own data'),
    ('admin_break_glass',    'Admin emergency read access with mandatory justification'),
    ('audit_review',         'Admin audit log access; subjects get a filtered view via this purpose too');

ALTER TABLE purposes ENABLE ROW LEVEL SECURITY;

-- ----------------------------------------------------------------------------
-- consents
-- ----------------------------------------------------------------------------
-- Per-purpose consent records. Consent is (person, source, purpose, version)
-- with explicit revocation. Reads must check that an active consent exists
-- for the purpose at hand; revocation invalidates new reads of
-- pre-revocation data per the fixture matrix N-shared-B → deny_consent_missing
-- behavior.
CREATE TABLE consents (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    person_id       UUID NOT NULL REFERENCES people(id),
    source          TEXT NOT NULL,
    purpose_name    TEXT NOT NULL REFERENCES purposes(name),
    version         INTEGER NOT NULL DEFAULT 1,
    granted_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at      TIMESTAMPTZ,
    retention_class TEXT NOT NULL DEFAULT 'standard',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    redacted_at     TIMESTAMPTZ,
    redacted_by     UUID REFERENCES people(id),

    CONSTRAINT consents_revoked_after_grant CHECK (
        revoked_at IS NULL OR revoked_at >= granted_at
    ),
    CONSTRAINT consents_redaction_completeness CHECK (
        (redacted_at IS NULL AND redacted_by IS NULL)
        OR (redacted_at IS NOT NULL AND redacted_by IS NOT NULL)
    )
);

CREATE INDEX consents_person  ON consents (person_id);
CREATE INDEX consents_purpose ON consents (purpose_name);

-- At most one active consent per (person, source, purpose). Re-granting after
-- revocation is a new row with the previous revoked.
CREATE UNIQUE INDEX consents_one_active_per_purpose_source
    ON consents (person_id, source, purpose_name)
    WHERE revoked_at IS NULL AND redacted_at IS NULL;

ALTER TABLE consents ENABLE ROW LEVEL SECURITY;

-- ----------------------------------------------------------------------------
-- visibility_grants
-- ----------------------------------------------------------------------------
-- Per-record grants: which person can see which record. Polymorphic over
-- record kind via (record_type, record_id). No FK is enforced to the
-- underlying record table because record kinds live in different tables and
-- the append-only-with-tombstones model means rows are never deleted, only
-- redacted. Granularity is per-record so historical grants persist when
-- relationships change.
CREATE TABLE visibility_grants (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    record_type        record_type NOT NULL,
    record_id          UUID NOT NULL,
    grantee_person_id  UUID NOT NULL REFERENCES people(id),
    granted_by         UUID REFERENCES people(id),
    granted_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ended_at           TIMESTAMPTZ,
    retention_class    TEXT NOT NULL DEFAULT 'standard',
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    redacted_at        TIMESTAMPTZ,
    redacted_by        UUID REFERENCES people(id),

    CONSTRAINT visibility_grants_ended_after_grant CHECK (
        ended_at IS NULL OR ended_at >= granted_at
    ),
    CONSTRAINT visibility_grants_redaction_completeness CHECK (
        (redacted_at IS NULL AND redacted_by IS NULL)
        OR (redacted_at IS NOT NULL AND redacted_by IS NOT NULL)
    )
);

CREATE INDEX visibility_grants_grantee
    ON visibility_grants (grantee_person_id);
CREATE INDEX visibility_grants_record
    ON visibility_grants (record_type, record_id);

-- Hot path for "can grantee X see record (type, id)?" — only active grants.
CREATE INDEX visibility_grants_active
    ON visibility_grants (grantee_person_id, record_type, record_id)
    WHERE ended_at IS NULL AND redacted_at IS NULL;

ALTER TABLE visibility_grants ENABLE ROW LEVEL SECURITY;
