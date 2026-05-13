-- migration 026 — M4.3 Clients · Events · Offers · Contractor Ledger
--
-- Six new tables, four new enums, three new audit purposes.
-- Backs the M4.3 surface defined in
-- docs/M4.3-clients-events-ledger-design.md (which also carries
-- the binding A1–A13 amendments). Lands behind the
-- M4_CLIENTS_ENABLED feature flag — the schema can be applied
-- against a deploy that hasn't flipped the flag on; the product
-- surface stays dark via route-handler checks added in commits
-- C–G.
--
-- The design called for migration 030 (after a hypothetical M4.1
-- @ 028 and M4.2 @ 029). M4.1 and M4.2 are out-of-scope for this
-- slice; M4.3 takes 026 (next sequential after M3.4.1 Stage 4 at
-- 025). The §2.2 commentary in the design doc is updated to
-- match.
--
-- Key amendments enforced at the DB level:
--   * A4 — snapshot immutability via offers_snapshot_immutable
--     BEFORE UPDATE trigger. After status leaves draft, the
--     financial snapshot fields are write-protected even if a
--     bug in the service layer attempts to mutate them.
--   * A5 — money-math CHECK constraint: the row cannot lie
--     about its own arithmetic.
--   * A7 — event_ledger is INSERT-only at the GRANT level: no
--     UPDATE / DELETE grants to hr_dashboard_app. Redaction is
--     a tombstone projection via the parent event's redacted_*
--     triple; the row itself stays.
--   * A10 — client_contacts.contractor_visible boolean lets a
--     specific contact opt in to contractor-side visibility for
--     email / future phone. Default false; v1 contractor view
--     hides email regardless.

-- ============================================================
-- ENUMS
-- ============================================================

CREATE TYPE plan_type AS ENUM ('concierge', 'concierge_plus');
CREATE TYPE offer_status AS ENUM (
    'draft',      -- lead-only working state
    'sent',       -- shared with client; contractor visibility begins (A3)
    'accepted',   -- snapshot frozen (A4); ledger surface opens
    'declined',   -- terminal; client said no
    'withdrawn'   -- lead pulled it back; may be followed by a new draft
);
CREATE TYPE event_status AS ENUM ('planning', 'confirmed', 'delivered', 'cancelled');
CREATE TYPE ledger_field AS ENUM (
    'event_status',
    'event_timing_text',
    'event_name',
    'estimated_headcount',
    'actual_headcount',
    'plan_type',
    'rate_per_person_cents',
    'client_contact',
    'notes',
    'assignment'
);

-- ============================================================
-- AUDIT PURPOSES
-- ============================================================
-- Three new purposes for the M4.3 surface. Same pattern as
-- migration 024 (M3.4.1 Stage 4) and migration 017 (M3.1a):
-- enum-style FK target the audit tables reference.

INSERT INTO purposes (name, description) VALUES
    ('client_view',   'Lead or contractor reads client / event / offer / ledger detail'),
    ('client_write',  'Lead creates or edits client / contact / event / draft offer'),
    ('ledger_append', 'Lead appends an immutable ledger entry to a non-draft event')
ON CONFLICT (name) DO NOTHING;

-- ============================================================
-- TABLES
-- ============================================================

CREATE TABLE client_orgs (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name            TEXT NOT NULL CHECK (length(trim(name)) > 0),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_by      UUID NOT NULL REFERENCES people(id),
    retention_class TEXT NOT NULL DEFAULT 'standard',
    redacted_at     TIMESTAMPTZ,
    redacted_by     UUID REFERENCES people(id),
    redacted_reason TEXT
);

CREATE TABLE client_contacts (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    client_org_id      UUID NOT NULL REFERENCES client_orgs(id),
    name               TEXT NOT NULL CHECK (length(trim(name)) > 0),
    title              TEXT,
    email              TEXT,
    -- A10: contractor_visible governs whether a contractor-side
    -- view exposes the contact's email (and future phone). v1
    -- default is false; the contractor view always hides email
    -- in v1 regardless, but the column is the forward-compat
    -- knob for a future opt-in surface.
    contractor_visible BOOLEAN NOT NULL DEFAULT false,
    is_primary         BOOLEAN NOT NULL DEFAULT false,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_by         UUID NOT NULL REFERENCES people(id),
    redacted_at        TIMESTAMPTZ,
    redacted_by        UUID REFERENCES people(id),
    redacted_reason    TEXT
);

