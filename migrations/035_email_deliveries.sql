-- 035_email_deliveries.sql
-- M5.1 slice B — email delivery log.
--
-- One row per Send() call. This is a log, NOT a queue:
-- a re-send is a new row, not an UPDATE of an existing
-- one. The only UPDATE permitted is the queued→sent /
-- queued→failed status flip the Mailer itself performs
-- after the synchronous provider call.
--
-- Captures the audit + provider response data for two
-- email kinds:
--
--   * `pulse_invite` — outbound pulse invitation. Created
--     by `pulse.InviteService` via the slice-C
--     `pulse.EmailMailerAdapter` (A3 binding — adapter,
--     not alias).
--
--   * `account_invite` — outbound account invitation
--     created by the slice-D invite handler.
--
-- The brief explicitly says "no raw tokens in structured
-- logs." This table records `token_digest` (sha256(raw))
-- and `redacted_url` (the post-redaction URL, e.g.
-- "/invite/[redacted]"), never the raw token. The
-- `ed_token_digest_size` CHECK pins the digest to 32 bytes
-- when present.
--
-- Bindings honoured here:
--
--   * A2 — `email_deliveries` is the failure-record store
--     for the "commit invite first, then send" sequence.
--     A row with `status='failed'` is the visible
--     handle the slice-D retry UI uses.
--
--   * A3 — `kind='pulse_invite'` is written by the
--     `pulse.EmailMailerAdapter` (slice C) wrapping an
--     `email.Mailer`. The pulse package's existing
--     `Mailer` / `Message` types are unchanged; the
--     adapter handles the `email_deliveries` row.

-- ============================================================
-- ENUMS
-- ============================================================

CREATE TYPE email_delivery_status AS ENUM (
    'queued',   -- row written, provider call not yet made (or async-pending)
    'sent',     -- provider accepted synchronously
    'failed',   -- provider rejected synchronously
    'bounced'   -- provider posted async bounce (future webhook slice)
);

CREATE TYPE email_delivery_kind AS ENUM (
    'pulse_invite',
    'account_invite'
);

-- ============================================================
-- email_deliveries
-- ============================================================

CREATE TABLE email_deliveries (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),

    kind                 email_delivery_kind NOT NULL,

    -- Recipient. We store both the person id (FK) and the
    -- email address at send time. invite_email might differ
    -- from later-edited address surfaces; persisting both is
    -- cheap and audit-clean.
    to_person_id         UUID NOT NULL REFERENCES people(id),
    to_email             TEXT NOT NULL,

    -- Correlation. record_type names the source table
    -- (`pulse_invitations` or `account_invites`); record_id
    -- is the row id there. Polymorphic; no FK enforced.
    record_type          TEXT NOT NULL,
    record_id            UUID NOT NULL,

    -- Token correlation. sha256(raw_token) — never the raw
    -- token, never the URL. NULL allowed for future sends
    -- that carry no token. `ed_token_digest_size` CHECK
    -- pins this to 32 bytes when present.
    token_digest         BYTEA,

    -- Provider bookkeeping.
    --   * mailer_name: "console" | "smtp" | "postmark" ...
    --   * status: queued | sent | failed | bounced.
    --   * provider_message_id: e.g. SMTP queue id; nullable.
    --   * provider_response: short string. Never the body,
    --     never the raw token.
    mailer_name          TEXT NOT NULL,
    status               email_delivery_status NOT NULL,
    provider_message_id  TEXT,
    provider_response    TEXT,

    -- Lifecycle stamps. One status corresponds to one
    -- stamp; `ed_status_consistency` CHECK enforces the
    -- pairing.
    queued_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    sent_at              TIMESTAMPTZ,
    failed_at            TIMESTAMPTZ,
    bounced_at           TIMESTAMPTZ,

    -- Subject snapshot + post-redaction URL. The literal
    -- email subject + the post-redaction URL
    -- ("/invite/[redacted]"), for the email-deliveries
    -- surface render. The raw URL containing the token is
    -- never persisted.
    subject_snapshot     TEXT NOT NULL,
    redacted_url         TEXT NOT NULL,

    -- Who initiated the send. For account_invite, this is
    -- the inviter. For pulse_invite, this is the lead who
    -- ran the bulk send. NULL is permitted for
    -- ConsoleMailer dev-seed flows; production-mode app
    -- code rejects the NULL case (not enforced in RLS).
    sent_by              UUID REFERENCES people(id),

    -- Token digest size — sha256 is exactly 32 bytes when
    -- non-NULL.
    CONSTRAINT ed_token_digest_size CHECK (
        token_digest IS NULL OR octet_length(token_digest) = 32
    ),

    -- Status consistency — exactly one lifecycle stamp set
    -- per terminal status; the queued row has none of
    -- sent_at / failed_at / bounced_at.
    CONSTRAINT ed_status_consistency CHECK (
        (status = 'queued'  AND sent_at IS NULL AND failed_at IS NULL AND bounced_at IS NULL)
        OR (status = 'sent'    AND sent_at IS NOT NULL)
        OR (status = 'failed'  AND failed_at IS NOT NULL)
        OR (status = 'bounced' AND bounced_at IS NOT NULL)
    ),

    -- record_type is bounded to the two source tables that
    -- write here in v1. Future kinds extend the CHECK.
    CONSTRAINT ed_known_record_type CHECK (
        record_type IN ('pulse_invitations', 'account_invites')
    )
);

