-- 033_pulse_team_view_purpose.sql
-- M4.1 slice E fix-up: broaden pulse_invitations + pulse_responses
-- SELECT policies to accept `team_view` for team-member visibility
-- of the aggregate pulse panel.
--
-- The team-page pulse panel (§5) renders three descriptive metrics
-- — latest team average, response rate, 8-week trend — computed
-- from the same pulse_invitations + pulse_responses rows the
-- M3.2a lead-side surfaces use. The aggregate is privacy-safe by
-- construction (cohort floor of 5 + delta suppression); per
-- §5.4 the per-teammate filter is lead-only in v1.
--
-- Migration 020 gates pulse_invitations SELECT to
-- `pulse_view | pulse_send | pulse_view_content` and requires
-- actor==lead-of-contractor. Migration 033 extends both policies
-- to also accept `team_view` when:
--   * actor is the team's lead (actor.id == pulse_invitations.lead_id), OR
--   * actor is an active contractor on the team (relationships
--     row with lead_id==pulse_invitations.lead_id,
--     contractor_id==actor, ended_at IS NULL).
--
-- The row-set widens but not by much: contractors gain visibility
-- to their teammates' (and lead's? no — leads don't receive
-- pulses) invitation rows ONLY for the aggregate computation. The
-- free-text body (value_encrypted) STILL requires
-- pulse_view_content; team_view never unlocks free-text rows.
-- pulse_responses.value_int (the likert score) is readable under
-- team_view but free-text bodies remain audited via
-- pulse_view_content / ReadFreeText, untouched by this migration.
--
-- A3 binding holds: M4.1 introduces NO new audit purpose. The
-- team_view purpose is the read-pair audit unit for the team
-- page (whole detail + standalone pulse fetch); the pulse RLS
-- gate uses the same string to satisfy row-level visibility.
-- No team_pulse purpose, no pulse_view_content audit row from
-- the team-page surface.
--
-- Precedent: M4.1 slice C migration 032 used the same shape to
-- broaden person_profiles SELECT for the team_view purpose.

DROP POLICY pulse_invitations_lead_select ON pulse_invitations;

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

-- Team-aggregate SELECT: actor is a team member (lead or active
-- contractor) AND the invitation's lead_id matches the team's
-- identity. The row-set is the team's invitations; the actor's
-- relationship to those invitations may be peer (contractor
-- reading the aggregate) or owner (lead reading aggregate or
-- per-member filter).
CREATE POLICY pulse_invitations_team_view ON pulse_invitations
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'team_view'
        AND redacted_at IS NULL
        AND (
            -- Actor is the team's lead (lead_id == actor).
            pulse_invitations.lead_id::text = current_setting('app.actor_id', true)
            OR
            -- Actor is an active contractor on the team (the
            -- team is defined by pulse_invitations.lead_id).
            EXISTS (
                SELECT 1 FROM relationships r
                WHERE r.lead_id        = pulse_invitations.lead_id
                  AND r.contractor_id::text = current_setting('app.actor_id', true)
                  AND r.ended_at IS NULL
                  AND r.redacted_at IS NULL
            )
        )
    );

-- pulse_responses team_view SELECT: the response row is visible
-- iff the parent invitation is visible under team_view, AND the
-- response itself is non-redacted. We do NOT widen
-- pulse_responses_lead_select_content — free-text bodies remain
-- pulse_view_content-only and out of reach for the team page.
CREATE POLICY pulse_responses_team_view ON pulse_responses
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'team_view'
        AND redacted_at IS NULL
        AND EXISTS (
            SELECT 1 FROM pulse_invitations pi
             WHERE pi.id = pulse_responses.invitation_id
               AND pi.redacted_at IS NULL
               AND (
                   pi.lead_id::text = current_setting('app.actor_id', true)
                   OR EXISTS (
                       SELECT 1 FROM relationships r
                        WHERE r.lead_id        = pi.lead_id
                          AND r.contractor_id::text = current_setting('app.actor_id', true)
                          AND r.ended_at IS NULL
                          AND r.redacted_at IS NULL
                   )
               )
        )
    );

COMMENT ON POLICY pulse_invitations_team_view ON pulse_invitations IS
'M4.1 slice E: team-aggregate pulse panel reads invitations under purpose=team_view. Lead-of and active-contractor-on the team both qualify; cross-team probes return zero rows. Free-text bodies remain unreachable from this purpose.';

COMMENT ON POLICY pulse_responses_team_view ON pulse_responses IS
'M4.1 slice E: team-aggregate pulse panel reads response rows under purpose=team_view, gated by the parent invitation visibility. The value_encrypted column is NOT decrypted on this path; the service reads only value_int (likert).';

-- Migration-role INSERT policies for test fixtures. Mirror the
-- shape of pulse_invitations_migration_update / select in 020 —
-- the existing migration policies cover SELECT + UPDATE but NOT
-- INSERT (the existing M3.2a integration tests seed invitations
-- via the lead-side InviteService + the responder pool). Slice E
-- tests need to seed responded + expired invitations directly
-- without spinning up the responder service, so we open the
-- INSERT door for the migration role only. The app role's
-- INSERT policy (pulse_invitations_lead_insert) is untouched.

CREATE POLICY pulse_invitations_migration_insert ON pulse_invitations
    FOR INSERT TO hr_dashboard_migration WITH CHECK (true);

CREATE POLICY pulse_responses_migration_insert ON pulse_responses
    FOR INSERT TO hr_dashboard_migration WITH CHECK (true);

GRANT INSERT ON pulse_invitations TO hr_dashboard_migration;
GRANT INSERT ON pulse_responses   TO hr_dashboard_migration;