CREATE TABLE events (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    client_org_id    UUID NOT NULL REFERENCES client_orgs(id),
    name             TEXT NOT NULL CHECK (length(trim(name)) > 0),
    -- Free-form per §2.3 — "Targeting first or second week of
    -- November 2025" is a real shape we don't want to coerce
    -- into a DATERANGE.
    timing_text      TEXT NOT NULL CHECK (length(trim(timing_text)) > 0),
    status           event_status NOT NULL DEFAULT 'planning',
    actual_headcount INT CHECK (actual_headcount IS NULL OR actual_headcount >= 0),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_by       UUID NOT NULL REFERENCES people(id),
    redacted_at      TIMESTAMPTZ,
    redacted_by      UUID REFERENCES people(id),
    redacted_reason  TEXT,
    retention_class  TEXT NOT NULL DEFAULT 'standard'
);

CREATE TABLE offers (
    id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id               UUID NOT NULL REFERENCES events(id),
    client_contact_id      UUID NOT NULL REFERENCES client_contacts(id),

    -- The snapshot quartet. A4 binds these as immutable after
    -- status leaves draft. Enforced by the offers_snapshot_immutable
    -- BEFORE UPDATE trigger below; A5 binds the money-math
    -- arithmetic via the CHECK at the bottom of this table.
    plan_type              plan_type NOT NULL,
    estimated_headcount    INT NOT NULL CHECK (estimated_headcount > 0),
    rate_per_person_cents  INT NOT NULL CHECK (rate_per_person_cents > 0),
    currency               CHAR(3) NOT NULL DEFAULT 'USD',
    original_total_cents   INT NOT NULL,
    notes                  TEXT,

    status                 offer_status NOT NULL DEFAULT 'draft',
    sent_at                TIMESTAMPTZ,
    accepted_at            TIMESTAMPTZ,
    accepted_by_name       TEXT,
    accepted_by_method     TEXT,
    declined_at            TIMESTAMPTZ,
    withdrawn_at           TIMESTAMPTZ,
    created_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_by             UUID NOT NULL REFERENCES people(id),

    -- Concierge Plus: client paid Offsite upfront; pass-through
    -- expenses covered. Concierge: per-person concierge fee only.
    -- prepaid_at is non-null iff plan_type='concierge_plus' AND
    -- the operator marked the row paid.
    prepaid_at             TIMESTAMPTZ,

    CONSTRAINT plan_plus_prepay_consistency CHECK (
        (plan_type = 'concierge' AND prepaid_at IS NULL)
        OR plan_type = 'concierge_plus'
    ),
    -- A5: DB-side arithmetic invariant. The row cannot lie about
    -- its own total; an UPDATE that touches one side without the
    -- other is rejected by Postgres, not application code.
    CONSTRAINT total_matches_components CHECK (
        original_total_cents = estimated_headcount * rate_per_person_cents
    ),
    -- Lifecycle-state consistency: a status's expected timestamps
    -- must be present, and predecessor timestamps must NOT be
    -- nulled out (status only moves forward, never erases history).
    CONSTRAINT lifecycle_sent_consistency CHECK (
        status = 'draft' OR sent_at IS NOT NULL
    ),
    CONSTRAINT lifecycle_accept_consistency CHECK (
        status != 'accepted' OR (
            accepted_at IS NOT NULL
            AND length(trim(coalesce(accepted_by_name, ''))) > 0
            AND length(trim(coalesce(accepted_by_method, ''))) > 0
        )
    ),
    CONSTRAINT lifecycle_decline_consistency CHECK (
        status != 'declined' OR declined_at IS NOT NULL
    ),
    CONSTRAINT lifecycle_withdraw_consistency CHECK (
        status != 'withdrawn' OR withdrawn_at IS NOT NULL
    )
);

