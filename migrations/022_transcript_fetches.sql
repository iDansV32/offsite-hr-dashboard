-- migration 022 — M3.4.1 Stage 3: audit.transcript_fetches.
--
-- Stage 3 surfaces Fireflies transcript sentences to leads on
-- demand. The transcript body is fetched live (in-process memory)
-- and NEVER persisted in our DB — that's the M3.4 v1.2 §1 +
-- constraint 10 binding from docs/M3.4.1-meeting-detail-page-design.md.
--
-- What IS persisted is this audit row per fetch attempt: who
-- triggered it, which meeting, how many bytes came back, and the
-- outcome. The content itself never lands here. The schema
-- mirrors the design sketch at docs/M3.4-call-review-design.md
-- lines 732-744 (with the explicit CHECK constraint on
-- fetch_outcome enforcing the documented enum).
--
-- RLS shape: app role can INSERT (under tx-bound app.actor_id)
-- but cannot SELECT. The audit log is forensic — only the
-- migration role reads it via ops tools.

CREATE TABLE audit.transcript_fetches (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    request_id           UUID NOT NULL UNIQUE,
    actor_id             UUID NOT NULL REFERENCES public.people(id),
    fireflies_meeting_id TEXT NOT NULL,
    meeting_record_id    UUID REFERENCES public.meeting_records(id),
    bytes_fetched        INT NOT NULL DEFAULT 0
        CHECK (bytes_fetched >= 0),
    fetch_outcome        TEXT NOT NULL
        CHECK (fetch_outcome IN ('delivered', 'failed', 'timeout')),
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX transcript_fetches_actor   ON audit.transcript_fetches (actor_id);
CREATE INDEX transcript_fetches_created ON audit.transcript_fetches (created_at);
CREATE INDEX transcript_fetches_meeting ON audit.transcript_fetches (meeting_record_id)
    WHERE meeting_record_id IS NOT NULL;

ALTER TABLE audit.transcript_fetches ENABLE ROW LEVEL SECURITY;
ALTER TABLE audit.transcript_fetches FORCE ROW LEVEL SECURITY;

-- The app role can INSERT only — it cannot read its own audit
-- trail. The tx-bound actor_id setting must match the row's
-- actor_id (WITH CHECK), preventing a malicious or buggy code
-- path from logging an audit row under a different actor.
CREATE POLICY transcript_fetches_app_insert ON audit.transcript_fetches
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        actor_id::text = current_setting('app.actor_id', true)
    );

-- Migration role can SELECT (ops + forensics). No INSERT/UPDATE
-- to the migration role — audit rows must come from real
-- application actor flows.
CREATE POLICY transcript_fetches_migration_select ON audit.transcript_fetches
    FOR SELECT TO hr_dashboard_migration USING (true);

GRANT INSERT ON audit.transcript_fetches TO hr_dashboard_app;
GRANT SELECT ON audit.transcript_fetches TO hr_dashboard_migration;

COMMENT ON TABLE audit.transcript_fetches IS
'M3.4.1 Stage 3 — one row per Fireflies transcript fetch. Append-only. Body content is NEVER stored here; only bytes_fetched + fetch_outcome + (actor, meeting, request) provenance. RLS: app INSERT-only with actor_id tx-binding; migration SELECT for ops.';
