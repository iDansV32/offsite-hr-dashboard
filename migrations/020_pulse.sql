-- 020_pulse.sql
-- M3.2a step 2 of 2: pulse tables (templates, questions, invitations,
-- responses) + seed templates + RLS for the four pulse purposes +
-- the pulse-token-verifier service principal.
--
-- Design source: docs/M3.2-pulse-design.md v1.1.
--
-- What this migration adds:
--   * pulse_cadence / pulse_question_kind / pulse_invitation_status enums.
--   * pulse_templates + pulse_questions: lead-side template definitions,
--     seeded via migration in MVP (admin authoring is a later slice).
--   * pulse_invitations: one row per Send. Carries the sha256(token)
--     hash, expiry, response state, redaction columns, and the
--     Amendment-5 event_label / event_date pair.
--   * pulse_responses: one row per (invitation, question). Exactly one
--     of value_int / value_bool / value_encrypted is populated matching
--     the question's kind; free-text bodies are encrypted at rest with
--     pgcrypto, same key as note bodies in MVP.
--   * Two service principals on the people table: the pulse-token
--     verifier (used by the unauthenticated /pulse/{token} POST surface)
--     and the lead-side "no actor" placeholder is NOT needed — the lead
--     IS the actor on the audit row for pulse_send (per design §2).
--   * RLS policies + GRANTs for all four pulse purposes, mirroring
--     the meetings RLS shape from migration 018.
--   * FORCE RLS on all four tables.
--
-- What this migration explicitly does NOT do:
--   * Wire SMTP / external email provider. M3.2a uses a ConsoleMailer
--     that logs the URL + email body to stdout; the migration creates
--     the substrate but no provider integration.
--   * Surface AI / sentiment / scoring fields on any table.
--     (Amendments 1 + 4 to the design forbid them entirely.)
--   * Build the policy_owner pulse review UI. The SELECT/UPDATE
--     policies under pulse_intake_review are in place; the queue lands
--     in a future slice.

-- ----------------------------------------------------------------------------
-- Domain enums
-- ----------------------------------------------------------------------------

CREATE TYPE pulse_cadence AS ENUM (
    'weekly',
    'monthly',
    'event_based'
    -- 'quarterly' is deferred per design §1.
);

CREATE TYPE pulse_question_kind AS ENUM (
    'likert_1_5',
    'free_text',
    'yes_no'
    -- 'single_choice' is deferred per design §4; the schema accepts
    -- the future addition without a migration.
);

-- Tracks the responded / expired / revoked / sent lifecycle. The
-- canonical truth is responded_at / expires_at / redacted_at; status
-- is stored for fast filtering. A small background job (out of scope
-- for M3.2a) flips sent -> expired when NOW() > expires_at AND
-- responded_at IS NULL.
CREATE TYPE pulse_invitation_status AS ENUM (
    'sent',
    'responded',
    'expired',
    'revoked'
);

-- ----------------------------------------------------------------------------
-- pulse_templates + pulse_questions
-- ----------------------------------------------------------------------------