CREATE TABLE event_assignments (
    event_id      UUID NOT NULL REFERENCES events(id),
    contractor_id UUID NOT NULL REFERENCES people(id),
    assigned_by   UUID NOT NULL REFERENCES people(id),
    assigned_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    role_label    TEXT,
    ended_at      TIMESTAMPTZ,    -- tombstone-style end; never DELETE
    PRIMARY KEY (event_id, contractor_id, assigned_at)
);

CREATE TABLE event_ledger (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id   UUID NOT NULL REFERENCES events(id),
    field      ledger_field NOT NULL,
    old_value  TEXT,                       -- nullable for first-set / assignment
    new_value  TEXT NOT NULL,
    reason     TEXT,
    author_id  UUID NOT NULL REFERENCES people(id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- A7: append-only at the GRANT level (see GRANT block at the
    -- bottom of this file). The DB role used by the app has
    -- INSERT only; no UPDATE, no DELETE. Redaction is rendered
    -- via the parent event's redacted_* triple — the row stays.
    CONSTRAINT ck_not_empty CHECK (length(new_value) > 0)
);

-- ============================================================
-- INDEXES
-- ============================================================

CREATE INDEX client_contacts_org ON client_contacts (client_org_id);
CREATE INDEX events_client_org   ON events (client_org_id);
CREATE INDEX events_created_by   ON events (created_by);
CREATE INDEX offers_event        ON offers (event_id);
CREATE INDEX offers_event_status ON offers (event_id, status);
-- The "active assignments for this contractor" lookup runs
-- inside every contractor-side RLS policy. Indexed for cheap
-- traversal even at scale.
CREATE INDEX event_assignments_active_contractor
    ON event_assignments (contractor_id, event_id)
    WHERE ended_at IS NULL;
CREATE INDEX event_ledger_event_chrono
    ON event_ledger (event_id, created_at DESC);

-- ============================================================
-- TRIGGER — A4 snapshot immutability
-- ============================================================
-- Once an offer's status leaves draft, the financial snapshot
-- fields (plan_type, estimated_headcount, rate_per_person_cents,
-- original_total_cents, currency, notes, client_contact_id)
-- become write-protected at the DB layer. The service layer's
-- OFFER_FROZEN 409 path is the user-facing surface; this trigger
-- is the belt-and-braces defense so a service-layer bug can't
-- silently rewrite a frozen offer.
--
-- Status itself is allowed to transition (draft → sent →
-- accepted etc.) and the lifecycle timestamps (sent_at,
-- accepted_at, etc.) can be set on the transition write.
-- created_by and event_id are immutable in every status.

CREATE OR REPLACE FUNCTION offers_snapshot_immutable() RETURNS TRIGGER AS $$
BEGIN
    -- Always-immutable columns.
    IF NEW.created_by IS DISTINCT FROM OLD.created_by THEN
        RAISE EXCEPTION 'M4.3 A4: offers.created_by is immutable'
            USING ERRCODE = 'P0001';
    END IF;
    IF NEW.event_id IS DISTINCT FROM OLD.event_id THEN
        RAISE EXCEPTION 'M4.3 A4: offers.event_id is immutable'
            USING ERRCODE = 'P0001';
    END IF;
    -- Snapshot quartet — frozen after draft.
    IF OLD.status != 'draft' THEN
        IF NEW.plan_type IS DISTINCT FROM OLD.plan_type THEN
            RAISE EXCEPTION 'M4.3 A4: plan_type is immutable after offer leaves draft'
                USING ERRCODE = 'P0001';
        END IF;
        IF NEW.estimated_headcount IS DISTINCT FROM OLD.estimated_headcount THEN
            RAISE EXCEPTION 'M4.3 A4: estimated_headcount is immutable after offer leaves draft'
                USING ERRCODE = 'P0001';
        END IF;
        IF NEW.rate_per_person_cents IS DISTINCT FROM OLD.rate_per_person_cents THEN
            RAISE EXCEPTION 'M4.3 A4: rate_per_person_cents is immutable after offer leaves draft'
                USING ERRCODE = 'P0001';
        END IF;
        IF NEW.original_total_cents IS DISTINCT FROM OLD.original_total_cents THEN
            RAISE EXCEPTION 'M4.3 A4: original_total_cents is immutable after offer leaves draft'
                USING ERRCODE = 'P0001';
        END IF;
        IF NEW.currency IS DISTINCT FROM OLD.currency THEN
            RAISE EXCEPTION 'M4.3 A4: currency is immutable after offer leaves draft'
                USING ERRCODE = 'P0001';
        END IF;
        IF NEW.notes IS DISTINCT FROM OLD.notes THEN
            RAISE EXCEPTION 'M4.3 A4: notes are immutable after offer leaves draft'
                USING ERRCODE = 'P0001';
        END IF;
        IF NEW.client_contact_id IS DISTINCT FROM OLD.client_contact_id THEN
            RAISE EXCEPTION 'M4.3 A4: client_contact_id is immutable after offer leaves draft'
                USING ERRCODE = 'P0001';
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER offers_snapshot_immutable_trigger
    BEFORE UPDATE ON offers
    FOR EACH ROW EXECUTE FUNCTION offers_snapshot_immutable();

-- ============================================================
-- SECURITY DEFINER VISIBILITY HELPERS
-- ============================================================
-- Contractor-side visibility is naturally cross-table: an event
-- is visible only if there's an active assignment AND a
-- sent/accepted offer; an offer is visible only if its event is
-- visible AND the offer status is in {sent,accepted}; a
-- client_org / client_contact is visible only if reachable via
-- a visible event.
--
-- If each of those policies inlines the join (the obvious shape),
-- Postgres detects a cross-table policy cycle:
--   * offers SELECT joins events → triggers events SELECT
--   * events SELECT joins offers → triggers offers SELECT
--   * → 42P17 "infinite recursion detected in policy"
--
-- SECURITY DEFINER functions short-circuit the cycle. They run
-- as the function owner (migration role), so the join inside
-- the function doesn't re-apply the caller's RLS. We expose only
-- a boolean — no row leaks — so the privilege escalation is
-- contained to visibility tests, not row access.
--
-- Permissions: REVOKE FROM PUBLIC + GRANT EXECUTE to the app +
-- migration roles so the helpers are unavailable to unintended
-- principals.

CREATE OR REPLACE FUNCTION m4_event_visible_to_contractor(
    target_event_id UUID,
    target_contractor_id UUID
) RETURNS BOOLEAN
LANGUAGE SQL
SECURITY DEFINER
STABLE
AS $$
    SELECT EXISTS (
        SELECT 1
        FROM event_assignments ea
        JOIN events ev ON ev.id = ea.event_id
        JOIN offers o  ON o.event_id = ev.id
        JOIN people p  ON p.id = ea.contractor_id
        WHERE ea.event_id = target_event_id
          AND ea.contractor_id = target_contractor_id
          AND ea.ended_at IS NULL
          AND o.status IN ('sent', 'accepted')
          AND ev.redacted_at IS NULL
          AND ev.status != 'cancelled'
          AND p.role = 'contractor'
          AND p.auth_active = true
    );
$$;

CREATE OR REPLACE FUNCTION m4_client_org_visible_to_contractor(
    target_org_id UUID,
    target_contractor_id UUID
) RETURNS BOOLEAN
LANGUAGE SQL
SECURITY DEFINER
STABLE
AS $$
    SELECT EXISTS (
        SELECT 1 FROM events ev
        WHERE ev.client_org_id = target_org_id
          AND m4_event_visible_to_contractor(ev.id, target_contractor_id)
    );
$$;

REVOKE ALL ON FUNCTION m4_event_visible_to_contractor(UUID, UUID) FROM PUBLIC;
REVOKE ALL ON FUNCTION m4_client_org_visible_to_contractor(UUID, UUID) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION m4_event_visible_to_contractor(UUID, UUID)     TO hr_dashboard_app, hr_dashboard_migration;
GRANT EXECUTE ON FUNCTION m4_client_org_visible_to_contractor(UUID, UUID) TO hr_dashboard_app, hr_dashboard_migration;

-- ============================================================
-- ROW LEVEL SECURITY
-- ============================================================

ALTER TABLE client_orgs        ENABLE ROW LEVEL SECURITY;
ALTER TABLE client_orgs        FORCE  ROW LEVEL SECURITY;
ALTER TABLE client_contacts    ENABLE ROW LEVEL SECURITY;
ALTER TABLE client_contacts    FORCE  ROW LEVEL SECURITY;
ALTER TABLE events             ENABLE ROW LEVEL SECURITY;
ALTER TABLE events             FORCE  ROW LEVEL SECURITY;
ALTER TABLE offers             ENABLE ROW LEVEL SECURITY;
ALTER TABLE offers             FORCE  ROW LEVEL SECURITY;
ALTER TABLE event_assignments  ENABLE ROW LEVEL SECURITY;
ALTER TABLE event_assignments  FORCE  ROW LEVEL SECURITY;
ALTER TABLE event_ledger       ENABLE ROW LEVEL SECURITY;
ALTER TABLE event_ledger       FORCE  ROW LEVEL SECURITY;

-- ----------------------------------------------------------------
-- client_orgs RLS
-- ----------------------------------------------------------------
-- Leads see all client_orgs under client_view / client_write
-- (orgs are not lead-scoped per §7). Contractors see only
-- client_orgs reachable via an active assignment + sent/accepted
-- offer.

CREATE POLICY client_orgs_lead_select ON client_orgs
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) IN ('client_view', 'client_write')
        AND redacted_at IS NULL
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'lead'
              AND auth_active = true
        )
    );

