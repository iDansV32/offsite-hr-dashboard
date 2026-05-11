-- 017_meetings_enums.sql
-- M3.1a part 1 of 2: enum value additions + purpose registrations.
--
-- These additions need to land in a transaction separate from the one
-- that uses them, because PostgreSQL does not let an ALTER TYPE ... ADD
-- VALUE be referenced in the same transaction that adds it. Migration
-- 018 creates the meeting_records and meeting_participants tables and
-- seeds a service principal whose role is the newly added 'service'
-- value; both depend on the new values existing and being committed.
--
-- Design source: docs/M3.0-fireflies-design.md v1.1.

-- ----------------------------------------------------------------------------
-- record_type + person_role additions
-- ----------------------------------------------------------------------------

-- Meetings ride the timeline conceptually (they're things that happened
-- about a contractor) but they are NOT coaching notes. The new enum
-- value lets future audit / grant rows reference 'meeting' as a record
-- kind. Meeting records do not live in timeline_entries, however —
-- they have their own table with their own RLS (see migration 018).
-- Rule Zero: a Fireflies-derived record can never be confused with a
-- human-authored coaching note.
ALTER TYPE record_type ADD VALUE 'meeting';

-- Service principal identity for the Fireflies sync. Distinct from
-- human roles (contractor, lead, admin, policy_owner) so RLS can gate
-- ingest writes on actor.role='service'. There is exactly one service
-- principal in M3.1a (the sync runner); future ingest paths (calendar,
-- pulse-token verifier, etc.) get their own rows.
ALTER TYPE person_role ADD VALUE 'service';

-- ----------------------------------------------------------------------------
-- Purpose registrations
-- ----------------------------------------------------------------------------
--
-- fireflies_ingest        — the sync service writes meeting metadata.
-- meeting_view            — a lead (or admin) reads meeting metadata.
-- meeting_intake_review   — a policy_owner reviews ambiguous /
--                           unmatched meetings (subject_person_id IS NULL).
--
-- These follow the same registration discipline as M1/M2 purposes:
-- every audited operation declares a purpose, and the purpose must be
-- present in the purposes table before RLS will accept it.

INSERT INTO purposes (name, description) VALUES
    ('fireflies_ingest',      'Service principal writes Fireflies meeting metadata'),
    ('meeting_view',          'Lead or admin reads meeting metadata for a contractor'),
    ('meeting_intake_review', 'Policy owner reviews ambiguous or unmatched meetings');
