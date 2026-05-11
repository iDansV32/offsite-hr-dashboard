-- 008_redaction_path.sql
-- Step 6: redaction/tombstone write path. Policy-owner only, audited,
-- and constrained at the database layer to touch only the redaction
-- columns (redacted_at, redacted_by). Body and metadata are untouched —
-- tombstone at M1 means "hide body via display logic and mark redacted,"
-- not cryptographic erasure. Secure deletion is a later retention
-- policy feature.
--
-- What this migration changes:
--   * Adds 'redacted' to audit.write_outcome and widens the CHECK
--     constraint on audit.write_attempts so allow_* decisions can pair
--     with outcome='redacted'.
--   * Retires the migration-scoped UPDATE convenience policy from step
--     5. Migration role no longer has any UPDATE capability on
--     timeline_entries. Production redaction goes through the app role
--     under the new policy below.
--   * Adds a narrow policy_owner SELECT policy on timeline_entries,
--     scoped to the note_redact purpose. Lets the policy_owner load
--     the record for the audit row and decide whether it's already
--     redacted.
--   * Adds a policy_owner UPDATE policy on timeline_entries, scoped to
--     the note_redact purpose. WITH CHECK enforces that the new row
--     has redacted_at + redacted_by set, and redacted_by matches the
--     current actor.
--   * Grants column-level UPDATE (redacted_at, redacted_by) on
--     timeline_entries to the app role. The app role CANNOT update any
--     other columns — body, kind, subject_person_id, author_id, and so
--     on are immutable from the app side, even with the UPDATE policy.

-- ----------------------------------------------------------------------------
-- Extend write_outcome enum and the consistency CHECK
-- ----------------------------------------------------------------------------
-- ALTER TYPE ADD VALUE works inside a transaction in PG 12+, but new
-- values cannot be used as literals in the same transaction. The CHECK
-- below uses ::text casts so it doesn't require 'redacted' to be a
-- live enum value at constraint creation time.
ALTER TYPE audit.write_outcome ADD VALUE 'redacted';

ALTER TABLE audit.write_attempts
    DROP CONSTRAINT write_attempts_decision_outcome_consistency;

ALTER TABLE audit.write_attempts
    ADD CONSTRAINT write_attempts_decision_outcome_consistency CHECK (
        (decision::text LIKE 'allow%' AND outcome::text IN ('created', 'create_failed', 'redacted'))
        OR (decision::text LIKE 'deny%' AND outcome::text = 'denied')
    );

-- ----------------------------------------------------------------------------
-- Retire the step-5 migration-scoped UPDATE convenience policy
-- ----------------------------------------------------------------------------
-- Drop the row-level policy that gave the migration role a broad UPDATE
-- bypass. With FORCE RLS and no UPDATE policy targeting the migration
-- role, any UPDATE statement issued under that role now matches zero
-- rows — the migration role can no longer write redaction fields via
-- direct SQL.
--
-- We intentionally do NOT revoke the migration role's table-level
-- UPDATE *privilege*. Postgres uses the privilege as part of internal
-- FK enforcement (the `FOR KEY SHARE` lock the coaching_notes →
-- timeline_entries FK takes during INSERT requires it on the
-- referenced-table owner). Revoking the privilege turns every
-- coaching-note write into a permission-denied error. Keeping the
-- privilege without a policy is the correct combination: the privilege
-- satisfies the FK machinery, the absent policy ensures no real rows
-- can be mutated.
DROP POLICY timeline_entries_migration_update ON timeline_entries;

-- ----------------------------------------------------------------------------
-- Policy-owner SELECT and UPDATE policies on timeline_entries
-- ----------------------------------------------------------------------------
-- Both are scoped to the note_redact purpose: the policy_owner doesn't
-- get blanket visibility, only during a redaction operation. The
-- policies stack with the existing grant-based SELECT (Postgres ORs
-- permissive policies), so a leader's grant-based read path is
-- unaffected.

CREATE POLICY timeline_entries_policy_owner_select ON timeline_entries
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'note_redact'
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'policy_owner'
              AND auth_active = true
        )
    );

CREATE POLICY timeline_entries_policy_owner_update ON timeline_entries
    FOR UPDATE TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'note_redact'
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'policy_owner'
              AND auth_active = true
        )
    )
    WITH CHECK (
        current_setting('app.purpose', true) = 'note_redact'
        AND redacted_at IS NOT NULL
        AND redacted_by IS NOT NULL
        AND redacted_by::text = current_setting('app.actor_id', true)
    );

-- ----------------------------------------------------------------------------
-- Column-level UPDATE grant
-- ----------------------------------------------------------------------------
-- The app role can UPDATE ONLY these two columns. Attempting to update
-- any other column (body via coaching_notes, kind, subject_person_id,
-- author_id, etc.) fails at the privilege layer regardless of what the
-- RLS policy says. This is the second of two locks on "redaction must
-- update only redaction fields": the policy enforces the intent, the
-- column-level grant enforces the surface.
GRANT UPDATE (redacted_at, redacted_by) ON timeline_entries TO hr_dashboard_app;