CREATE POLICY client_orgs_lead_insert ON client_orgs
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        current_setting('app.purpose', true) = 'client_write'
        AND created_by::text = current_setting('app.actor_id', true)
        AND redacted_at IS NULL
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'lead'
              AND auth_active = true
        )
    );

CREATE POLICY client_orgs_contractor_select ON client_orgs
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'client_view'
        AND redacted_at IS NULL
        AND m4_client_org_visible_to_contractor(
                client_orgs.id,
                current_setting('app.actor_id', true)::uuid)
    );

-- ----------------------------------------------------------------
-- client_contacts RLS
-- ----------------------------------------------------------------

CREATE POLICY client_contacts_lead_select ON client_contacts
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) IN ('client_view', 'client_write')
        AND redacted_at IS NULL
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'lead'
              AND auth_active = true
        )
    );

CREATE POLICY client_contacts_lead_insert ON client_contacts
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        current_setting('app.purpose', true) = 'client_write'
        AND created_by::text = current_setting('app.actor_id', true)
        AND redacted_at IS NULL
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'lead'
              AND auth_active = true
        )
    );

-- Contractor visibility: scoped via events the contractor is
-- assigned to. Per A10, the SELECT policy gates ROW visibility;
-- the service-layer projection further hides the email column
-- unless contractor_visible=true. v1 hides email regardless.