CREATE TABLE pulse_templates (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name        TEXT NOT NULL,
    -- version is the only mutable axis; updating a template bumps
    -- version and (logically) leaves prior invitations referencing
    -- the prior version intact via pulse_invitations.template_id.
    -- True versioning would clone the row; M3.2a keeps it simple
    -- and assumes templates are append-only in practice.
    version     INT NOT NULL DEFAULT 1,
    cadence     pulse_cadence NOT NULL,
    active      BOOLEAN NOT NULL DEFAULT true,
    -- The contractor-facing intro copy from §7 of the design. Stored
    -- per-template so different templates can carry slightly different
    -- intros without code changes. HTML-escaped at render time; the
    -- column is cleartext (not secret).
    intro_copy  TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE pulse_questions (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    template_id   UUID NOT NULL REFERENCES pulse_templates(id),
    -- Display + storage order. Authoring tools (future slice) edit
    -- by position; ties don't occur because the UNIQUE constraint
    -- below makes the order canonical.
    position      INT NOT NULL,
    prompt        TEXT NOT NULL,
    kind          pulse_question_kind NOT NULL,
    required      BOOLEAN NOT NULL DEFAULT true,
    -- Per-kind constraint metadata (e.g., a label scale for likert
    -- questions). Cleartext JSONB; not secret. Optional for kinds
    -- that don't need it.
    config        JSONB,
    UNIQUE (template_id, position)
);

-- ----------------------------------------------------------------------------
-- pulse_invitations
-- ----------------------------------------------------------------------------
--
-- One row per Send. The contractor-facing tokenized form resolves a
-- request to a row via sha256(:supplied_token) = token_hash. The raw
-- token is dispatched to the contractor (via email in M3.2b, via the
-- ConsoleMailer's stdout block in M3.2a / dev) and NEVER stored
-- in the DB after that.
--
-- Single-use semantics (Amendment 2): an invitation flips to
-- responded_at IS NOT NULL on the FIRST successful submit. Subsequent
-- attempts hit the responded_at IS NULL predicate on the RLS SELECT
-- and find zero rows -> uniform "invalid or expired" copy. The audit
-- log records the deny separately from any submit attempt.

CREATE TABLE pulse_invitations (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    -- Contractor.
    person_id       UUID NOT NULL REFERENCES people(id),
    -- The lead who clicked Send. Recorded so a future relationship
    -- handoff doesn't lose the history of who sent which pulse.
    lead_id         UUID NOT NULL REFERENCES people(id),
    template_id     UUID NOT NULL REFERENCES pulse_templates(id),
    -- Cadence is copied onto the invitation at send time so a future
    -- template re-version doesn't retroactively change the cadence of
    -- a past invitation.
    cadence         pulse_cadence NOT NULL,
    -- Amendment 5: event_based invitations require BOTH fields.
    -- Non-event cadences must have both NULL.
    event_label     TEXT,
    event_date      DATE,
    -- sha256(raw_token), 32 bytes. The unique index is the
    -- single-use enforcement at the DB layer: even if two processes
    -- somehow tried to issue the same token (they won't — tokens
    -- are 256-bit random), the constraint would catch it.
    token_hash      BYTEA NOT NULL UNIQUE,
    sent_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at      TIMESTAMPTZ NOT NULL,
    responded_at    TIMESTAMPTZ,
    status          pulse_invitation_status NOT NULL DEFAULT 'sent',
    -- Independent redaction surface (mirrors notes / meetings).
    redacted_at     TIMESTAMPTZ,
    redacted_by     UUID REFERENCES people(id),
    redacted_reason TEXT,
    retention_class TEXT NOT NULL DEFAULT 'standard',

    CONSTRAINT pulse_invitation_redaction_completeness CHECK (
        (redacted_at IS NULL AND redacted_by IS NULL)
        OR (redacted_at IS NOT NULL AND redacted_by IS NOT NULL)
    ),
    CONSTRAINT pulse_invitation_responded_after_send CHECK (
        responded_at IS NULL OR responded_at >= sent_at
    ),
    CONSTRAINT pulse_invitation_expires_after_send CHECK (
        expires_at > sent_at
    ),
    -- Amendment 5: event_based requires both fields populated;
    -- non-event cadences must have both NULL.
    CONSTRAINT pulse_invitation_event_fields_consistency CHECK (
        (cadence = 'event_based'
            AND event_label IS NOT NULL
            AND length(trim(event_label)) > 0
            AND event_date IS NOT NULL)
        OR (cadence <> 'event_based'
            AND event_label IS NULL
            AND event_date IS NULL)
    ),
    -- Sanity: lead and contractor can't be the same person.
    CONSTRAINT pulse_invitation_distinct_parties CHECK (
        person_id <> lead_id
    )
);

CREATE INDEX pulse_invitations_person      ON pulse_invitations (person_id);
CREATE INDEX pulse_invitations_lead        ON pulse_invitations (lead_id);
CREATE INDEX pulse_invitations_status      ON pulse_invitations (status);
CREATE INDEX pulse_invitations_expires
    ON pulse_invitations (expires_at)
    WHERE responded_at IS NULL AND redacted_at IS NULL;

-- ----------------------------------------------------------------------------
-- pulse_responses
-- ----------------------------------------------------------------------------
--
-- One row per (invitation, question). Exactly one of value_int /
-- value_bool / value_encrypted is populated, matching the question's
-- kind. free_text values are encrypted at rest via pgcrypto using
-- the same HR_COACHING_NOTE_KEY as note bodies in MVP (per-purpose
-- subkeys remain on the post-M2 hardening list).
--
-- Amendment 1: free text MUST NEVER be converted into a score,
-- sentiment label, risk tag, or any other hidden conclusion. The
-- schema enforces this structurally: there is no "summary" /
-- "sentiment" / "score" column on this table, and the read services
-- in internal/pulse only surface the decrypted body verbatim via
-- the audited pulse_view_content purpose.

CREATE TABLE pulse_responses (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    invitation_id   UUID NOT NULL REFERENCES pulse_invitations(id),
    question_id     UUID NOT NULL REFERENCES pulse_questions(id),
    value_int       INT,           -- likert_1_5
    value_bool      BOOLEAN,       -- yes_no
    value_encrypted BYTEA,         -- free_text, pgp_sym_encrypt at rest
    submitted_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Independent redaction surface (mirrors notes / sources).
    redacted_at     TIMESTAMPTZ,
    redacted_by     UUID REFERENCES people(id),
    redacted_reason TEXT,
    retention_class TEXT NOT NULL DEFAULT 'standard',

    UNIQUE (invitation_id, question_id),
    -- Exactly one value column populated.
    CONSTRAINT pulse_response_kind_columns_consistency CHECK (
        (value_int IS NOT NULL)::int +
        (value_bool IS NOT NULL)::int +
        (value_encrypted IS NOT NULL)::int = 1
    ),
    -- likert_1_5 values are 1..5. The kind check happens in the
    -- service layer (matching the question's kind), but this CHECK
    -- is the defence-in-depth wall for the numeric range.
    CONSTRAINT pulse_response_likert_range CHECK (
        value_int IS NULL OR (value_int BETWEEN 1 AND 5)
    ),
    CONSTRAINT pulse_response_redaction_completeness CHECK (
        (redacted_at IS NULL AND redacted_by IS NULL)
        OR (redacted_at IS NOT NULL AND redacted_by IS NOT NULL)
    )
);

CREATE INDEX pulse_responses_invitation ON pulse_responses (invitation_id);
CREATE INDEX pulse_responses_question   ON pulse_responses (question_id);

-- ----------------------------------------------------------------------------
-- Service principal: pulse token verifier
-- ----------------------------------------------------------------------------
--
-- Distinct from the Fireflies sync principal (per design §9).
-- A compromise of one does not blast-radius the other.

INSERT INTO people (id, role, display_name, identity_source, auth_active, email)
VALUES (
    '5e7e1ce0-0000-0000-0000-000000000002',
    'service',
    'Pulse Token Verifier',
    'magic_link',
    true,
    NULL
);

-- ----------------------------------------------------------------------------
-- Seed templates
-- ----------------------------------------------------------------------------
--
-- Two templates seeded in MVP, matching the design's intent:
--   * "Weekly check-in" — one likert + one optional free_text.
--   * "Event reflection" — one likert + one yes_no + one free_text.
-- The intro_copy is the contractor-facing binding paragraph from §7
-- (HTML-escaped at render).
--
-- Deterministic UUIDs so the seed CLI and tests can reference them
-- without a fresh-row lookup on each run.

INSERT INTO pulse_templates (id, name, version, cadence, active, intro_copy)
VALUES
    ('a17e0001-0000-0000-0000-000000000001',
     'Weekly check-in', 1, 'weekly', true,
     'Your lead sent you a short weekly check-in. Your responses will be visible to your lead. They are not anonymous. Stored encrypted at rest. You can ignore this email — nothing in our system flags non-response.'),
    ('a17e0002-0000-0000-0000-000000000001',
     'Event reflection', 1, 'event_based', true,
     'Your lead sent you a quick reflection on a specific event. Your responses will be visible to your lead. They are not anonymous. Stored encrypted at rest. You can ignore this email — nothing in our system flags non-response.');

INSERT INTO pulse_questions (id, template_id, position, prompt, kind, required, config)
VALUES
    ('a17e0001-0000-0000-0000-00000000000a',
     'a17e0001-0000-0000-0000-000000000001',
     1, 'How are you doing this week?', 'likert_1_5', true,
     '{"scale_min":1,"scale_max":5,"label_min":"Rough","label_max":"Great"}'::jsonb),
    ('a17e0001-0000-0000-0000-00000000000b',
     'a17e0001-0000-0000-0000-000000000001',
     2, 'What''s on your mind? (optional)', 'free_text', false, NULL),

    ('a17e0002-0000-0000-0000-00000000000a',
     'a17e0002-0000-0000-0000-000000000001',
     1, 'How did the event go for you?', 'likert_1_5', true,
     '{"scale_min":1,"scale_max":5,"label_min":"Rough","label_max":"Great"}'::jsonb),
    ('a17e0002-0000-0000-0000-00000000000b',
     'a17e0002-0000-0000-0000-000000000001',
     2, 'Would you want a debrief 1:1?', 'yes_no', true, NULL),
    ('a17e0002-0000-0000-0000-00000000000c',
     'a17e0002-0000-0000-0000-000000000001',
     3, 'Anything else you want your lead to know?', 'free_text', false, NULL);

-- ----------------------------------------------------------------------------
-- Cross-table grants needed by responder policies
-- ----------------------------------------------------------------------------
--
-- The responder-role RLS predicates on pulse_invitations and
-- pulse_responses do EXISTS subqueries against people (to confirm
-- the actor is the seeded pulse-token verifier service principal).
-- Without a SELECT grant the subquery fails at the table-privilege
-- layer before RLS even evaluates, surfacing as a generic error
-- instead of a uniform "invalid token" deny. The grant is paired
-- with a permissive SELECT policy for the responder role on people
-- so the row-level layer also lets the read through.

CREATE POLICY people_responder_select ON people
    FOR SELECT TO hr_dashboard_pulse_responder USING (true);
GRANT SELECT ON people TO hr_dashboard_pulse_responder;

-- ----------------------------------------------------------------------------
-- RLS policies — pulse_templates + pulse_questions (read-only for app)
-- ----------------------------------------------------------------------------
--
-- The templates and questions are not sensitive. The lead UI lists
-- them in the Send modal; the contractor form renders the question
-- prompts. Both reads happen unconditionally (no per-row visibility
-- check); the substantive privacy properties live on invitations
-- and responses.

CREATE POLICY pulse_templates_app_select ON pulse_templates
    FOR SELECT TO hr_dashboard_app USING (true);
CREATE POLICY pulse_templates_migration_select ON pulse_templates
    FOR SELECT TO hr_dashboard_migration USING (true);
CREATE POLICY pulse_templates_responder_select ON pulse_templates
    FOR SELECT TO hr_dashboard_pulse_responder USING (true);
GRANT SELECT ON pulse_templates TO hr_dashboard_app, hr_dashboard_pulse_responder;
ALTER TABLE pulse_templates ENABLE ROW LEVEL SECURITY;
ALTER TABLE pulse_templates FORCE ROW LEVEL SECURITY;

CREATE POLICY pulse_questions_app_select ON pulse_questions
    FOR SELECT TO hr_dashboard_app USING (true);
CREATE POLICY pulse_questions_migration_select ON pulse_questions
    FOR SELECT TO hr_dashboard_migration USING (true);
CREATE POLICY pulse_questions_responder_select ON pulse_questions
    FOR SELECT TO hr_dashboard_pulse_responder USING (true);
GRANT SELECT ON pulse_questions TO hr_dashboard_app, hr_dashboard_pulse_responder;
ALTER TABLE pulse_questions ENABLE ROW LEVEL SECURITY;
ALTER TABLE pulse_questions FORCE ROW LEVEL SECURITY;

-- ----------------------------------------------------------------------------
-- RLS policies — pulse_invitations
-- ----------------------------------------------------------------------------
--
-- Lead SELECT under pulse_view: an active lead-contractor
-- relationship is required, mirroring the meetings shape.
-- (Lead UI shows the latest-rating / response-rate / trend
-- aggregations; queries derive from this select scope.)
--
-- Lead INSERT under pulse_send: same relationship requirement;
-- WITH CHECK confirms the lead is acting on a contractor they
-- currently lead, the template is active, and the redaction
-- columns are blank. Event-fields consistency is enforced by the
-- table CHECK, not by the policy.
--
-- Pulse-token-verifier SELECT/UPDATE under pulse_submit: only
-- the seeded service principal in the dedicated pulse_responder
-- Postgres role can see / consume an invitation. The policy
-- predicate constrains visibility to unconsumed, unexpired,
-- unredacted rows; the service is responsible for hash-matching
-- the supplied token to token_hash via a WHERE clause.
--
-- Policy_owner SELECT under pulse_intake_review: review surface,
-- UI deferred.

-- Lead SELECT under pulse_view (the list / metric surface),
-- pulse_send (so an INSERT ... RETURNING under purpose=pulse_send
-- can see the row it just inserted; without this PG fails the
-- RETURNING because no SELECT policy matches), and
-- pulse_view_content (so the audited per-body decrypt can join
-- pulse_responses -> pulse_invitations to resolve the contractor +
-- redaction state). All three purposes require an active
-- lead-contractor relationship.
CREATE POLICY pulse_invitations_lead_select ON pulse_invitations
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) IN ('pulse_view', 'pulse_send', 'pulse_view_content')
        AND redacted_at IS NULL
        AND EXISTS (
            SELECT 1
            FROM relationships r
            JOIN people p ON p.id = r.lead_id
            WHERE r.lead_id::text = current_setting('app.actor_id', true)
              AND r.contractor_id = pulse_invitations.person_id
              AND r.ended_at IS NULL
              AND r.redacted_at IS NULL
              AND p.role = 'lead'
              AND p.auth_active = true
        )
    );

CREATE POLICY pulse_invitations_lead_insert ON pulse_invitations
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        current_setting('app.purpose', true) = 'pulse_send'
        AND redacted_at IS NULL
        AND redacted_by IS NULL
        AND responded_at IS NULL
        AND status = 'sent'
        AND lead_id::text = current_setting('app.actor_id', true)
        AND EXISTS (
            SELECT 1
            FROM relationships r
            JOIN people p ON p.id = r.lead_id
            WHERE r.lead_id::text = current_setting('app.actor_id', true)
              AND r.contractor_id = pulse_invitations.person_id
              AND r.ended_at IS NULL
              AND r.redacted_at IS NULL
              AND p.role = 'lead'
              AND p.auth_active = true
        )
        AND EXISTS (
            SELECT 1 FROM pulse_templates t
            WHERE t.id = pulse_invitations.template_id
              AND t.active = true
        )
    );

