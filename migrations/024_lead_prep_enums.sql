-- migration 024 — M3.4.1 Stage 4: enum + purpose seeds for the
-- lead-prep artifact.
--
-- Adds:
--   * record_type ADD VALUE 'meeting_call_review' so audit
--     write/read paths can reference the persisted artifact.
--   * Two new purposes:
--       call_review_generate — POST /meetings/{id}/lead-prep
--       call_review_view     — GET  /meetings/{id}/lead-prep
--     audit.write_attempts.purpose_name + audit.read_*_purpose_name
--     have FKs to purposes(name); without these rows the generate
--     path's audit write fails with a FK violation.
--
-- ALTER TYPE ... ADD VALUE must run in its own migration step —
-- Postgres doesn't allow it inside the same transaction as DDL
-- that USES the new value. Migration 025 lands the table + RLS
-- policies that reference 'meeting_call_review' via the
-- audit.write_attempts.record_type column.
--
-- Same split-pattern as migrations 017 (meetings_enums) +
-- 019 (pulse_enums); the purpose-seed pattern matches 017's
-- INSERT INTO purposes after the enum extension.

ALTER TYPE record_type ADD VALUE IF NOT EXISTS 'meeting_call_review';

INSERT INTO purposes (name, description) VALUES
    ('call_review_generate', 'Lead triggers a structured lead-prep review for a meeting (LLM call + persisted artifact)'),
    ('call_review_view',     'Lead reads a previously generated lead-prep review')
ON CONFLICT (name) DO NOTHING;