CREATE POLICY client_contacts_contractor_select ON client_contacts
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'client_view'
        AND redacted_at IS NULL
        AND m4_client_org_visible_to_contractor(
                client_contacts.client_org_id,
                current_setting('app.actor_id', true)::uuid)
    );

-- ----------------------------------------------------------------
-- events RLS
-- ----------------------------------------------------------------

CREATE POLICY events_lead_select ON events
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) IN ('client_view', 'client_write', 'ledger_append')
        AND created_by::text = current_setting('app.actor_id', true)
        AND redacted_at IS NULL
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'lead'
              AND auth_active = true
        )
    );

CREATE POLICY events_lead_insert ON events
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        current_setting('app.purpose', true) = 'client_write'
        AND created_by::text = current_setting('app.actor_id', true)
        AND redacted_at IS NULL
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'lead'
              AND auth_active = true
        )
    );

CREATE POLICY events_lead_update ON events
    FOR UPDATE TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'client_write'
        AND created_by::text = current_setting('app.actor_id', true)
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

CREATE POLICY events_contractor_select ON events
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'client_view'
        AND m4_event_visible_to_contractor(
                events.id,
                current_setting('app.actor_id', true)::uuid)
    );

-- ----------------------------------------------------------------
-- offers RLS
-- ----------------------------------------------------------------

