-- migration 027 — M4.3 commit C follow-up: lead UPDATE policies
-- on client_orgs and client_contacts.
--
-- Migration 026 created INSERT + SELECT policies for the lead
-- on these two tables but missed UPDATE. That's load-bearing
-- for two real flows:
--
--   * AddContact with IsPrimary=true: the service runs an
--     UPDATE to clear the previous primary before inserting
--     the new row. Without an UPDATE policy that UPDATE is
--     silently a no-op under RLS, leaving two primary contacts.
--   * Future "rename client" or "edit contact details" flows
--     (out of scope for commit C but the policy is binding).
--
-- The UPDATE policies match the INSERT policy shape: actor must
-- be the row creator AND a lead with auth_active=true, under
-- purpose=client_write. created_by is pinned immutable via
-- WITH CHECK (which the existing offers_lead_update mirrors).

CREATE POLICY client_orgs_lead_update ON client_orgs
    FOR UPDATE TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'client_write'
        AND created_by::text = current_setting('app.actor_id', true)
        AND redacted_at IS NULL
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'lead'
              AND auth_active = true
        )
    )
    WITH CHECK (
        current_setting('app.purpose', true) = 'client_write'
        AND created_by::text = current_setting('app.actor_id', true)
    );

CREATE POLICY client_contacts_lead_update ON client_contacts
    FOR UPDATE TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'client_write'
        AND created_by::text = current_setting('app.actor_id', true)
        AND redacted_at IS NULL
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'lead'
              AND auth_active = true
        )
    )
    WITH CHECK (
        current_setting('app.purpose', true) = 'client_write'
        AND created_by::text = current_setting('app.actor_id', true)
    );

COMMENT ON POLICY client_orgs_lead_update ON client_orgs IS
'M4.3 commit C — lead can UPDATE their own client_orgs under client_write. Backfilled from migration 026 which only created INSERT + SELECT policies.';

COMMENT ON POLICY client_contacts_lead_update ON client_contacts IS
'M4.3 commit C — lead can UPDATE their own client_contacts under client_write. Needed by AddContact when toggling is_primary on a re-assignment.';