CREATE POLICY pulse_invitations_policy_owner_select ON pulse_invitations
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'pulse_intake_review'
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'policy_owner'
              AND auth_active = true
        )
    );

-- Pulse-token-verifier paths use the dedicated pulse_responder
-- Postgres role, not hr_dashboard_app. The role is granted to the
-- responder; the policies enforce the service-principal actor and
-- the invitation-state predicate.
--
-- The SELECT USING predicate accepts BOTH pre-submit (status='sent',
-- responded_at IS NULL) AND post-submit (status='responded',
-- responded_at IS NOT NULL) states. The latter is necessary because
-- PG re-evaluates the SELECT policy against the new row after an
-- UPDATE — without that branch the responder's own UPDATE would
-- "lose visibility" of the row and PG would reject the modification.
-- The substantive single-use guarantee lives in the service layer's
-- token-resolve query (`WHERE token_hash = $1 ... responded_at IS NULL`)
-- and in the responder UPDATE policy's WITH CHECK (which forbids any
-- transition other than to the responded shape).
CREATE POLICY pulse_invitations_responder_select ON pulse_invitations
    FOR SELECT TO hr_dashboard_pulse_responder
    USING (
        current_setting('app.purpose', true) = 'pulse_submit'
        AND redacted_at IS NULL
        AND expires_at > NOW()
        AND (
            (status = 'sent' AND responded_at IS NULL)
            OR (status = 'responded' AND responded_at IS NOT NULL)
        )
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'service'
              AND auth_active = true
              AND id = '5e7e1ce0-0000-0000-0000-000000000002'::uuid
        )
    );