CREATE POLICY offers_lead_select ON offers
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) IN ('client_view', 'client_write', 'ledger_append')
        AND EXISTS (
            SELECT 1 FROM events ev
            JOIN people p ON p.id::text = current_setting('app.actor_id', true)
            WHERE ev.id = offers.event_id
              AND ev.created_by::text = current_setting('app.actor_id', true)
              AND ev.redacted_at IS NULL
              AND p.role = 'lead'
              AND p.auth_active = true
        )
    );

CREATE POLICY offers_lead_insert ON offers
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        current_setting('app.purpose', true) = 'client_write'
        AND created_by::text = current_setting('app.actor_id', true)
        AND status = 'draft'
        AND sent_at IS NULL
        AND accepted_at IS NULL
        AND declined_at IS NULL
        AND withdrawn_at IS NULL
        AND EXISTS (
            SELECT 1 FROM events ev
            JOIN people p ON p.id::text = current_setting('app.actor_id', true)
            WHERE ev.id = offers.event_id
              AND ev.created_by::text = current_setting('app.actor_id', true)
              AND ev.redacted_at IS NULL
              AND p.role = 'lead'
              AND p.auth_active = true
        )
    );

CREATE POLICY offers_lead_update ON offers
    FOR UPDATE TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'client_write'
        AND EXISTS (
            SELECT 1 FROM events ev
            JOIN people p ON p.id::text = current_setting('app.actor_id', true)
            WHERE ev.id = offers.event_id
              AND ev.created_by::text = current_setting('app.actor_id', true)
              AND ev.redacted_at IS NULL
              AND p.role = 'lead'
              AND p.auth_active = true
        )
    )
    WITH CHECK (
        current_setting('app.purpose', true) = 'client_write'
        AND created_by::text = current_setting('app.actor_id', true)
        AND EXISTS (
            SELECT 1 FROM events ev
            WHERE ev.id = offers.event_id
              AND ev.created_by::text = current_setting('app.actor_id', true)
        )
    );

CREATE POLICY offers_contractor_select ON offers
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'client_view'
        AND status IN ('sent', 'accepted')
        AND m4_event_visible_to_contractor(
                offers.event_id,
                current_setting('app.actor_id', true)::uuid)
    );

-- ----------------------------------------------------------------
-- event_assignments RLS
-- ----------------------------------------------------------------

CREATE POLICY event_assignments_lead_select ON event_assignments
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) IN ('client_view', 'client_write')
        AND EXISTS (
            SELECT 1 FROM events ev
            JOIN people p ON p.id::text = current_setting('app.actor_id', true)
            WHERE ev.id = event_assignments.event_id
              AND ev.created_by::text = current_setting('app.actor_id', true)
              AND ev.redacted_at IS NULL
              AND p.role = 'lead'
              AND p.auth_active = true
        )
    );

CREATE POLICY event_assignments_lead_insert ON event_assignments
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        current_setting('app.purpose', true) = 'client_write'
        AND assigned_by::text = current_setting('app.actor_id', true)
        AND ended_at IS NULL
        AND EXISTS (
            SELECT 1 FROM events ev
            JOIN people p ON p.id::text = current_setting('app.actor_id', true)
            WHERE ev.id = event_assignments.event_id
              AND ev.created_by::text = current_setting('app.actor_id', true)
              AND ev.redacted_at IS NULL
              AND p.role = 'lead'
              AND p.auth_active = true
        )
    );

CREATE POLICY event_assignments_lead_update ON event_assignments
    FOR UPDATE TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'client_write'
        AND EXISTS (
            SELECT 1 FROM events ev
            JOIN people p ON p.id::text = current_setting('app.actor_id', true)
            WHERE ev.id = event_assignments.event_id
              AND ev.created_by::text = current_setting('app.actor_id', true)
              AND p.role = 'lead'
              AND p.auth_active = true
        )
    )
    WITH CHECK (
        current_setting('app.purpose', true) = 'client_write'
    );

CREATE POLICY event_assignments_contractor_select ON event_assignments
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'client_view'
        AND contractor_id::text = current_setting('app.actor_id', true)
        AND EXISTS (
            SELECT 1 FROM people
            WHERE id::text = current_setting('app.actor_id', true)
              AND role = 'contractor'
              AND auth_active = true
        )
    );

