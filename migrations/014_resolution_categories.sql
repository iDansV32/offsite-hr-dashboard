-- 014_resolution_categories.sql
-- M2.2c: structured resolution categories + optional encrypted notes
-- on redaction-request resolutions.
--
-- Resolution rows previously carried only a free-text `detail` column.
-- That's useful for audit-style "what was the verbatim rationale" but
-- it doesn't give the policy_owner queue a clean way to surface
-- *why* a request was resolved in the Resolved tab. The category
-- enum is a small, modest vocabulary — six values explicitly chosen
-- to explain the policy decision, not to become a legal taxonomy.
--
-- notes_encrypted is the optional internal-policy text. Encrypted at
-- rest with the existing M1 key — same future-hardening caveat as
-- the redaction-request justifications.

CREATE TYPE resolution_category AS ENUM (
    'record_inaccurate',
    'inappropriate_content',
    'insufficient_basis',
    'duplicate_request',
    'policy_not_met',
    'other'
);

-- Two-step add: NOT NULL DEFAULT 'other' so existing rows get a value
-- (Postgres 10+ stores the default in pg_attribute without doing a
-- table rewrite, which sidesteps FORCE RLS — a regular UPDATE here
-- would match zero rows under the migration role's policy set), then
-- DROP DEFAULT so future inserts must supply the category explicitly.
ALTER TABLE redaction_request_resolutions
    ADD COLUMN resolution_category resolution_category NOT NULL DEFAULT 'other';

ALTER TABLE redaction_request_resolutions
    ALTER COLUMN resolution_category DROP DEFAULT;

ALTER TABLE redaction_request_resolutions
    ADD COLUMN notes_encrypted BYTEA;
