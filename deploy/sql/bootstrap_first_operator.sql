-- One-off production bootstrap for the first human lead.
--
-- Run this only after migrations have completed on a fresh production DB.
-- It deliberately creates:
--   1. One inactive admin "bootstrap grantor" row. This is not a login.
--   2. One active lead row for the first real offsite.com operator.
--   3. One invite_manager capability grant from the grantor to the lead.
--
-- Why two people rows? person_capabilities.pc_grantor_distinct refuses
-- self-grants of invite_manager. That is the right invariant; do not
-- bypass it to make bootstrap look tidier.
--
-- Example:
--   psql "$DATABASE_URL" \
--     -v bootstrap_lead_email='madison@offsite.com' \
--     -v bootstrap_lead_name='Madison Crane' \
--     -f deploy/sql/bootstrap_first_operator.sql

\set ON_ERROR_STOP on

\if :{?bootstrap_lead_email}
\else
\echo 'missing required variable: -v bootstrap_lead_email=madison@offsite.com'
\quit 1
\endif

\if :{?bootstrap_lead_name}
\else
\set bootstrap_lead_name 'Madison Crane'
\endif

\if :{?bootstrap_grantor_name}
\else
\set bootstrap_grantor_name 'Production Bootstrap Grantor'
\endif

\if :{?bootstrap_grant_reason}
\else
\set bootstrap_grant_reason 'Production bootstrap: first lead needs invite_manager so all later accounts enter through the audited invite flow.'
\endif

BEGIN;

CREATE TEMP TABLE bootstrap_first_operator_input (
    lead_email text NOT NULL CHECK (lead_email ~ '^[^@]+@offsite\.com$'),
    lead_name text NOT NULL CHECK (length(lead_name) BETWEEN 1 AND 200),
    grantor_name text NOT NULL CHECK (length(grantor_name) BETWEEN 1 AND 200),
    grant_reason text NOT NULL CHECK (length(grant_reason) BETWEEN 1 AND 500)
) ON COMMIT DROP;

INSERT INTO bootstrap_first_operator_input
    (lead_email, lead_name, grantor_name, grant_reason)
VALUES
    (
        lower(:'bootstrap_lead_email'),
        :'bootstrap_lead_name',
        :'bootstrap_grantor_name',
        :'bootstrap_grant_reason'
    );

WITH bootstrap_grantor AS (
    INSERT INTO people (role, display_name, identity_source, auth_active, email)
    SELECT 'admin', grantor_name, 'magic_link', false, NULL
      FROM bootstrap_first_operator_input
    RETURNING id
),
bootstrap_lead AS (
    INSERT INTO people (role, display_name, identity_source, auth_active, email)
    SELECT 'lead', lead_name, 'google_workspace', true, lead_email
      FROM bootstrap_first_operator_input
    RETURNING id
),
capability_grant AS (
    INSERT INTO person_capabilities
        (person_id, capability, granted_by, granted_reason)
    SELECT bootstrap_lead.id,
           'invite_manager',
           bootstrap_grantor.id,
           input.grant_reason
      FROM bootstrap_lead, bootstrap_grantor, bootstrap_first_operator_input input
    RETURNING id
)
SELECT 'bootstrap_grantor_id' AS key, id::text AS value FROM bootstrap_grantor
UNION ALL
SELECT 'bootstrap_lead_id', id::text FROM bootstrap_lead
UNION ALL
SELECT 'invite_manager_grant_id', id::text FROM capability_grant;

COMMIT;

-- Expected verification after the lead signs in once:
--   SELECT p.id, p.role, p.display_name, p.email, p.auth_active
--     FROM people p
--    WHERE lower(p.email) = lower(:'bootstrap_lead_email');
--
--   SELECT provider, email, email_verified, last_seen_at
--     FROM person_identities
--    WHERE person_id = (
--          SELECT id FROM people
--           WHERE lower(email) = lower(:'bootstrap_lead_email')
--             AND redacted_at IS NULL
--    );