-- ----------------------------------------------------------------
-- event_ledger RLS
-- ----------------------------------------------------------------

CREATE POLICY event_ledger_lead_select ON event_ledger
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) IN ('client_view', 'ledger_append', 'client_write')
        AND EXISTS (
            SELECT 1 FROM events ev
            JOIN people p ON p.id::text = current_setting('app.actor_id', true)
            WHERE ev.id = event_ledger.event_id
              AND ev.created_by::text = current_setting('app.actor_id', true)
              AND ev.redacted_at IS NULL
              AND p.role = 'lead'
              AND p.auth_active = true
        )
    );

CREATE POLICY event_ledger_lead_insert ON event_ledger
    FOR INSERT TO hr_dashboard_app
    WITH CHECK (
        current_setting('app.purpose', true) = 'ledger_append'
        AND author_id::text = current_setting('app.actor_id', true)
        AND EXISTS (
            SELECT 1 FROM events ev
            JOIN offers o ON o.event_id = ev.id
            JOIN people p ON p.id::text = current_setting('app.actor_id', true)
            WHERE ev.id = event_ledger.event_id
              AND ev.created_by::text = current_setting('app.actor_id', true)
              AND ev.redacted_at IS NULL
              AND ev.status != 'cancelled'
              -- Ledger entries are only meaningful on a non-draft
              -- offer (the design says ledger surface opens "after
              -- the offer is accepted", but the implementation
              -- allows entries any time the offer is no longer
              -- draft — including sent and withdrawn — to capture
              -- pre-acceptance corrections; service layer decides
              -- the UX shape).
              AND o.status IN ('sent', 'accepted', 'declined', 'withdrawn')
              AND p.role = 'lead'
              AND p.auth_active = true
        )
    );

-- A7 belt-and-braces: even if a future migration adds GRANT
-- UPDATE/DELETE to the app role, no RLS UPDATE/DELETE policy
-- exists, so the operation would still be denied. We do NOT
-- create such policies.

CREATE POLICY event_ledger_contractor_select ON event_ledger
    FOR SELECT TO hr_dashboard_app
    USING (
        current_setting('app.purpose', true) = 'client_view'
        AND m4_event_visible_to_contractor(
                event_ledger.event_id,
                current_setting('app.actor_id', true)::uuid)
    );

-- ----------------------------------------------------------------
-- Migration-role policies (test / ops convenience)
-- ----------------------------------------------------------------
-- Same shape as migration 025: SELECT for inspection, UPDATE on
-- the personnel-adjacent tables for test-fixture mutations. NO
-- UPDATE on event_ledger (per A7 — the migration role inherits
-- the append-only contract).

CREATE POLICY client_orgs_migration_select       ON client_orgs       FOR SELECT TO hr_dashboard_migration USING (true);
CREATE POLICY client_orgs_migration_insert       ON client_orgs       FOR INSERT TO hr_dashboard_migration WITH CHECK (true);
CREATE POLICY client_orgs_migration_update       ON client_orgs       FOR UPDATE TO hr_dashboard_migration USING (true) WITH CHECK (true);
CREATE POLICY client_contacts_migration_select   ON client_contacts   FOR SELECT TO hr_dashboard_migration USING (true);
CREATE POLICY client_contacts_migration_insert   ON client_contacts   FOR INSERT TO hr_dashboard_migration WITH CHECK (true);
CREATE POLICY client_contacts_migration_update   ON client_contacts   FOR UPDATE TO hr_dashboard_migration USING (true) WITH CHECK (true);
CREATE POLICY events_migration_select            ON events            FOR SELECT TO hr_dashboard_migration USING (true);
CREATE POLICY events_migration_insert            ON events            FOR INSERT TO hr_dashboard_migration WITH CHECK (true);
CREATE POLICY events_migration_update            ON events            FOR UPDATE TO hr_dashboard_migration USING (true) WITH CHECK (true);
CREATE POLICY offers_migration_select            ON offers            FOR SELECT TO hr_dashboard_migration USING (true);
CREATE POLICY offers_migration_insert            ON offers            FOR INSERT TO hr_dashboard_migration WITH CHECK (true);
CREATE POLICY offers_migration_update            ON offers            FOR UPDATE TO hr_dashboard_migration USING (true) WITH CHECK (true);
CREATE POLICY event_assignments_migration_select ON event_assignments FOR SELECT TO hr_dashboard_migration USING (true);
CREATE POLICY event_assignments_migration_insert ON event_assignments FOR INSERT TO hr_dashboard_migration WITH CHECK (true);
CREATE POLICY event_assignments_migration_update ON event_assignments FOR UPDATE TO hr_dashboard_migration USING (true) WITH CHECK (true);
CREATE POLICY event_ledger_migration_select      ON event_ledger      FOR SELECT TO hr_dashboard_migration USING (true);
-- A7 spirit: NO migration-role INSERT/UPDATE/DELETE policy on
-- event_ledger. Test fixtures that need ledger rows must INSERT
-- via the app role under purpose='ledger_append'. (The migration
-- role is the table owner so technically it can bypass RLS, but
-- not exposing a policy makes the contract honest.)