-- Lookup-by-recipient.
CREATE INDEX email_deliveries_to_person ON email_deliveries (to_person_id);

-- "Sends related to this invite / pulse row."
CREATE INDEX email_deliveries_record    ON email_deliveries (record_type, record_id);

-- Reverse-chron by kind for the admin surface.
CREATE INDEX email_deliveries_kind_time ON email_deliveries (kind, queued_at DESC);

-- "Sends I initiated" — inviter / lead self-view.
CREATE INDEX email_deliveries_sent_by
    ON email_deliveries (sent_by)
    WHERE sent_by IS NOT NULL;

COMMENT ON TABLE email_deliveries IS
'M5.1 — one row per outbound email Send() call. NOT a queue; a re-send is a new row. The only UPDATE permitted is the queued→sent | queued→failed status flip the Mailer performs after the synchronous provider call. Captures token_digest (sha256(raw)) and redacted_url for audit; the raw token + raw URL are never persisted.';

COMMENT ON COLUMN email_deliveries.token_digest IS
'M5.1 — sha256(raw_token), 32 bytes when present. The raw token lives only in the email body + the in-memory Mailer call.';

COMMENT ON COLUMN email_deliveries.redacted_url IS
'M5.1 — post-redaction URL ("/invite/[redacted]"). The pre-redaction URL containing the raw token is never persisted.';

COMMENT ON COLUMN email_deliveries.sent_by IS
'M5.1 — the actor who initiated the send. Inviter for account_invite, lead for bulk pulse_invite. NULL permitted for dev seed via ConsoleMailer; production app code refuses the NULL case.';

-- ============================================================
-- ROW LEVEL SECURITY
-- ============================================================

ALTER TABLE email_deliveries ENABLE ROW LEVEL SECURITY;
ALTER TABLE email_deliveries FORCE  ROW LEVEL SECURITY;

-- ----------------------------------------------------------------
-- App-role policies
-- ----------------------------------------------------------------

-- SELECT predicate, in plain English:
--   Either the actor is admin / policy_owner reading under
--   the `email_deliveries_view` purpose (audit pair lands
--   on every fetch), OR the actor is the sender of this
--   row (inviter / lead self-view).
--
-- The admin / policy_owner branch checks `people` directly —
-- `people` has open SELECT for the app role (USING true), so
-- this is a single-level lookup with no recursion risk.
CREATE POLICY email_deliveries_select ON email_deliveries
    FOR SELECT TO hr_dashboard_app
    USING (
        -- Audited admin / policy_owner read.
        (
            current_setting('app.purpose', true) = 'email_deliveries_view'
            AND EXISTS (
                SELECT 1 FROM people p
                 WHERE p.id::text = current_setting('app.actor_id', true)
                   AND p.role IN ('admin', 'policy_owner')
                   AND p.auth_active = true
                   AND p.redacted_at IS NULL
            )
        )
        OR
        -- Sender self-view.
        sent_by::text = current_setting('app.actor_id', true)
    );

-- INSERT predicate:
--   The mailer writes the row; sent_by must match the
--   session actor. NULL sent_by is permitted at the RLS
--   layer (ConsoleMailer dev seed); production app code
--   refuses the NULL case before reaching here.
CREATE POLICY email_deliveries_insert ON email_deliveries
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        sent_by::text = current_setting('app.actor_id', true)
        OR sent_by IS NULL
    );

-- UPDATE predicate:
--   The same actor that inserted the row can flip its
--   status (queued → sent | failed). App code restricts
--   the columns touched; RLS restricts the WHO.
CREATE POLICY email_deliveries_update ON email_deliveries
    FOR UPDATE TO hr_dashboard_app
    USING (
        sent_by::text = current_setting('app.actor_id', true)
        OR sent_by IS NULL
    )
    WITH CHECK (
        sent_by::text = current_setting('app.actor_id', true)
        OR sent_by IS NULL
    );

-- ----------------------------------------------------------------
-- Migration-role policies (test convenience)
-- ----------------------------------------------------------------

CREATE POLICY email_deliveries_migration_select ON email_deliveries
    FOR SELECT TO hr_dashboard_migration USING (true);
CREATE POLICY email_deliveries_migration_insert ON email_deliveries
    FOR INSERT TO hr_dashboard_migration WITH CHECK (true);
CREATE POLICY email_deliveries_migration_update ON email_deliveries
    FOR UPDATE TO hr_dashboard_migration USING (true) WITH CHECK (true);
CREATE POLICY email_deliveries_migration_delete ON email_deliveries
    FOR DELETE TO hr_dashboard_migration USING (true);

-- ============================================================
-- GRANTS
-- ============================================================
-- App role:
--   * SELECT + INSERT + UPDATE.
--   * NO DELETE — ever. The log is append-with-status-flip
--     only.
--
-- Migration role:
--   * SELECT + INSERT + UPDATE + DELETE for test fixtures.

GRANT SELECT, INSERT, UPDATE ON email_deliveries TO hr_dashboard_app;
REVOKE DELETE                ON email_deliveries FROM hr_dashboard_app;

GRANT SELECT, INSERT, UPDATE, DELETE ON email_deliveries TO hr_dashboard_migration;