-- The UPDATE policy's USING must match BOTH the old and the new
-- row (PG requires the modified row to remain visible to the
-- caller). So USING accepts EITHER the pre-submit state
-- (status='sent' / responded_at IS NULL) — used to locate the row
-- — OR the post-submit state (status='responded' /
-- responded_at IS NOT NULL) — required by PG so the post-update
-- row is still visible. WITH CHECK is what actually constrains
-- the transition direction (only the responded shape is allowed).
CREATE POLICY pulse_invitations_responder_update ON pulse_invitations
    FOR UPDATE TO hr_dashboard_pulse_responder
    USING (
        current_setting('app.purpose', true) = 'pulse_submit'
        AND redacted_at IS NULL
        AND expires_at > NOW()
        AND (
            (status = 'sent' AND responded_at IS NULL)
            OR (status = 'responded' AND responded_at IS NOT NULL)
        )
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'service'
              AND auth_active = true
              AND id = '5e7e1ce0-0000-0000-0000-000000000002'::uuid
        )
    )
    WITH CHECK (
        current_setting('app.purpose', true) = 'pulse_submit'
        AND responded_at IS NOT NULL
        AND redacted_at IS NULL
        AND redacted_by IS NULL
        AND status = 'responded'
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'service'
              AND auth_active = true
              AND id = '5e7e1ce0-0000-0000-0000-000000000002'::uuid
        )
    );

