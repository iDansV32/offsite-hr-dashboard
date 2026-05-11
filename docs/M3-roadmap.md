# M3 roadmap — Contractor Intelligence Dashboard

_v1.1 — 2026-05-11. Supersedes the "M3.0 AI shadow mode" direction
that was active through M3.0a (CI gate). The CI gate itself
remains valid — see "Cross-references" at the bottom._

_**v1.1 changes:** the seven open questions are now locked. Answers
live in the M3.0 design doc — see [Locked decisions](#locked-decisions)
below. M3.1 is split into M3.1a (metadata-only ingest, does NOT
need the AI posture gate) and M3.1b (AI summaries + action items,
gated on `providers/fireflies/posture.md`)._

## The pivot

The original M3 direction was AI-first: introduce model-generated
drafts gated by Rule Zero. The reframe is **aggregation-first**:
the dashboard becomes the place where meeting intelligence
(Fireflies), pulse feedback, and manual coaching notes about a
contractor live together, organized by contractor and over time.

Fireflies already captures meetings and generates AI summaries.
We do not replace Fireflies; we **organize** what Fireflies
captures by contractor and join it to the trust loop (visibility,
consent, audit, redaction) that M1 + M2 built.

The first-principles read is straightforward: the immediate
product value is workflow, not new AI. AI re-summarization is a
later layer on top of a solid source-data and consent model. The
M1 + M2 work is the foundation for the new product thesis, not a
detour.

## First-principles analysis

### Safety

| Concern | Read |
|---|---|
| Fireflies-AI-generated content (summaries, action items) entering the HR record | Rule Zero applies. We ingest them as source-backed material, never as human-authored coaching notes. The lead can promote an observation into a note by hand, but the system never auto-promotes. |
| Meeting type drift | A client call accidentally filed as HR data about the contractor is the worst-case shape. Classification has to be explicit; "unknown" is a real classification, not a fallback to "1:1." |
| Contractor consent surface | `manual_coaching_note` consent (M1) doesn't cover Fireflies aggregation. A new purpose-scoped consent (`fireflies_aggregation`) is required before ingestion runs against a contractor's data. |
| Subject access scope expansion | The SAR plan from Phase 0 covered coaching notes. It now needs to cover meeting summaries and pulse responses too — same self-serve vs policy-review split. |
| Pulse free-text leaking | Pulse free-text responses are HR-sensitive. Encrypted at rest; same purpose-scoped consent treatment. |
| Token-based contractor auth (pulse) | Brand-new auth surface. Single-use tokens, server-side expiry, no session promotion. Treated like one-time SAR links: scoped to the specific pulse invitation, not a login. |

### Security

| Concern | Read |
|---|---|
| Fireflies API key | Service-account API key in env (`HR_FIREFLIES_API_KEY`). Single credential, scoped to the Workspace account. Same secret-store posture as `HR_COACHING_NOTE_KEY` — production must use a vault. |
| Fireflies content at rest | Summaries + action items encrypted at rest with pgcrypto. Same key model as coaching note bodies for M3 MVP; per-purpose subkeys remain on the post-M2 hardening list. |
| Webhook vs poll | Poll is simpler, fully under our control, and avoids exposing a webhook endpoint. MVP polls. Webhook is a later optimization, gated by signature verification. |
| Pulse token leakage | Email forwarding, server logs, browser history all leak tokens. Mitigations: single-use (mark consumed on response), short expiry (e.g., 14 days), token hash stored not raw, rate-limit per token. |
| Pulse public route | The pulse response page is the first unauthenticated `POST` surface. Same CSRF + rate-limit posture as `/auth/login` (per-IP), plus token validation. |
| Fireflies ingestion bypassing audit | Service-account ingestion is automated, not a human read. Audit "ingested at" as a write event (`record_type='meeting'`, `outcome='created'`). Per-user reads of the ingested data are audited via the existing audit framework. |

### Reliability

| Concern | Read |
|---|---|
| Fireflies rate limits / outages | Ingestion is idempotent (Fireflies meeting id is a UNIQUE key). Failed syncs retry with backoff; a failed sync surfaces in the structured log and on a `/admin/sync-status` surface (later). |
| Pulse email deliverability | A separate concern. SMTP / transactional provider posture (DKIM, SPF, bounce handling) is a deployment / ops item, not a code item. MVP can use a console-print mailer for dev and a configurable SMTP for staging+. |
| Sync visibility | Each sync run produces a structured log line with `meetings_seen`, `meetings_inserted`, `meetings_skipped_no_match`, `meetings_failed`. Operators can grep. |
| Dedup | `fireflies_meeting_id UNIQUE` is the wall. Re-running a sync is safe. |

### Scalability

| Concern | Read |
|---|---|
| Storage growth | Bounded by `contractors × meetings/week × weeks × avg_summary_size`. Roughly hundreds of MB/year per organization at the current shape. Not a problem for v0.5. |
| Pulse response growth | Bounded by `contractors × surveys/year × questions × avg_response_size`. Also small. |
| API quota | Fireflies has per-account quotas. Poll cadence (15 min default) keeps us well inside any documented quota. |
| Sync wall-clock | A nightly sweep is acceptable for MVP. Real-time matters later, not now. |

### Code clarity / maintainability

| Concern | Read |
|---|---|
| Conflating meeting records with coaching notes | Don't. Separate tables, separate purposes, separate UI sections. Reusing the existing `timeline_entries` table for meetings would muddy what "a coaching note" means. |
| Sources reuse | Fireflies meetings could be modeled as `kind=link` sources today, but the user expects them as first-class records with their own list view and metadata. So new tables. A meeting *may* still be attached to a manual coaching note as a "source" for traceability, but that's optional. |
| RLS / audit reuse | Reuse everything. Same purpose-binding helpers (`runTx`), same `audit.ReadRecord` pattern, same `FORCE ROW LEVEL SECURITY` posture, same uniform 404 shape. |
| Schema bloat risk | Three slices add five-ish tables. Worth doing slowly, one slice at a time, with the fixture matrix updated each slice. |

## The slices (v1.1: M3.1 split into a + b)

| Slice | Description | Gate |
|---|---|---|
| **M3.0** | Fireflies integration design doc. **Done.** [Link.](M3.0-fireflies-design.md) | n/a (this slice is the gate). |
| **M3.1a** | **Metadata-only** ingest: `meeting_records`, `meeting_participants`, sync service, lead "Meeting intelligence" list view (metadata + link out to Fireflies). No summaries, no action items, no transcript body. | M3.0 signoff. **Does NOT** depend on the AI posture gate. |
| **M3.1b** | Add summary + action-item columns + ingest. UI shows summaries on the meeting detail surface. Client calls remain metadata-only. | M3.1a + M3.0a CI gate passing against `providers/fireflies/posture.md`. |
| **M3.2** | Pulse MVP (templates, token-gated submit, per-contractor metrics). | Email provider posture file signoff. |
| **M3.3** | Lead workspace: combine meeting intelligence + pulse + manual notes + sources + explicit "promote to note" action. | M3.1b + M3.2. |

The original v1.0 slices are kept below for context, but the canonical
ordering is the table above.

## The four slices (original v1.0 description)

Slices are framed as discrete commits-of-work; each one ends with the
fixture matrix updated and tests asserting the new rows.

### M3.0 — Fireflies integration design

**Not implementation.** A written design pass that locks the answers
to the open questions before any schema lands. Output is a `docs/`
file (e.g. `M3.0-fireflies-design.md`) signed off the same way the
Phase 0 founding docs were.

Required decisions:

1. **Official API/auth path.** Confirm GraphQL endpoint, auth header
   format, model of API key (workspace-scoped vs user-scoped).
2. **Meeting → contractor mapping.** Match by participant email
   against `people.email`. Add a `MeetingMatchPolicy` doc that says
   what we do with meetings that have no matching participant
   (skip vs flag for manual mapping).
3. **Fireflies fields we ingest.** Explicit allowlist: `id`, `title`,
   `date`, `participants[].email`, `summary`, `action_items[]`,
   `transcript_url`, `meeting_url`. Speaker metadata if Fireflies
   exposes per-utterance speaker IDs — flagged but not required.
4. **Meeting type classification.** Heuristic: `1:1` if exactly two
   internal participants; `client_call` if at least one external
   participant; `internal` if all participants are internal but more
   than two; `unknown` otherwise. Manual override surface is a later
   slice.
5. **Storage shape.** Meeting metadata cleartext; summary + action
   items encrypted at rest. Transcript URL stored, NOT the transcript
   body. Transcript ingestion is explicitly deferred.
6. **Source-backed framing.** Each meeting record carries the
   Fireflies URL as its canonical provenance link. A future
   coaching note can reference a meeting as its source.
7. **Provider posture file.** Fireflies's data-processing posture is
   recorded as `providers/fireflies/posture.md` — same file the M3.0a
   gate validates. **The gate already exists.** Fireflies AI
   summaries are AI content; the gate validates the approval before
   ingestion runs.

### M3.1 — Fireflies ingest MVP

**Implementation slice.** Schema + ingest service + reads + tests.

Schema sketch:

```sql
-- New purposes (registered in `purposes`):
--   fireflies_ingest  — service-account writes meeting records
--   meeting_view      — lead reads a meeting record

-- Extend record_type enum with 'meeting'.

CREATE TYPE meeting_type AS ENUM ('one_on_one','client_call','internal','unknown');

CREATE TABLE meeting_records (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    fireflies_meeting_id  TEXT NOT NULL UNIQUE,
    subject_person_id     UUID NOT NULL REFERENCES people(id),
    occurred_at           TIMESTAMPTZ NOT NULL,
    title                 TEXT NOT NULL,
    meeting_type          meeting_type NOT NULL,
    fireflies_url         TEXT NOT NULL,
    transcript_url        TEXT,
    -- Encrypted at rest. Same key as note bodies for M3 MVP.
    summary               BYTEA NOT NULL,
    action_items          BYTEA,
    ingested_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    redacted_at           TIMESTAMPTZ,
    redacted_by           UUID REFERENCES people(id),
    retention_class       TEXT NOT NULL DEFAULT 'standard',
    CONSTRAINT meeting_redaction_completeness CHECK (
        (redacted_at IS NULL AND redacted_by IS NULL)
        OR (redacted_at IS NOT NULL AND redacted_by IS NOT NULL)
    )
);

CREATE TABLE meeting_participants (
    meeting_record_id  UUID NOT NULL REFERENCES meeting_records(id),
    email              TEXT NOT NULL,
    person_id          UUID REFERENCES people(id), -- nullable: unknown email
    is_internal        BOOLEAN NOT NULL,
    PRIMARY KEY (meeting_record_id, email)
);
```

RLS shape mirrors `timeline_entries`: lead SELECTs by visibility grant
(M3.1 creates a grant per meeting per assigned lead at ingest time, same
shape as the manual-note grant). Policy_owner SELECT under
`purpose=meeting_redact` (TBD; might reuse `note_redact`).

API:
- `GET /api/contractors/{id}/meetings` — list, metadata-only, audited.
- `GET /api/meetings/{id}` — audited content read, returns decrypted
  summary + action items + the Fireflies URL.
- `POST /api/meetings/sync` — admin-only, kicks off a poll. Production
  uses a cron, not the endpoint, but the endpoint is useful for dev /
  manual recovery.

What does NOT land in M3.1:
- AI re-summarization
- Sentiment scoring
- Transcript body ingestion
- Manual meeting-type override UI
- Per-utterance speaker analysis

### M3.2 — Pulse MVP

**Implementation slice.** Survey templates + send + token-gated
respond + per-contractor metrics view.

Schema sketch:

```sql
-- New purposes:
--   pulse_send       — system sends an invitation
--   pulse_submit     — contractor submits a response (token-gated)
--   pulse_view       — lead reads pulse data about an assigned contractor

CREATE TYPE pulse_cadence AS ENUM ('weekly','monthly','quarterly','event_based');
CREATE TYPE pulse_question_kind AS ENUM ('likert_1_5','free_text','single_choice');

CREATE TABLE pulse_templates (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name        TEXT NOT NULL,
    version     INT NOT NULL DEFAULT 1,
    cadence     pulse_cadence NOT NULL,
    active      BOOLEAN NOT NULL DEFAULT true,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE pulse_questions (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    template_id   UUID NOT NULL REFERENCES pulse_templates(id),
    position      INT NOT NULL,
    prompt        TEXT NOT NULL,
    kind          pulse_question_kind NOT NULL,
    required      BOOLEAN NOT NULL DEFAULT true
);

CREATE TABLE pulse_invitations (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    person_id       UUID NOT NULL REFERENCES people(id),
    template_id     UUID NOT NULL REFERENCES pulse_templates(id),
    token_hash      BYTEA NOT NULL UNIQUE,  -- sha256(raw token)
    sent_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at      TIMESTAMPTZ NOT NULL,
    responded_at    TIMESTAMPTZ,
    retention_class TEXT NOT NULL DEFAULT 'standard'
);

CREATE TABLE pulse_responses (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    invitation_id  UUID NOT NULL REFERENCES pulse_invitations(id),
    question_id    UUID NOT NULL REFERENCES pulse_questions(id),
    -- Exactly one of these is populated based on the question kind.
    value_int      INT,
    value_choice   TEXT,
    value_encrypted BYTEA,    -- free_text; encrypted at rest
    submitted_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (invitation_id, question_id)
);
```

API:
- `POST /api/pulse/templates` — admin / policy_owner authoring (deferred to follow-up if it's heavy; MVP can seed templates via migration).
- `POST /api/pulse/invitations` — admin sends an invitation (creates row + emails token).
- `GET /pulse/respond?t=<raw_token>` — **public** (no session), renders the form for the token's invitation. Server hashes the token, looks up, refuses if expired/responded.
- `POST /pulse/respond` — public, accepts the form. Marks invitation responded.
- `GET /api/contractors/{id}/pulse` — lead reads metrics for an assigned contractor. Audited.

Display intent:
- Likert distribution per question over time.
- Response rate.
- Trend lines.
- **No** performance score / health score / risk label aggregations. Plain survey metrics only.

What does NOT land in M3.2:
- Anonymous pulse responses (every response is keyed to a contractor — pseudonymity is a separate design)
- Self-serve pulse template authoring UI
- Pulse + meeting cross-correlation

### M3.3 — Lead review workspace

**Implementation slice.** UI + small API aggregation.

Contractor profile (existing M2 timeline page) becomes a richer
surface with sections:

1. **Meeting intelligence** — list of meeting records, click into
   audited detail.
2. **Pulse trends** — small per-contractor charts (CSS-only or a
   tiny canvas; no chart-lib bloat).
3. **Coaching notes** — existing M1/M2 timeline + correction +
   redaction.
4. **Sources** — existing M2.3/M2.4 chips.
5. **Upcoming 1:1 prep** — derived from the next scheduled meeting
   (calendar integration: optional, defer if it pulls more vendor
   integration).

Two key behaviour rules:
- Coaching notes stay **human-authored only**.
- A lead converts an observation (a meeting note, a pulse line,
  whatever) into a coaching note by explicit action — same modal
  the lead already uses, just pre-filled with the observation as
  a starting point. The note is still saved as theirs, with a
  source attached for provenance.

API additions are aggregation-only:
- Maybe a `GET /api/contractors/{id}/workspace` that returns the
  combined shape so the UI doesn't have to fan out. Or leave the
  three existing endpoints separate. Decide during M3.3 design.

What does NOT land in M3.3:
- AI suggestions
- Auto-promotion of meeting summaries into coaching notes
- Cross-contractor benchmarking

## Explicit deferrals

These are out of scope for the M3 reframe. Listing them so they
don't accidentally creep in during a slice:

- **AI-generated coaching notes.** No model writes into
  `timeline_entries`. Rule Zero.
- **Fireflies direct transcript ingestion.** Summaries + action
  items + transcript URL only. Transcript body is a much bigger
  privacy surface and a separate design.
- **Sentiment scoring.** Uses AI; deferred until the AI shadow-mode
  approvals land.
- **Performance scoring / risk labels.** Plain survey metrics only.
  Hidden scoring is "secret personnel file" (Principle 4).
- **Contractor-facing dashboards.** Still blocked by Principle 4
  until consent UX + audit-visibility view exist.
- **Automated HR conclusions.** Same reason.
- **Webhooks.** MVP polls; webhook is a later optimization.

## Safety boundaries to preserve

These are the M1/M2 invariants the new product must not break:

| Invariant | Where it shows up in M3 |
|---|---|
| **Rule Zero** — AI output is not an HR record until a human promotes it | Fireflies summaries are AI-generated. They are stored as meeting records with a Fireflies provenance link, NEVER auto-promoted to coaching notes. The lead "convert to note" action is the human promotion. |
| **Consent is purpose-scoped** | New purposes (`fireflies_aggregation`, `pulse_submit`) get their own consent rows. `manual_coaching_note` consent does NOT cover them. |
| **Every sensitive read is audited** | Meeting detail reads, pulse free-text reads → `audit.ReadRecord`. List views are metadata-only and do not audit per-record. |
| **Visibility is explicit and immutable** | Meeting records carry visibility grants per assigned lead, granted at ingest time. Reassignment doesn't retroactively change historical grants — same as coaching notes. |
| **Retention and redaction are first-class** | Meeting records and pulse responses get the same `redacted_at` / `redacted_by` columns. Policy_owner can redact either. |
| **Uniform 404 across deny shapes** | Same response envelope across "no visibility" / "redacted" / "not found." |
| **Encryption at rest for sensitive content** | Meeting summaries + action items + pulse free-text encrypted via pgcrypto with the same key model. |
| **No secret personnel file** | Pulse and meeting data are subject-accessible through the SAR path once that ships. Don't introduce hidden buckets. |
| **Audit boundary on AI output** | Fireflies summary content carries an AI-source flag (a column or a deterministic property of the meeting record), surfaced in the UI as "AI-summarized by Fireflies." Display copy never claims a human wrote it. |
| **Single-process rate-limiter caveat carries** | Pulse public endpoint inherits the in-memory rate-limit. Multi-replica deployment of pulse needs the same shared backing store everything else does. |

## Locked decisions

The seven open questions from v1.0 are now answered. Full details
in [`M3.0-fireflies-design.md`](M3.0-fireflies-design.md); summary:

1. **Pulse pseudonymity:** per-contractor pulse is **attributed**,
   not anonymous. Aggregate / anonymous views with cohort floors
   are a later layer.
2. **Fireflies retention parity:** **mirror-on-deletion**. If
   Fireflies loses a meeting, we flip `availability_status =
   unavailable` and hide copied content; the metadata tombstone
   stays for provenance.
3. **External-participant meetings:** **metadata + Fireflies link
   only** for `client_call`. Summaries / action items not copied
   until a client-disclosure policy is written.
4. **Pulse email provider posture:** **required when M3.2 ships**.
   Same `providers/<vendor>/posture.md` file format the M3.0a CI
   gate validates. Tokens single-use, hashed at rest, server-side
   expiry.
5. **Calendar integration:** **deferred**. Fireflies meeting data
   is sufficient for MVP.
6. **Action-item promotion:** **action items are source material,
   not coaching notes.** A lead may copy / reference an action
   item into a manual coaching note; the resulting note's
   `author_id` is the lead, with a source row linking back to the
   meeting. Rule Zero preserved.
7. **Per-purpose encryption subkeys:** **keep the current single
   key for MVP.** Schema designs ahead are shaped to support a
   later swap without a rewrite. Reconsider during M3.3 hardening.

## Cross-references

- **M3.0a CI gate** ([`docs/m3-posture-check.md`](m3-posture-check.md))
  remains valid. It validates a provider posture file when
  `M3_AI_ENABLED=true`. Fireflies AI summaries are AI content
  for this gate's purposes — so once Fireflies ingestion ships,
  the gate will require `providers/fireflies/posture.md` signed
  off before the build can pass with AI enabled. The gate is
  vendor-agnostic; nothing about it changes for the reframe.
- **Design principles** ([`hr-dashboard-design-principles.md`](hr-dashboard-design-principles.md))
  unchanged. The reframe is consistent with all ten principles —
  in particular Principle 3 (source → fact → compiled view),
  Principle 4 (no secret personnel file), and Principle 9 (private
  means restricted, not undiscoverable).
- **Threat model** ([`hr-dashboard-threat-model.md`](hr-dashboard-threat-model.md))
  needs a small delta when M3.1 starts: add abuse paths for
  Fireflies-credential leak, pulse-token reuse, and AI-summary
  contents leaking through error logs. Not a M3.0-design blocker.
- **Access-control fixture matrix** ([`hr-dashboard-access-control-fixture-matrix.md`](hr-dashboard-access-control-fixture-matrix.md))
  v2.0 currently covers coaching notes + sources + redaction
  queue. M3.1 / M3.2 each bump the matrix with new rows for the
  new record types and purposes, same way M2.3 → M2.5 worked.

## What this document is not

A signoff. A schema commit. A green light to start M3.1
implementation.

The next gate is: answer the open questions above (or document
explicit deferral for each), and then write `M3.0-fireflies-design.md`
as the small design doc that locks the answers. Only then does
schema land.
