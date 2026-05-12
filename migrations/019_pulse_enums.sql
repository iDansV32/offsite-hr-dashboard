-- 019_pulse_enums.sql
-- M3.2a step 1 of 2: enum value additions + purpose registrations +
-- pulse_responder Postgres role.
--
-- These additions need to land in a transaction separate from the one
-- that uses them, for the same reason migration 017 split off the
-- enum extensions for meetings: PostgreSQL does not let an
-- ALTER TYPE ... ADD VALUE be referenced in the same transaction that
-- adds it. Migration 020 creates the pulse_invitations / pulse_questions
-- / pulse_responses tables and seeds a service principal whose role is
-- the existing 'service' value (no new role enum entry needed —
-- migration 017 already added it).
--
-- Design source: docs/M3.2-pulse-design.md v1.1.

-- ----------------------------------------------------------------------------
-- record_type addition
-- ----------------------------------------------------------------------------

-- Pulse responses are their own data type. They are NOT timeline_entries
-- and they are NOT coaching notes. The new enum value lets audit rows
-- and (future) visibility-grant rows reference 'pulse' as a record kind
-- without conflating it with the human-authored coaching surface.
-- See docs/M3.2-pulse-design.md "## Principle: pulse responses are not
-- coaching notes."
ALTER TYPE record_type ADD VALUE 'pulse';

-- ----------------------------------------------------------------------------
-- Purpose registrations
-- ----------------------------------------------------------------------------
--
-- pulse_send           — lead clicks Send; creates an invitation row +
--                        hands off to the mailer. Audit author = lead.
-- pulse_view           — lead reads metric list / recent free-text
--                        previews. List-style; not per-row audited.
-- pulse_view_content   — lead reads a single decrypted free-text body.
--                        Per-read audited via audit.ReadRecord.
-- pulse_submit         — token-validating service path; contractor
--                        submission writes pulse_responses. No human
--                        session; actor is the pulse token verifier
--                        service principal seeded by migration 020.
-- pulse_intake_review  — policy_owner reviews / redacts pulse data.
--                        SELECT/UPDATE policy lands now; the UI is
--                        deferred (Amendment 4 — descriptive only —
--                        and the M2.1-style review queue land in a
--                        later slice).

INSERT INTO purposes (name, description) VALUES
    ('pulse_send',          'Lead creates a pulse invitation for an assigned contractor'),
    ('pulse_view',          'Lead reads pulse metric list and recent free-text previews for a contractor'),
    ('pulse_view_content',  'Lead reads a single decrypted free-text response body'),
    ('pulse_submit',        'Pulse token verifier service writes a contractor response under a single-use token'),
    ('pulse_intake_review', 'Policy owner reviews or redacts a pulse invitation / response');

-- ----------------------------------------------------------------------------
-- pulse_responder Postgres role
-- ----------------------------------------------------------------------------
--
-- The contractor-facing /pulse/{token} POST surface has no authenticated
-- session. It runs as a dedicated Postgres role whose only privileges are
-- the narrow SELECT-by-token-hash + INSERT-response capabilities granted
-- in migration 020. Separating this from hr_dashboard_app means a
-- compromise of the app DB credentials does NOT grant the ability to
-- submit responses under arbitrary tokens, and vice versa.
--
-- The role is NOBYPASSRLS like every other role; its RLS policies
-- (in migration 020) require the pulse-token-verifier service principal
-- as app.actor_id AND purpose='pulse_submit' AND the supplied token to
-- hash-match an unconsumed, unexpired invitation.
--
-- Idempotent: safe to re-run.

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'hr_dashboard_pulse_responder') THEN
        EXECUTE format('CREATE ROLE hr_dashboard_pulse_responder LOGIN PASSWORD %L NOBYPASSRLS',
                       '${HR_PULSE_RESPONDER_PASSWORD}');
    END IF;
END
$$;