CREATE POLICY pulse_invitations_migration_select ON pulse_invitations
    FOR SELECT TO hr_dashboard_migration USING (true);
CREATE POLICY pulse_invitations_migration_update ON pulse_invitations
    FOR UPDATE TO hr_dashboard_migration USING (true) WITH CHECK (true);

GRANT SELECT, INSERT          ON pulse_invitations TO hr_dashboard_app;
GRANT SELECT, UPDATE          ON pulse_invitations TO hr_dashboard_pulse_responder;
GRANT UPDATE                  ON pulse_invitations TO hr_dashboard_migration;

ALTER TABLE pulse_invitations ENABLE ROW LEVEL SECURITY;
ALTER TABLE pulse_invitations FORCE ROW LEVEL SECURITY;

-- ----------------------------------------------------------------------------
-- RLS policies — pulse_responses
-- ----------------------------------------------------------------------------
--
-- Lead SELECT under pulse_view: the parent invitation must be
-- visible to the actor under pulse_view (EXISTS subquery into
-- pulse_invitations). The list-style metric surface does not
-- decrypt free-text bodies; for that, the lead reads a single
-- response via pulse_view_content.
--
-- Lead SELECT under pulse_view_content: same shape, narrower
-- purpose, so the per-content read is audited via audit.ReadRecord.
--
-- Pulse-token-verifier INSERT under pulse_submit: only the
-- service principal in the responder role; the parent invitation
-- must satisfy the same submit predicate as the invitation
-- UPDATE.
--
-- Policy_owner SELECT under pulse_intake_review: review surface.

