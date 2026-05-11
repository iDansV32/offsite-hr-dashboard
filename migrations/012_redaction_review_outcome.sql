-- 012_redaction_review_outcome.sql
-- M2.1: redaction review queue.
--
-- Adds a 'rejected_request' write_outcome so the audit row for
-- "policy_owner closed a pending redaction request with outcome=
-- rejected" has a canonical value. The note itself is NOT redacted —
-- the resolution row records the rejection and the queue stops
-- surfacing the request.
--
-- The ALTER TYPE / DROP-and-recreate CHECK pattern matches
-- 008_redaction_path.sql. PG won't accept a new enum literal in the
-- same transaction it was added, so the constraint uses ::text casts.

ALTER TYPE audit.write_outcome ADD VALUE 'rejected_request';

ALTER TABLE audit.write_attempts
    DROP CONSTRAINT write_attempts_decision_outcome_consistency;

ALTER TABLE audit.write_attempts
    ADD CONSTRAINT write_attempts_decision_outcome_consistency CHECK (
        (decision::text LIKE 'allow%' AND outcome::text IN ('created', 'create_failed', 'redacted', 'rejected_request'))
        OR (decision::text LIKE 'deny%' AND outcome::text = 'denied')
    );
