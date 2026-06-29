-- migration 042 — NEW-003: scope the pulse-responder SELECT on people
--
-- The unauthenticated /pulse/{token} POST surface runs as the
-- hr_dashboard_pulse_responder role. migration 020 gave that role a
-- standing policy `people_responder_select ... USING (true)`, which let
-- the ONLY internet-facing DB role read every row of the people identity
-- table. The role does not need that: its purpose is to confirm the
-- bound actor IS the seeded pulse-token-verifier service principal. The
-- EXISTS subqueries in the responder policies on pulse_invitations /
-- pulse_responses match a single row, WHERE id = current_setting(
-- 'app.actor_id'); the responder handler (internal/pulse/respond.go)
-- discards the lead id and never SELECTs people directly.
--
-- This migration narrows the policy so the responder may read only a
-- SERVICE-PRINCIPAL row whose id matches the bound actor — the SAME
-- predicate the responder's own pulse_invitations / pulse_responses
-- policies already use (`id = app.actor_id AND role = 'service'`,
-- migration 020). The `role = 'service'` clause is load-bearing: without
-- it, the policy is `id = app.actor_id`, and a responder-role session
-- (which sets app.actor_id) could read ANY single human row by binding
-- that person's id — not a service-principal-only read. With the clause,
-- binding a human id returns zero rows (humans are not role='service'),
-- so a compromised responder can reach at most the service-account rows,
-- never human PII. With app.actor_id unset the predicate matches nothing
-- (fail closed). The table-level GRANT from migration 020 is retained.
--
-- Three-doc gate (AGENTS.md rule 2): Doc 3 (access-control fixture
-- matrix) AND Doc 2 (threat model, the M3.2a unauthenticated-POST
-- residual) are both amended in this change to record the scoped
-- responder SELECT on people. No decision/response codes change
-- (AGENTS.md rule 6).
--
-- Run as hr_dashboard_migration. Idempotent: drops the existing policy
-- before recreating, so re-running converges on the scoped policy.

DROP POLICY IF EXISTS people_responder_select ON people;

CREATE POLICY people_responder_select ON people
    FOR SELECT TO hr_dashboard_pulse_responder
    USING (
        id::text = current_setting('app.actor_id', true)
        AND role = 'service'
    );