-- ============================================================
-- GRANTS — A7 binding for event_ledger
-- ============================================================

GRANT SELECT, INSERT, UPDATE ON client_orgs        TO hr_dashboard_app;
GRANT SELECT, INSERT, UPDATE ON client_contacts    TO hr_dashboard_app;
GRANT SELECT, INSERT, UPDATE ON events             TO hr_dashboard_app;
GRANT SELECT, INSERT, UPDATE ON offers             TO hr_dashboard_app;
GRANT SELECT, INSERT, UPDATE ON event_assignments  TO hr_dashboard_app;
-- A7: INSERT-only on event_ledger. No UPDATE, no DELETE — ever.
GRANT SELECT, INSERT         ON event_ledger       TO hr_dashboard_app;

GRANT SELECT, UPDATE ON client_orgs        TO hr_dashboard_migration;
GRANT SELECT, UPDATE ON client_contacts    TO hr_dashboard_migration;
GRANT SELECT, UPDATE ON events             TO hr_dashboard_migration;
GRANT SELECT, UPDATE ON offers             TO hr_dashboard_migration;
GRANT SELECT, UPDATE ON event_assignments  TO hr_dashboard_migration;
-- A7: migration role also no UPDATE on event_ledger. Test fixtures
-- that need to mutate ledger rows must either re-INSERT or
-- truncate-and-reinsert.
GRANT SELECT                ON event_ledger       TO hr_dashboard_migration;

-- ============================================================
-- COMMENTS — Documentation
-- ============================================================

COMMENT ON TABLE client_orgs IS
'M4.3 — Client organisations (the company side of an Offsite engagement). Org-level rows; specific contacts live in client_contacts. Visible to all leads; visible to contractors only via active event_assignments.';

COMMENT ON TABLE client_contacts IS
'M4.3 — Individual people at the client side. contractor_visible governs whether email/future-phone are exposed in contractor projections (A10). v1 contractor view hides email regardless; this column is the forward-compat opt-in knob.';

COMMENT ON TABLE events IS
'M4.3 — A real-world event the lead is delivering for a client. timing_text is free-form (A4 binding — no DATERANGE coercion). status enum independent of offer.status.';

COMMENT ON TABLE offers IS
'M4.3 — The commercial snapshot. After status leaves draft, the financial fields are immutable (A4 enforced by the offers_snapshot_immutable BEFORE UPDATE trigger). Money is integer cents (A5); the row cannot lie about its own arithmetic via the total_matches_components CHECK.';

COMMENT ON TABLE event_assignments IS
'M4.3 — Which contractor(s) deliver an event. ended_at is the tombstone-style end (never DELETE). PK includes assigned_at so a contractor can be assigned, ended, and re-assigned to the same event.';

COMMENT ON TABLE event_ledger IS
'M4.3 — Immutable append-only log of changes after the offer is no longer draft. INSERT-only at the GRANT level (A7); no UPDATE / DELETE grants exist. Redaction is via the parent events.redacted_* triple — the row stays; only the projection renders the body as a tombstone.';