CREATE POLICY pulse_responses_lead_select_view ON pulse_responses
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'pulse_view'
        AND EXISTS (
            SELECT 1 FROM pulse_invitations pi
            WHERE pi.id = pulse_responses.invitation_id
        )
    );

CREATE POLICY pulse_responses_lead_select_content ON pulse_responses
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'pulse_view_content'
        AND EXISTS (
            SELECT 1
            FROM pulse_invitations pi
            JOIN relationships r ON r.contractor_id = pi.person_id
            JOIN people p ON p.id = r.lead_id
            WHERE pi.id = pulse_responses.invitation_id
              AND pi.redacted_at IS NULL
              AND r.lead_id::text = current_setting('app.actor_id', true)
              AND r.ended_at IS NULL
              AND r.redacted_at IS NULL
              AND p.role = 'lead'
              AND p.auth_active = true
        )
    );

CREATE POLICY pulse_responses_responder_insert ON pulse_responses
    FOR INSERT TO hr_dashboard_pulse_responder
    WITH CHECK (
        current_setting('app.purpose', true) = 'pulse_submit'
        AND redacted_at IS NULL
        AND redacted_by IS NULL
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'service'
              AND auth_active = true
              AND id = '5e7e1ce0-0000-0000-0000-000000000002'::uuid
        )
        AND EXISTS (
            SELECT 1 FROM pulse_invitations pi
            WHERE pi.id = pulse_responses.invitation_id
              AND pi.responded_at IS NULL
              AND pi.redacted_at IS NULL
              AND pi.expires_at > NOW()
              AND pi.status = 'sent'
        )
    );

CREATE POLICY pulse_responses_policy_owner_select ON pulse_responses
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'pulse_intake_review'
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'policy_owner'
              AND auth_active = true
        )
    );

CREATE POLICY pulse_responses_migration_select ON pulse_responses
    FOR SELECT TO hr_dashboard_migration USING (true);
CREATE POLICY pulse_responses_migration_update ON pulse_responses
    FOR UPDATE TO hr_dashboard_migration USING (true) WITH CHECK (true);

GRANT SELECT          ON pulse_responses TO hr_dashboard_app;
GRANT INSERT          ON pulse_responses TO hr_dashboard_pulse_responder;
GRANT UPDATE          ON pulse_responses TO hr_dashboard_migration;

ALTER TABLE pulse_responses ENABLE ROW LEVEL SECURITY;
ALTER TABLE pulse_responses FORCE ROW LEVEL SECURITY;
