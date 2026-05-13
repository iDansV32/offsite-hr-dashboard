-- 032_person_profiles_team_view_purpose.sql
-- M4.1 slice C fix-up: broaden person_profiles SELECT policies
-- to also accept `team_view`.
--
-- The team roster surface (slice C) needs each member's
-- person_profiles row (position_title, current_location,
-- hometown, hire_date, profile_photo_url, team_name) so the
-- roster card can render without a separate audited bio_view
-- per member. Per A3, the page audits one team_view auth +
-- delivery pair; the per-card render does NOT emit additional
-- audit rows (the data is part of the team-detail payload).
--
-- Migration 029 + 030 gated person_profiles SELECT to
-- `bio_view` (lead-of) and `bio_view | bio_write` (self). This
-- migration extends both policies to also accept `team_view`,
-- so the team service can load profile fields for the actor's
-- teammates under the team-page purpose. The membership
-- boundary the policy already enforces (self OR lead-of)
-- remains untouched — `team_view` does NOT widen the row set,
-- only the purpose set that may read it.
--
-- Precedent: migration 030 used the same shape (a single
-- DROP/CREATE pair) to widen `person_profiles_self_select` to
-- also accept `bio_write`. Migration 027 did the same for
-- M4.3's lead-update purposes. This is the third instance of
-- the pattern.
--
-- Cross-stewardship still 404s: a contractor of L1 querying
-- L2's team_name still fails the lead_select EXISTS predicate
-- because there is no relationships row joining them. The
-- broadening is purpose-only.
--
-- Forward-compat note: when the future per-teammate pulse-
-- filter consent surface lands (§5.4 binding), that purpose
-- will need its own broadening pass, but it's not in v1.

DROP POLICY person_profiles_self_select ON person_profiles;

CREATE POLICY person_profiles_self_select ON person_profiles
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) IN ('bio_view', 'bio_write', 'team_view')
        AND person_id::text = current_setting('app.actor_id', true)
        AND redacted_at IS NULL
    );

DROP POLICY person_profiles_lead_select ON person_profiles;

CREATE POLICY person_profiles_lead_select ON person_profiles
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) IN ('bio_view', 'team_view')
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

-- New: contractor SELECTs teammate / lead profiles via team_view.
-- The contractor cannot use lead_select (that targets actor-is-
-- lead-of-target). For the team roster, the contractor needs to
-- read:
--   * their lead's profile (team_name lives there + the lead's
--     own roster-card body fields);
--   * other contractors on the same team (sibling teammates).
--
-- The predicate: actor is an active contractor under some lead
-- L (`relationships(contractor_id=actor, lead_id=L, ended_at IS
-- NULL)`), AND the target person_id is either L itself or
-- another active contractor of L.
CREATE POLICY person_profiles_teammate_select ON person_profiles
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'team_view'
        AND redacted_at IS NULL
        AND EXISTS (
            SELECT 1
            FROM relationships own
            WHERE own.contractor_id::text = current_setting('app.actor_id', true)
              AND own.ended_at IS NULL
              AND own.redacted_at IS NULL
              AND (
                  -- target is the actor's lead
                  person_profiles.person_id = own.lead_id
                  -- OR target is another active contractor of that lead
                  OR EXISTS (
                      SELECT 1 FROM relationships sib
                      WHERE sib.lead_id = own.lead_id
                        AND sib.contractor_id = person_profiles.person_id
                        AND sib.ended_at IS NULL
                        AND sib.redacted_at IS NULL
                  )
              )
        )
    );

COMMENT ON POLICY person_profiles_teammate_select ON person_profiles IS
'M4.1 slice C: contractor reading the team roster sees their lead and sibling-contractor profile rows under purpose=team_view. The active-relationship gate is the membership boundary; cross-team probes still return zero rows (no relationships join).';
