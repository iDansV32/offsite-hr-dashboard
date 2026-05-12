-- migration 023 — M3.4.1 Stage 2: extend audit.transcript_fetches
-- to cover Fireflies summary fetches alongside transcripts.
--
-- M3.4.1 Stage 2 surfaces Fireflies-native summary fields
-- (overview, short_summary, action_items, topics_discussed,
-- outline) live on the meeting detail page. Like transcripts,
-- the content is fetched on demand, held in process memory for
-- one render, and NEVER persisted in our DB. Like transcripts,
-- each fetch attempt lands one audit row recording bytes +
-- outcome + (actor, meeting, request) — content is never in
-- the audit row.
--
-- Rather than create a near-identical audit.summary_fetches
-- table, we add a fetch_kind discriminator column. Existing
-- transcript rows default to 'transcript'; Stage 2 summary
-- fetches write 'summary'. Same RLS shape (app INSERT-only
-- with actor_id tx-binding; migration SELECT for ops).

ALTER TABLE audit.transcript_fetches
    ADD COLUMN fetch_kind TEXT NOT NULL DEFAULT 'transcript'
    CHECK (fetch_kind IN ('transcript', 'summary'));

COMMENT ON COLUMN audit.transcript_fetches.fetch_kind IS
'M3.4.1 Stage 2+ discriminator. ''transcript'' for Stage 3 sentence fetches (migration 022). ''summary'' for Stage 2 Fireflies-native summary fetches (migration 023). Both kinds share the same audit shape; content is never stored in either case.';

CREATE INDEX transcript_fetches_kind ON audit.transcript_fetches (fetch_kind);

-- The existing RLS policies on audit.transcript_fetches
-- (app INSERT-only with actor_id check; migration SELECT)
-- remain unchanged. The fetch_kind column is part of the
-- INSERT body; the app role can write rows with either kind
-- as long as the actor_id matches the tx-bound setting.
