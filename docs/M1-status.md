# M1 status — functional prototype

_Last updated: 2026-05-12 (M3.4.1 Stage 4 — lead-prep — landed)._

_Hardening since M1 acceptance:_
* **M2.0a — production safety rails:** `api.NewServer` refuses to boot
  with `HR_ENV=production`/`prod` unless every production invariant
  holds (Google OAuth fully configured + hosted domain set, Secure
  cookies on, dev auth off, encryption key not the `.env.example`
  default and ≥16 chars, `HR_DASHBOARD_ADDR` explicit, database URLs
  not still carrying local-dev passwords or localhost hosts). See the
  README for the full contract.
* **M2.0b — CSRF + rate limiting:** per-session synchronizer token
  on all state-changing requests (skipped for dev-auth and GETs);
  in-memory token-bucket rate limiting on `/auth/login`,
  `/auth/callback` (per IP), `POST /auth/logout` and `POST /api/*`
  writes (per actor). `POST /auth/logout` moved behind
  `RequireSession + RequireCSRFForWrites`. See the README for the
  bucket configuration.
* **M2.0c — structured logs + health:** every HTTP request emits a
  single structured log line with `method / path / status / duration_ms
  / request_id / actor_id / auth_mode / rate_limited`. The middleware
  is body-blind (no note text, no CSRF tokens, no session tokens, no
  cookies in logs). Panic recovery logs `request_id` + panic class,
  client gets generic 500. `GET /healthz` (process alive) and
  `GET /readyz` (DB `SELECT 1`) are public, outside auth / CSRF /
  rate-limit. Logs format as logfmt in dev, JSON in `staging`/`prod`.
* **M2.2a — reviewer separation + resolved history:** policy_owner
  cannot approve or reject a request they submitted (service-layer
  decider returns uniform deny; DB-level `WITH CHECK` on the
  resolutions INSERT policy is the defence-in-depth wall, migration
  013). `GET /api/redaction-queue/resolved` lists the history of
  approved + rejected requests; body and justification are absent
  from the list shape (same metadata-only contract as the pending
  queue). UI grows Pending / Resolved tabs in the policy-owner view.
* **M2.2b — audit target refinement:** `audit.DeciderExtras` now
  carries an optional `RecordID` override alongside `SubjectID`.
  `ReadForRedactionReview` uses it to point the
  `audit.read_authorization_decisions` row at the underlying
  `timeline_entry.id` instead of the `redaction_request.id` the API
  receives. The two are 1:1, but the timeline entry is the canonical
  "thing the actor read." Closes the M2.1 follow-up.
* **M2.2c — resolution categories + notes:** both approve and reject
  require a `resolutionCategory` (enum with six values: record_inaccurate,
  inappropriate_content, insufficient_basis, duplicate_request,
  policy_not_met, other). Optional `notes_encrypted` carries
  policy-internal text encrypted at the same M1 key as note bodies;
  list endpoints never surface decrypted notes. Migration 014
  introduces the `resolution_category` enum + the
  `notes_encrypted BYTEA NULL` column. Resolved tab in the UI shows
  the resolution category alongside the outcome pill.
* **M2.3 — source-backed coaching:** coaching notes can now be
  grounded in evidence (links, excerpts, observations). Migration
  015 adds the `sources` table; the `record_type` enum gets a
  `'source'` value and the `source_view` purpose is added.
  Three audited routes: `POST /api/coaching-notes/{id}/sources`,
  `GET /api/sources/{id}` (metadata + decrypted body for excerpt /
  observation, metadata only for link), `GET /api/sources/{id}/open`
  (audits, then `302` to the URL for `kind=link`, with `Cache-Control:
  no-store` and `Referrer-Policy: no-referrer`; uniform `404`
  otherwise, so the URL never leaks to unauthorized actors). UI
  surfaces source chips on each note + an attach modal supporting
  the three kinds. Clicking a link chip routes through `/open`;
  clicking an excerpt / observation chip opens an audited detail
  modal. M2.3a was schema + service; M2.3b is API + UI.
* **M2.4 — source redaction UI (unilateral path):** closes the
  loop M2.3 opened. New `POST /api/sources/{id}/redact` exposes
  the existing `coaching.RedactSource` service — policy_owner
  only; lead / contractor / already-redacted all return uniform
  `404`. Audit row lands as `record_type=source`,
  `outcome=redacted`. Migration 016 widens the policy_owner
  timeline_entries SELECT to also match `purpose=source_view`
  so the existing detail endpoint works for policy_owner without
  introducing a parallel read path. UI: the queue-detail panel
  now lists attached source chips; clicking opens the detail
  modal, which gains a "Redact source" affordance for
  policy_owner with confirm copy clarifying that the parent note
  is untouched. Closes M2.3 follow-up #1.
* **M3.2 — Pulse MVP design doc v1.1 (5 amendments accepted).**
  Locked-decisions document at
  [`docs/M3.2-pulse-design.md`](M3.2-pulse-design.md) covering the
  ten gating questions and folding in five amendments:
  (1) free text is contractor-submitted text only — never converted
  into a score, sentiment, or hidden conclusion; (2) tokens are
  single-use, multi-use requires a separate amendment;
  (3) M3.2a may build the schema + service + token submit path +
  ConsoleMailer / dev preview without the email provider posture
  file (M3.2b stays blocked); (4) profile metrics are descriptive
  only — exhaustive list, no benchmark / rank / percentile /
  health score / performance label / sentiment / risk; (5)
  event-based invitations require a human-readable `event_label`
  + `event_date` (no calendar integration), enforced at the
  service input AND by a DB-level CHECK.
* **M3.2a — Pulse MVP (metadata-only path, no real email):**
  the M3.2 design's first implementation slice. Schema (migrations
  019/020): `record_type` REUSES the Phase-0-reserved
  `pulse_response` value (no new enum value added); five new
  purposes (`pulse_send`, `pulse_view`, `pulse_view_content`,
  `pulse_submit`, `pulse_intake_review`); a new
  `hr_dashboard_pulse_responder` Postgres login role
  (NOBYPASSRLS); `pulse_templates` + `pulse_questions`
  (seeded with Weekly check-in + Event reflection); 
  `pulse_invitations` with `token_hash BYTEA UNIQUE`, the
  Amendment-5 `event_label` + `event_date` columns and CHECK;
  `pulse_responses` with `value_int` / `value_bool` /
  `value_encrypted` (exactly one populated per row) +
  likert-range CHECK. Seeds the pulse-token-verifier service
  principal at `5e7e1ce0-0000-0000-0000-000000000002`, distinct
  from the Fireflies sync principal. RLS policies cover all four
  purposes; the responder SELECT predicate is deliberately
  widened to allow both pre- and post-submit invitation states
  (PG requires the post-update row to remain visible), with the
  substantive single-use guarantee living in the service-layer
  WHERE clauses. New `internal/pulse` package: `Mailer`
  interface + `ConsoleMailer` (dev delivery channel; structured
  log line redacts the URL); `InviteService.CreateInvitation`
  (hashes the token, INSERTs the row, hands the raw URL to the
  Mailer inside the tx so an undeliverable invitation never
  persists); `RespondService.ResolveToken` + `Submit` (single-
  use via `SELECT FOR UPDATE NOWAIT` + responded_at IS NULL
  filter; every "not a live pulse" reason collapses to a
  uniform `ErrInvalidToken`); `ReadService.LoadMetrics`
  (descriptive only — Amendment 4 exhaustive list) +
  `ReadFreeText` (audited via `audit.ReadRecord` with
  `record_type='pulse_response'`, `purpose='pulse_view_content'`).
  CLI / API split:
  - `POST /api/pulse/invitations` — lead create
    (CSRF + per-actor rate limit + RequireSession).
  - `GET /api/contractors/{id}/pulse` — descriptive metrics view
    (Amendment 4 tripwire on the JSON shape).
  - `GET /api/contractors/{id}/pulse/invitations` — list.
  - `GET /api/pulse/responses/{id}` — audited body decrypt.
  - `GET /pulse/{token}` and `POST /pulse/{token}` —
    UNAUTHENTICATED contractor surface, per-IP rate-limited,
    CSRF middleware skipped (no session). Conservative headers
    on every response (allow OR deny): `Cache-Control:
    no-store`, `Referrer-Policy: no-referrer`, `X-Frame-Options:
    DENY`, `Content-Security-Policy: default-src 'none'; style-
    src 'unsafe-inline'; form-action 'self'; base-uri 'none'`.
    Uniform invalid-link copy across all "not a live pulse"
    states (no oracle).
  Token-leak hardening (M3.2a.5): `auth.RedactSensitivePath`
  scrubs `/pulse/{token}` → `/pulse/[redacted]` BEFORE logging
  in both the request-log middleware AND the API panic-recovery
  handler. Registry-driven so a future bearer-token surface is
  one entry. Production never returns `previewUrl` via the API:
  `Server.pulsePreviewURLAllowed()` is double-gated (HR_ENV !=
  production AND configured Mailer permits). New production
  boot check: `HR_DASHBOARD_PUBLIC_URL` is required and must be
  https://. Seed CLI: drives the real services (not a migration
  bypass) to land 1 responded + 1 expired pulse on Aurora's
  profile, so the dev UI shows a populated metric card out of
  the box. Lead UI: Pulse section between Meeting intelligence
  and Timeline; stat row (latest avg + response rate); raw
  sparkline (no smoothing, no threshold bands); verbatim
  free-text list; event-feedback subhead; Send-pulse modal
  with event-field toggle. Tests:
    - 4 unit + 9 integration in `internal/pulse` (token,
      mailer, classify, invite, submit, single-use, encrypted-
      at-rest round-trip, audit pair lands, cross-lead deny,
      metrics empty shape).
    - 11 HTTP E2E in `internal/api` including the tripwire on
      descriptive-only metrics (asserts allowed key set AND
      absence of forbidden substrings) and a real request-log
      capture proving `/pulse/{token}` is redacted in the log.
    - Schema-pin in `internal/testharness` updated for the
      new purposes + service principal.
  Full `go test ./...` green across all 8 packages.
  M3.2b (real SMTP / external provider) remains blocked on a
  signed `providers/<email-vendor>/posture.md` passing the
  M3.0a CI gate.
* **M3.1a — Fireflies metadata ingest + meeting intelligence:**
  the first M3 slice that touches Fireflies. Metadata only — no
  AI summaries, no action items, no transcript body. Two migrations:
  017 adds `record_type='meeting'` + `person_role='service'` + three
  purposes (`fireflies_ingest`, `meeting_view`, `meeting_intake_review`)
  in their own commit so the new enum values are usable in 018;
  018 creates `meeting_records` + `meeting_participants` with FORCE
  RLS, seeds a deterministic service principal
  (`5e7e1ce0-0000-0000-0000-000000000001`), and lands the policies:
  lead SELECT under `meeting_view` joins through active
  `relationships` (no per-meeting `visibility_grants` row),
  policy_owner SELECT under `meeting_intake_review` (UI deferred),
  service INSERT/UPDATE under `fireflies_ingest` with `role='service'`
  WITH CHECK. New `internal/meetings` package: `FirefliesClient`
  interface + `LiveClient` (HTTPS GraphQL, projects only the M3.1a
  metadata fields) + `FakeClient` (tests); classification + mapping
  per design v1.1 (verified-email-only, no fuzzy matching); offset
  paginated sync that skips `is_live=true`, upserts via
  `ON CONFLICT (fireflies_meeting_id)`, rebuilds the participant
  set per run, and emits structured counters every page + per
  meeting; an audited list + detail read path. CLI at
  `cmd/hr_dashboard_fireflies_sync` defaults to dry-run
  (`--apply=false`), reads `HR_FIREFLIES_API_KEY` and
  `APP_DATABASE_URL`. New API routes (audit-mirroring the M2.3 /
  M2.6 source patterns): `GET /api/contractors/{id}/meetings`
  (RLS-only list, no per-row audit), `GET /api/meetings/{id}`
  (audited via `audit.ReadRecord`), and `GET /api/meetings/{id}/open`
  (audited HTML interstitial with `rel="noreferrer noopener"` +
  `Cache-Control: no-store` + `Referrer-Policy: no-referrer` +
  `X-Frame-Options: DENY`; uniform 404 on any deny). UI grows a
  "Meeting intelligence" section above the timeline on each
  contractor profile, visually distinct so leads never confuse what
  Fireflies ingested with what they wrote. 19 new tests pass
  (8 sync/classify/parse unit + integration; 9 read/RLS via the
  harness; 11 HTTP E2E covering allow + deny + cross-purpose +
  unauthenticated + interstitial security). Access-control fixture
  matrix bumped to v2.1 with the new "Meetings (M3.1a)" section
  and meeting-ingest write rows. Seed CLI extended to drive
  `meetings.Sync` against a `FakeClient` so the dev UI lands on
  three populated meeting cards under Aurora's profile. **What this
  does NOT include:** AI summary / action item ingest (gated on
  M3.0a posture file → M3.1b); transcript body (separate design
  pass, never on the M3 roadmap); manual mapping override UI for
  ambiguous/unmatched meetings (M3.3 candidate); webhook ingest
  (poll-only for MVP); per-meeting ingest audit row (logs are the
  canonical record for the batch sync — future hardening).
* **M3.0 — Fireflies integration design doc:** locked-decisions
  document at [`docs/M3.0-fireflies-design.md`](M3.0-fireflies-design.md).
  The seven open questions from the M3 roadmap are answered.
  Key structural decision: **metadata ingest vs AI-content ingest
  are gated separately.** Fireflies metadata (meeting id, title,
  participants, organizer, date, Fireflies link, our local
  classification) can be designed and built without the M3.0a
  AI posture gate — the gate only fires when we copy AI-derived
  content into our DB. M3.1 split into **M3.1a** (metadata-only,
  unblocked) and **M3.1b** (summary + action items, gated on
  `providers/fireflies/posture.md` signoff). Locked answers:
  attributed (not anonymous) pulse responses; mirror-on-deletion
  Fireflies retention; metadata-only ingest for client calls;
  email provider posture file required for M3.2; calendar
  integration deferred; action items are source material not
  coaching notes; single encryption key for MVP with schema
  shaped for a later swap. Eight first-principles constraints
  locked in for all M3.x slices: no Fireflies meeting stored as
  a coaching note; manual notes stay human-authored; AI summaries
  are source material not HR conclusions; no sentiment / scoring
  / risk labels; verified-email-only contractor mapping;
  idempotent / paginated / observable sync; server-side-only API
  keys; meeting intelligence in its own UI section. Schema sketches
  for `meeting_records` and `meeting_participants` included.
  Updated roadmap to v1.1.
* **M3 reframe — Contractor Intelligence Dashboard:** the product
  thesis shifted from "AI shadow mode" to "aggregate Fireflies +
  pulse + lead notes into a contractor-centric workspace." The
  M3.0a posture-check CI gate stays valid (Fireflies AI summaries
  are AI content for the gate's purposes). The detailed plan
  lives in [`docs/M3-roadmap.md`](M3-roadmap.md): first-principles
  analysis across safety / security / reliability / scalability /
  code clarity; four slices (M3.0 Fireflies design, M3.1 Fireflies
  ingest, M3.2 pulse MVP, M3.3 lead workspace); schema sketches;
  explicit deferrals; safety boundaries to preserve; seven open
  questions that must be answered before M3.1 implementation
  starts. No code in this turn — design / analysis only.
* **M2.7 — accessibility review:** four-pass keyboard / focus /
  contrast / ARIA sweep across the lead and policy-owner UIs.
  Pass 1: every modal (actor selector, redaction request, attach
  source, source detail) routes through `openModal` / `closeModal`
  helpers that capture the opener, trap Tab and Shift+Tab inside
  the modal, treat ESC as a close intent, and restore focus to
  the opener on close. Pass 2: universal `:focus-visible` ring on
  every interactive surface; redacted source chips become disabled
  `<button>`s with `aria-disabled="true"` + descriptive
  `aria-label`s; live `<div role="status" aria-live="polite">`
  used only for triggered async state changes (e.g. redaction
  submitted), not static page-load state. Pass 3: `--ink-muted`
  bumped from `#756e60` to `#605a4f` to clear AA 4.5:1 on cream
  (smoke-measured 5.98:1); explicit `:disabled` styling instead
  of browser defaults. Pass 4: queue tabs implement the ARIA
  Authoring Practices tablist pattern — Left/Right/Home/End
  arrow navigation with roving `tabindex` and `aria-selected`
  flipping. Tripwire test
  (`TestStaticFiles_AccessibilityWiring`) asserts the 15 key
  static markers stay in place; functional verification was a
  manual keyboard smoke in preview (tab wrap, ESC close, focus
  restore, arrow tab nav). No product feature changes.
* **M3.0a — provider-posture CI gate:** lands the build gate that
  the M3.0 AI shadow-mode work depends on, without landing any
  AI code itself. New `cmd/m3_posture_check` validator + tiny
  `internal/m3posture` package + Makefile target +
  `docs/m3-posture-check.md` (the gate contract) +
  `docs/m3-provider-posture-template.md` (the frontmatter
  template; intentionally invalid so a mis-pointed gate fails
  closed). Behaviour: when `M3_AI_ENABLED` is unset the gate is
  a no-op (CI doesn't block on a posture file that isn't
  relevant yet); when `M3_AI_ENABLED=true` the gate refuses to
  pass unless `M3_PROVIDER_POSTURE_PATH` resolves to a markdown
  file whose YAML frontmatter has `provider`, `model_id`
  (matching `M3_MODEL_ID` env var), `zero_retention_or_no_training`
  (must be true; default false), `approved_by` (non-empty),
  `approved_at`, and `expires_at` (must not have passed). 8
  validator tests cover happy path + every refusal path + the
  joined-error contract. **What this does NOT include:** AI
  schema, draft tables, model client, prompts, runtime, UI —
  none of those land until policy / consent / provider sign-off
  exist outside this repo.
* **M2.6 — link-open interstitial:** `GET /api/sources/{id}/open`
  no longer 302s to the external URL. Instead it renders an
  internal HTML interstitial that shows the destination, says the
  open was audited, and offers an explicit Continue anchor with
  `rel="noreferrer noopener"`. Audit semantics unchanged — the
  audit row still lands before the page renders. Header set:
  `Cache-Control: no-store`, `Referrer-Policy: no-referrer`,
  `X-Frame-Options: DENY`. The URL is also validated server-side
  to be `http`/`https` only at the open boundary (defence-in-depth
  against an attached source whose URL was set to `javascript:`
  or `data:` — uniform 404 in that case). User-supplied label and
  URL are HTML-escaped before rendering. Closes M2.3 follow-up #2.
* **M2.5 — access-control matrix refresh:** the HR repo now
  owns its trust contract. Three founding docs (design
  principles, threat model, access-control fixture matrix)
  copied into `docs/` with provenance headers pointing back at
  the Phase 0 originals. Fixture matrix bumped from v1.0 to
  v2.0: added `policy_owner` rows, the M2.1 redaction-request
  lifecycle, the M2.3/M2.4 source lifecycle, new purposes
  (`request_redaction`, `source_view`), new decision codes
  (`deny_already_pending`, `deny_already_redacted`), new
  outcome code (`rejected_request`), the `source` record type,
  the M2.4 policy widening, and a `Test Coverage` column on
  every row mapping to the asserting test (or `gap` / `future`).
  All 54 cited test names verified against the codebase. One
  real gap closed in the same slice:
  `TestReadCoachingNote_ConsentRevokedDenied` (read-side
  `deny_consent_missing`). Remaining gaps (admin / break-glass /
  audit-event surfaces, historical-grant fixture, /open of a
  redacted link) are documented and deferred. Closes M2.4
  follow-up #1.
* **M2.1 — redaction review queue:** first policy_owner surface.
  `GET /api/redaction-queue` lists pending requests (metadata only,
  no body, no justification). `GET /api/redaction-queue/{id}` is an
  audited body+justification read. `POST .../approve` routes through
  `coaching.RedactCoachingNote` with the request id so the note
  tombstones and the resolution row land in one transaction.
  `POST .../reject` writes a `rejected` resolution; note is
  unchanged. Lead/contractor actors get uniform 404 — the queue is
  invisible to them. UI branches on `/api/me` role: policy_owners
  land directly on the queue view.

## Running tests locally

`go test -p 1 ./internal/...` (with `DATABASE_URL` + `APP_DATABASE_URL`
set per `.env.example`). The `-p 1` is binding since M3.6: the
mirror-on-deletion sweep is a GLOBAL counter on `meeting_records`, so
parallel-package execution can contend on the shared dev DB. Tests
inside each package still run sequentially (no `t.Parallel()`); only
inter-package parallelism is disabled. CI uses the same flag (see
`.github/workflows/ci.yml`).

If you want to run a single package only, the flag is optional:
`go test ./internal/meetings/` is fine on its own.

## Open follow-ups

Logged at acceptance time and held here so future-me sees them before
declaring a slice "done for real."

### From M3.0a posture-walkthrough (2026-05-12)

1. **Rename `zero_retention_or_no_training` for honest semantics.** The
   posture frontmatter field's name uses `OR`, but the operator
   policy is strictly AND: Fireflies must not train on our data
   AND must have documented retention/deletion terms (true zero
   retention preferred; bounded contractual retention acceptable
   only if explicit in the signed DPA/order form; indefinite
   retention not acceptable). Reading the field name literally
   permits a loophole interpretation that the policy forbids. The
   `notes:` field is the load-bearing audit trail (must state
   Template A "true zero retention" or Template B "bounded
   retention + no-training"), but the boolean's name should match
   the standard. Renaming requires:
     - Code in `cmd/m3_posture_check` + `internal/m3posture`
     - Doc updates in `docs/m3-posture-check.md` +
       `docs/m3-provider-posture-template.md`
     - Migration of any existing posture files
       (currently `providers/fireflies/posture.md` +
       `providers/_llm_vendor_/posture.md`, both fail-closed
       drafts)
   Better as a doc-and-rename slice (call it M3.0a.1) after
   Stage 2/3 ship — not blocking the real Fireflies-unlocked work.

### From M3.2a build (2026-05-12)

1. **Per-invitation send audit row.** Pulse send currently has
   no `audit.write_attempts` row; the canonical operational
   record is the request log + the structured
   `pulse_invitation_email_rendered` line. Per-invitation
   audit makes ingest discoverable via the same audit surface
   as coaching-note writes. Same shape as the M3.1a per-meeting
   ingest follow-up. Decide in an M3.x hardening slice.
2. **Mark-expired sweep.** `pulse_invitations.status` is
   updated only by the responder UPDATE (sent → responded);
   expired invitations stay `status='sent'` until a future
   sweep flips them to `expired`. The metrics path already
   computes "expired" on the fly via `expires_at < NOW()`,
   but a small background job would normalise the column for
   future queries / dashboards. Out of scope for M3.2a.
3. **Policy_owner pulse review UI.** The
   `pulse_intake_review` purpose + SELECT/UPDATE policies are
   in place (migration 020). No UI yet — mirrors the M2.1
   redaction-queue shape and lands in a later slice.
4. **Pulse redaction surface.** The schema columns
   (`redacted_at`, `redacted_by`, `redacted_reason`,
   `retention_class`) are present on both `pulse_invitations`
   and `pulse_responses` so the future redaction policy can
   land without a schema change, but the actual policy +
   handler + UI are deferred.
5. **Per-token rate limit / proof-of-work for `/pulse/{token}`.**
   Currently per-IP only (30/min, burst 10). A future
   hardening pass could rate-limit per-token to bound abuse
   that comes through different IPs (e.g., a leaked
   email forwarded across multiple devices). Probably
   unnecessary in practice, but worth logging.
6. **Pulse template authoring UI.** MVP seeds two templates
   via migration. Admin / policy_owner self-serve authoring
   (add / version / archive templates) is a deferred slice.
7. **Aggregate / anonymous pulse view.** The design doc
   locks per-contractor attribution. A separate anonymous /
   cohort view with a ≥5 floor is logged for a much later
   slice; this is intentionally NOT a quick follow-up.
8. **PG RLS gotcha note.** Migration 020 needed two
   non-obvious widenings: (a) `pulse_invitations_lead_select`
   USING accepts `pulse_send` and `pulse_view_content` in
   addition to `pulse_view` (so INSERT...RETURNING and the
   pulse_responses join under content-read both find the
   parent row); (b) `pulse_invitations_responder_select`
   USING accepts both pre- and post-submit states (PG
   requires the post-update row to remain visible to the
   actor). The substantive single-use guarantee therefore
   lives in the service-layer WHERE clauses. Both are
   documented in the migration's inline comments and in the
   respond.go service queries. A future RLS audit should
   re-read those two policies first.

### From M3.1a acceptance (2026-05-11)

1. **Per-meeting ingest audit row.** Sync currently records its
   activity through structured logs (`fireflies_sync_*`). Compare
   with the coaching-note write path, which lands an
   `audit.write_attempts` row per attempt. A per-meeting ingest
   audit row would make ingest discoverable via the same audit
   surface as everything else; the cost is a higher write volume
   on full re-syncs. Decide in an M3.x hardening slice.
2. **Mark-unavailable / mirror-on-deletion pass.** The design doc
   locks "Mirror-on-deletion": if a meeting becomes inaccessible
   in Fireflies, flip `availability_status='unavailable'`. M3.1a
   handles UPSERT but not the inverse (detect meetings the sync
   no longer returns). A second pass or a separate reconcile
   command lands later. Until it ships, deleted Fireflies
   meetings remain marked `available` in our DB.
3. **Intake review UI for ambiguous / unmatched meetings.** The
   `meeting_intake_review` purpose + SELECT policy are in place
   (migration 018). No UI surfaces them yet. M3.3 candidate.
4. **Manual mapping override.** When the intake-review UI lands,
   it needs an action to assign an ambiguous/unmatched meeting
   to a contractor (or mark it as not-coachable). M3.3 candidate.
5. **Migration role can't seed meeting fixtures directly.** Forced
   RLS on `meeting_records` blocks the migration role from
   INSERT. The seed CLI now drives `meetings.Sync` through a
   `FakeClient` to land dev fixtures — production-shape writes,
   real RLS, real classification. No matrix change needed; the
   pattern is intentional (matches the coaching-note seed shape).
6. **`policy_owner` cannot use `meeting_view`:** confirmed by
   tests. The cross-purpose escalation is denied at RLS. Logged
   here so a future "policy_owner can see all meetings" feature
   request lands as an explicit new purpose, not a quiet RLS
   widening.

### From M3.0a acceptance (2026-05-11)

1. **Wire `make m3-posture-check` into CI when an AI deployment
   path exists.** The gate is implemented, tested, and documented,
   but it currently lives outside any CI pipeline. Wiring it in
   *now* (with `M3_AI_ENABLED` unset) would produce a passing
   no-op step every build — defensible as a tripwire, but adds
   noise. Cleaner: defer the wiring until there's an environment
   that actually sets `M3_AI_ENABLED=true`, so the first time the
   gate runs in CI it's enforcing something real. Documented here
   so the wiring isn't forgotten when AI work resumes.

### From M2.6 acceptance (2026-05-11)

1. **Dev-auth doesn't carry through new-tab navigation.** The lead
   UI's source-chip click calls `window.open('/api/sources/{id}/open')`
   in a new tab. The X-Dev-Actor-Id header is set by the JS
   `api()` helper on `fetch()` calls; browsers don't propagate it
   to a top-level navigation. In production with a real session
   cookie this works (SameSite=Lax sends the cookie on top-level
   navs); in dev mode the chip click 401s. Worth either (a)
   rendering the interstitial via fetch+blob URL from the JS so
   the header is honoured, or (b) accepting this as a dev-only
   inconvenience documented in the README. Latent pre-M2.6 —
   M2.6's interstitial inherits the same constraint.

### From M2.4 acceptance (2026-05-11)

1. **Reflect M2.4 policy widening in the access-control fixture
   matrix.** _(M2.5 addressed: matrix v2.0 includes the
   `policy_owner timeline_entries SELECT under source_view`
   edge-case note + an explicit row in the source lifecycle
   table mapping it to `TestQueueDetail_IncludesSourcesMetadata`
   + `TestSourceRedact_PolicyOwnerSucceeds`.)_

### From M2.3 acceptance (2026-05-11)

1. **Source redaction UI for policy_owner.** _(M2.4 addressed:
   `POST /api/sources/{id}/redact` + queue-detail source chips +
   detail-modal Redact action.)_
2. **Link-open hardening.** _(M2.6 addressed: `/api/sources/{id}/open`
   now renders an audited HTML interstitial with `rel="noreferrer
   noopener"` Continue anchor + `X-Frame-Options: DENY` +
   non-http(s) scheme rejection.)_

### From M2.1 acceptance (2026-05-11)

1. **Audit target refinement.** _(M2.2b addressed: `audit.DeciderExtras`
   now carries an optional `RecordID` override; `ReadForRedactionReview`
   audits the underlying `timeline_entry.id`.)_
2. **Reviewer separation.** _(M2.2a addressed: service-layer decider
   plus DB-level `WITH CHECK` on the resolutions INSERT policy.)_
3. **Justification visibility.** Decrypted justification is shown to
   any policy_owner on the detail view. Acceptable for the v0.5
   prototype; production needs a written policy on who can read
   justification text and whether the read should require an
   explicit purpose/reason field. Possibly a second tier of
   "policy_owner_senior" or similar.


This is a working v0.5 prototype, not a production system. It is safe
to demo internally and to keep using for design-validation; it is **not**
ready for real HR coaching data.

This document exists so future-me, future-reviewer, and future-product
don't conflate "feels complete in the browser" with "ready for HR use."

---

## What works

End-to-end loop, fresh `db-reset → migrate → seed → serve`:

- **Authentication.** Server-side Google Workspace OAuth (when
  configured) or local `X-Dev-Actor-Id` header. Browser never sees a
  Google token. Session cookie is an opaque 256-bit random; only the
  sha256 hash lives in the DB. Sessions slide on 12h inactivity, hard
  ceiling 30d.
- **Identity linking.** First Google login matches `(provider, sub)`
  or one-time link-by-verified-email against an existing `people`
  row with no existing Google identity. People are never
  auto-created. Denials use a neutral message.
- **Dashboard.** Lead lands signed-in, sees their active crew and
  past stewardship, auto-selects the longest-tenured contractor.
- **Notes.** Lead writes shared / restricted notes, writes corrections
  that link via `corrects_id` (no mutation of prior entries).
- **Redaction requests.** Lead submits a request with a reason
  category and an optional encrypted justification. Policy-owner role
  resolves it via a service-layer redaction that produces an
  audited tombstone visible in the timeline.
- **Tombstone.** Redacted notes render with date, reviewer name, and
  high-level reason category — never the original body or the
  encrypted justification.
- **Sign out.** `POST /auth/logout` revokes the session row and clears
  the cookie; the UI clears local state and returns to the sign-in
  view.
- **Encryption at rest.** Coaching note bodies and redaction-request
  justifications are encrypted via pgcrypto with `HR_COACHING_NOTE_KEY`.
- **RLS.** All sensitive tables run `FORCE ROW LEVEL SECURITY`. App
  pool has narrow grants. Migration role can DDL but not bypass RLS on
  read. No role in the database carries `BYPASSRLS` (asserted by test).
- **Audit.** Every authenticated read of a coaching note and every
  successful write emits paired authorization + delivery rows, sharing
  a request_id, atomically with the data change.
- **Uniform 404.** Every access denial — wrong actor, missing record,
  consent revoked — returns the same response shape.
- **Tests.** Full Go test suite green; `go vet ./...` clean. Auth
  subsystem has store-level + end-to-end callback / logout coverage
  with an injected verifier and code-exchange.

---

## Intentionally out of scope for M1

Not bugs. Not omissions. Decided.

- **Contractor-facing surface.** No subject view, no subject export,
  no consent UI for the subject. The current dashboard is lead-only.
- **Multiple reviewers / quorum on redactions.** A single
  `policy_owner` role resolves a request. No second-reviewer
  requirement, no escalation path. _(M2.1 wired the queue; the
  single-reviewer policy is unchanged.)_
- **AI-drafted notes.** The design has "rule zero" (humans promote AI
  drafts; AI never writes to the record without an explicit promote
  step), but no AI integration is wired up.
- **Source-backed coaching.** The design principle is to attach
  source evidence to coaching notes. The schema and UI don't model
  this yet.
- **In-product retention / DSR tooling.** Retention class is stored
  as a column. Nothing automatically applies retention. Subject Access
  / Right-to-Erasure go through manual operator action.
- **Per-purpose encryption keys.** One symmetric key encrypts every
  coaching body and every redaction justification.
- _(M2.0b: addressed — per-session CSRF synchronizer token on
  state-changing requests; see "Hardening since M1 acceptance".)_
- **Email-based account creation.** The link-by-email path requires an
  existing `people` row. Adding new people remains a migration-role
  operation.
- **Notifications.** No email, no Slack, no inbox. Pending redactions
  surface only on the lead timeline.

---

## What must happen before real HR use

Listed roughly in the order I'd tackle them, but every item below is
blocking.

### Governance & policy
1. **Written retention policy** mapping `retention_class` values to
   concrete intervals, and an enforcement job that respects them.
2. **DPIA / data-protection assessment** signed off by the
   organisation's privacy reviewer for the categories of data this
   stores (subjective coaching observations about identifiable
   workers).
3. **Subject-access procedure**: who runs the export, what's included,
   how the encrypted bodies are decrypted, and the audit trail for the
   export itself.
4. **Right-to-erasure procedure**: tombstone vs. true deletion
   policy, key-shred fallback.
5. **Reviewer model**: replace the single `policy_owner` role with a
   second-reviewer requirement on every redaction resolution.

### Security hardening
6. **Key management**: move `HR_COACHING_NOTE_KEY` to a real secret
   manager (KMS / vault), support rotation, and consider per-purpose
   subkeys so a body-key compromise doesn't expose redaction
   justifications.
7. _(M2.0b: addressed.)_
8. _(M2.0b: addressed for the prototype with an in-memory limiter.
   Real deploys need a shared backing store across replicas.)_
9. **HSTS + force-Secure cookies** in any environment that serves
   over HTTPS (the config wires `SecureCookies` but the server
   doesn't terminate TLS itself — reverse-proxy config is part of the
   deployment story).
10. **Audit-log export** to an append-only sink outside the
    application database, so a DB compromise can't rewrite history.
11. **Backup + restore drill** including the encryption key. A backup
    you can't decrypt is not a backup.

### Operability
12. _(M2.0c: `/healthz` + `/readyz` added.)_ Encryption-key liveness
    is still implicit — `HR_COACHING_NOTE_KEY` is checked at startup
    but not surfaced on `/readyz`. Worth flagging if a future deploy
    can hot-swap keys.
13. _(M2.0c: structured per-request logs in place, body-blind.)_ Real
    deploys still need a log aggregator + retention policy + alerting
    on the structured fields.
14. **Metrics** for request volume, audit-row insert rate, redaction
    request rate, login failure rate.
15. **Deployment story**: container image, secrets injection,
    reverse-proxy config, migration runbook.

### Product readiness
16. **Real-user acceptance**: at minimum one lead and one
    policy-owner doing a coaching cycle end-to-end on staging data,
    not seed data.
17. **Empty-states + error copy review**. The current copy is
    placeholder.
18. **Accessibility audit** of the lead UI (focus order, contrast,
    screen-reader labels). The vanilla-HTML approach is forgiving
    here but nothing has been verified.

---

## Acceptance check, 2026-05-11

Reset-from-empty validated by the M1 acceptance review:

| # | Check | Result |
|---|---|---|
| 1 | Fresh `db-reset` → `migrate` → `seed` → `serve` boots clean | ok |
| 2 | Dev-auth `/api/me` returns 200 + correct actor; unauthenticated returns 401 | ok |
| 3 | OAuth-disabled state: `/auth/info` reflects it; `/auth/login` returns 503; sign-in UI shows the "not configured" notice | ok |
| 4 | No actor IDs appear in any client-sent JSON body (`subjectId`, `body`, `kind`, `correctsId`, `reasonCategory`, `justification` only) | ok |
| 5 | All coaching-body reads go through `coaching.ReadCoachingNote`; the one direct `FROM timeline_entries` query selects IDs only | ok |
| 6 | UI exposes no `request_id` / decision codes / audit internals | ok |
| 7 | A newly-requested redaction is present in the timeline after a re-fetch, with `pendingRedaction` populated and `justification` text never present in the response | ok |
| 8 | `/auth/logout` always returns 204 + a cookie-clearing `Set-Cookie`; UI logout drops localStorage and returns to sign-in | ok |
| 9 | `go vet ./...` and `go test ./...` are clean | ok |

## Acceptance check, 2026-05-11 (M3.1a)

Ten-step reset-from-empty validation for the metadata-only Fireflies
ingest. Executed against a fresh `db-reset → migrate → seed → serve`
on 2026-05-11.

| # | Check | Result |
|---|---|---|
| 1 | Fresh `db-reset → migrate → seed → serve`; 18 migrations apply cleanly; seed lands 3 meeting records via `meetings.Sync` (production write path); server `/readyz` returns 200 | ok |
| 2 | `GET /` serves the lead UI with the "Meeting intelligence" section ordered above the timeline (markers `meetings__heading`, `meetings-list`, `meetings-empty` present in served HTML; render hooks `refreshMeetings` / `renderMeetingCard` present in served JS) | ok |
| 3 | `GET /api/contractors/{Aurora}/meetings` returns the 2 matched meetings only (`1:1 — performance review`, `Renewal pipeline walkthrough`); both `mapping_status=matched`, both with `subject_person_id=Aurora` | ok |
| 4 | The seeded ambiguous "Q2 team sync" (A + B both attending → `mapping_status=ambiguous`, `subject_person_id=NULL`) does NOT appear in Aurora's list and does NOT appear in Tomás's list (which returns `{"meetings":[]}`) | ok |
| 5 | `GET /api/meetings/{id}/open` returns HTTP 200 with `Content-Type: text/html` (not a 302); headers `Cache-Control: no-store`, `Referrer-Policy: no-referrer`, `X-Frame-Options: DENY`; Continue anchor carries `rel="noreferrer noopener"`; `app.js` contains zero direct `fireflies.ai` href constructions — every open routes through `/api/meetings/{id}/open` | ok |
| 6 | Two endpoint calls (`GET /api/meetings/{id}` + `/open`) advance the `audit.read_authorization_decisions` count from 2 → 4 with `decision='allow'`, `purpose_name='meeting_view'`, `record_type='meeting'`; matching `audit.read_delivery_results` rows with `outcome='delivered'`; `subject_person_id` correctly folded onto the authorization row via `DeciderExtras` | ok |
| 7 | Cross-lead access (a fresh `Stranger Lead` with no relationship to Aurora) returns uniform `{"code":"not_found","message":"Resource not found or access denied."}` on both detail and /open; no `fireflies.ai` URL appears in the 404 body; list endpoint returns `{"meetings":[]}` rather than 404 (same uniform "no signal" shape); the assigned lead hitting the ambiguous meeting's id also gets 404; deny audit rows land with `decision='deny_no_grant'`; zero delivery rows for the denied reads | ok |
| 8 | `\d meeting_records` and `\d meeting_participants` carry no `summary`/`action_items`/`sentiment`/`keyword`/`outline`/`overview`/`transcript`/`topics`/`speakers` columns; list + detail JSON responses contain none of those fields; `app.js` contains no AI-content references; the live `transcripts` GraphQL query in `client.go` projects only the M3.1a metadata fields; the only "summaries / action items" strings in `index.html` are the deliberate negating copy on the section's pill ("Fireflies metadata — no summaries or action items in this view") | ok |
| 9 | Re-running the seed (which re-drives `meetings.Sync`) keeps the row count at exactly 3 in `meeting_records` and 7 in `meeting_participants`; `last_seen_at` bumps from 17:43:49 to 17:47:02 UTC; the lead's API list still returns 2 visible meetings, not 4 | ok |
| 10 | Pointing the CLI at a bogus API key (`ff_token_should_never_appear_in_logs_12345`) hits the real Fireflies endpoint, returns auth_failed; structured error log carries `run_id`, `page_skip`, `err` (with the upstream error message and truncated body); the literal API-key string never appears in stdout or stderr; `Bearer` header is constructed at `client.go:148` but never passed to any logger | ok |

All ten gates clear. M3.1a is accepted.

**Next fork is not M3.1b by default.** Copying Fireflies AI summaries
+ action items requires a signed `providers/fireflies/posture.md`
that passes the M3.0a CI gate. Until that posture file is signed off
outside the repo, the next product slice is M3.2 (Pulse MVP design).

## Acceptance check, 2026-05-12 (M3.2a)

Twelve-step reset-from-empty validation for the M3.2a Pulse MVP
(metadata-only path, no real email). Executed against a fresh
`db-reset → migrate → seed → serve` on 2026-05-12.

| # | Check | Result |
|---|---|---|
| 1 | Fresh `db-reset → migrate → seed → serve`; 20 migrations apply cleanly; seed lands 1 responded + 1 expired pulse on Aurora via the production write path; server `/readyz` returns 200 | ok |
| 2 | `GET /` serves the lead UI with the "Pulse" section ordered BETWEEN Meeting intelligence and Timeline (DOM positions: meetings@8947, pulse@10056, timeline@13284) | ok |
| 3 | `GET /api/contractors/{Aurora}/pulse` returns descriptive-only metrics: exactly 5 keys (`latestAverageRating`, `responseRate`, `trendSeries`, `latestFreeText`, `eventFeedback`); seeded pulse → `latestAverageRating: 4`, `responseRate: {responded:1, sent:2, windowDays:90}` | ok |
| 4 | `GET /api/contractors/{Aurora}/pulse/invitations` lists 2 invitations with statuses `[expired, responded]` — the expired pulse is present and surfaces as expired | ok |
| 5 | `POST /api/pulse/invitations` (HR_ENV=local + ConsoleMailer wired) returns 201 with `previewUrl` populated for dev / staging use | ok |
| 6 | `GET /pulse/{token}` returns HTTP 200 with the form page (`<h1>Pulse check-in</h1>`, `method="post"` form); no login required | ok |
| 7 | `POST /pulse/{token}` with a likert (=5) + a free-text body stores rating as `value_int=5` cleartext and free-text as 88-byte `value_encrypted` ciphertext; the plaintext sentinel `zzz123` is NOT visible in the raw bytea (pgcrypto round-trips correctly with `HR_COACHING_NOTE_KEY`) | ok |
| 8 | Re-POSTing the same token returns 200 with the uniform "This pulse link is no longer available" page — no oracle that the token WAS valid (Amendment 2) | ok |
| 9 | A stranger lead (no relationship to Aurora) gets `responseRate.sent=0`, `latestAverageRating=null`, empty `trendSeries` / `latestFreeText` from the metrics endpoint; empty `invitations` from the list endpoint; HTTP 404 from the create endpoint — uniform shape, no cross-contractor signal | ok |
| 10 | No forbidden metrics fields anywhere: DB schemas (`pulse_responses`, `pulse_invitations`) carry no `health`/`sentiment`/`risk`/`score`/`performance`/`ranking`/`percentile`/`benchmark` columns; metrics JSON contains none of `healthScore` / `sentimentLabel` / `riskTag` / `performanceLabel` / `rank` / `percentile` / `benchmark` / `cohortAverage` / `teamAverage` / `trendingDown`; the only UI mention is the JS doc comment explicitly forbidding them (the negating copy) | ok |
| 11 | No raw pulse token in any `http_request` or panic log line — `auth.RedactSensitivePath` scrubs `/pulse/{token}` to `/pulse/[redacted]`. The only places the raw token still appears are inside the ConsoleMailer's bracketed dev-mode email-body block (the dev delivery channel), and the InviteService's preview log line uses the `response_url_redacted` form. Production has no ConsoleMailer + no previewUrl + no body-to-stdout, so the token never appears anywhere in prod logs | ok |
| 12 | `go vet ./...` clean; `go test ./...` green across all 8 packages including the new pulse unit tests + integration tests + HTTP E2E tests + the descriptive-only metrics tripwire | ok |

All twelve gates clear. M3.2a is accepted.

**Next fork:** M3.2b (real SMTP / external email provider) stays
**blocked** until a signed `providers/<email-vendor>/posture.md`
passes the M3.0a CI gate with `M3_EMAIL_ENABLED=true`. The
ConsoleMailer is the dev / staging delivery channel and is
explicitly documented as dev-only (banner copy in
`internal/pulse/mailer.go` + production previewUrl gate).

With M3.2a accepted on disk, the next sensible product slice is
**M3.3 — Lead Review Workspace** (design only): a unified
contractor profile that combines manual coaching notes, Fireflies
meeting intelligence, and pulse responses into a single prep /
review surface. No new sensitive data class, no AI, no
contractor-facing dashboard. Three existing streams already exist;
the work is structural + UX, not pipe-building.

## Acceptance check, 2026-05-12 (M3.3)

The Lead Review Workspace ships as UI-only aggregation. The
implementation matches the locked design in
[`docs/M3.3-lead-review-workspace-design.md`](M3.3-lead-review-workspace-design.md).

**Workspace changes (UI only):**

- **Review summary strip** lands below the profile header and
  above Meeting intelligence. Five counts-only chips —
  Meetings (14d), Pulses (30d), Latest rating, Pending
  redactions, Source tombstones — all computed client-side
  from already-loaded `/api/contractors/{id}/timeline`,
  `/meetings`, `/pulse`, and `/pulse/invitations`. Identical
  styling regardless of value (no threshold bands, no rank).
  Click-to-scroll to the relevant section on the four
  actionable chips; the rating chip is a static element.
- **Composer contextual reminders panel** lands above the
  textarea. Read-only chips show the most recent meeting,
  the most recent pulse, and (optionally) a pending-redaction
  reminder when correcting a note already in pending state.
  No attach / cite / link buttons. No autofill from any chip
  into the note body. The composer's only attach affordance
  remains the existing M2.3 source modal opened from the
  per-note "+ Add source" button on the timeline.
- **Section order is now canonical:** profile header → review
  summary → meetings → pulse → timeline → composer.

**Confirmed: no schema or API changes.**

- No new migration. The migration set is still 001 → 020,
  identical to the M3.2a accepted state.
- No new endpoint. M3.3 consumes only routes that already
  exist (`/api/contractors`, `/timeline`, `/meetings`,
  `/pulse`, `/pulse/invitations`, `/api/pulse/responses/{id}`,
  the coaching-note / source / redaction-request POSTs).
- No new audit purpose. The Amendment-4 / Rule-Zero
  invariants are surfaced visually without weakening.
- No new sensitive data class. No `note_meeting_refs`, no
  generic provenance table, no citation-id column anywhere.

**Confirmed: tests + vet green.**

- `go vet ./...` clean.
- `go test ./...` green across all 8 packages, including:
  - **TestWorkspaceStructure** — six sections in the canonical
    DOM order; five review-summary chips present in the empty
    state.
  - **TestMeetingsSection_StaysMetadataOnly** — the meetings
    section's served markup carries the "Fireflies metadata"
    pill copy and no forbidden AI / transcript-body
    substrings (M3.1a negating copy is stripped before scan).
  - **TestPulseSection_NoForbiddenKeys** — `/index.html` +
    `/app.js` carry no `healthScore` / `sentimentLabel` /
    `riskTag` / `performanceLabel` / `rank` / `percentile` /
    `benchmark` / `cohortAverage` / `teamAverage` /
    `trendingDown` tokens (the Amendment-4 doc-comment block
    is the single allowed exception, stripped before scan).
  - **TestComposer_NoCitationControls** — the composer
    section contains no id / name / button label matching
    `cite-pulse`, `cite-note`, `attach-pulse`, `link-meeting`,
    `pulse-response-id`, etc. Existing M1 correction
    affordance and the new M3.3 read-only context panel are
    asserted present.
- The four tripwires are static-file-anchored, so the
  workspace SHAPE is pinned against future refactors.

**Blocked next forks (unchanged from M3.2a acceptance):**

- **M3.1b — Fireflies summaries + action items.** Blocked
  on a signed `providers/fireflies/posture.md` that passes
  the M3.0a CI gate with `M3_AI_ENABLED=true`. M3.3 does
  not move this gate.
- **M3.2b — real email provider.** Blocked on a signed
  `providers/<email-vendor>/posture.md` that passes the
  M3.0a CI gate with `M3_EMAIL_ENABLED=true`. ConsoleMailer
  remains the dev / staging delivery channel and is
  explicitly documented dev-only.

M3.3 is accepted.

The product is now in a coherent place:

  manual notes (M1)
    + source attachments (M2.3)
    + Fireflies meeting metadata (M3.1a)
    + pulse contractor feedback (M3.2a)
    + Lead Review Workspace (M3.3)

— without pretending AI summaries are official HR records.
The Rule Zero principle holds end-to-end: every record in
the system is human-authored or contractor-submitted, and
the surfaces that aggregate them keep that separation
visible.

## Acceptance check, 2026-05-12 (M3.4.1 Stages 1–4)

The M3.4.1 meeting detail page ships in full. The four-stage
plan in
[`docs/M3.4.1-meeting-detail-page-design.md`](M3.4.1-meeting-detail-page-design.md)
§9 maps to the landed surfaces:

| Stage | Surface | Status |
|---|---|---|
| 1 (metadata) | `GET /api/contractors/{cid}/meetings/{mid}` + frontend route | shipped (M3.4.1 Stage 1, 2026-05) |
| 2 (Fireflies summary) | `GET /api/contractors/{cid}/meetings/{mid}/summary` | shipped (M3.4.1 Stage 2, 2026-05) |
| 3 (Transcript) | `GET /api/contractors/{cid}/meetings/{mid}/transcript` | shipped (M3.4.1 Stage 3, 2026-05) |
| 4 (Lead prep) | `POST` + `GET /api/contractors/{cid}/meetings/{mid}/lead-prep` | shipped (M3.4.1 Stage 4, 2026-05-12) |

**Posture state (Template C, owner/operator risk-accepted):**

- `providers/fireflies/posture.md` — signed off 2026-05;
  Fireflies-native surfaces (transcript + summary) authorised
  to ship in single-posture mode AND in the multi-posture
  combo below.
- `providers/moonshot/posture.md` — signed off 2026-05-12;
  Template C (mirrors Fireflies posture shape). Model id
  `kimi-k2.5` pinned; same posture file referenced by the
  runtime gate's `M3_POSTURE_LLM_MODEL_ID` env var.
- M3.0a multi-posture CI gate runs green with
  `M3_REQUIRED_POSTURES=fireflies,llm`.

**Stage 4 additions (this slice; full design in `M3.4-call-review-design.md` v1.2 + `M3.4.1-meeting-detail-page-design.md` §5d):**

- **New record class:** `meeting_call_reviews` (migration 025).
  pgcrypto-encrypted body, 7-day calendar TTL via
  `expires_at`, status orthogonal to expiry (read path
  filters expired rows; no sweeper). Redaction triple
  (`redacted_at`, `redacted_by`, `redacted_reason`) is
  forward-compat for the deferred policy_owner UI; no v1 UI
  emits redactions.
- **New record_type enum value:** `meeting_call_review`
  (migration 024).
- **New purposes:** `call_review_generate` (lead-triggered
  generate; INSERT-only), `call_review_view` (audited read
  via `audit.ReadRecord`; mirrors the `pulse_view_content`
  shape).
- **New endpoints:**
  - `POST /api/contractors/{cid}/meetings/{mid}/lead-prep` —
    lead-triggered generation. Four-gate stack: BOTH postures
    (Fireflies + LLM) configured, BOTH clients wired, route
    `cid==subject_person_id` assertion (§6a), service-level
    RLS + availability + validation. Refusal → uniform 404;
    validation/LLM failure → 422 (transient retryable shape).
  - `GET /api/contractors/{cid}/meetings/{mid}/lead-prep` —
    reads the latest non-expired non-redacted review for
    `(lead, meeting)`. Same four-gate stack; tombstones
    visible (M3.6 parallel) so prior reviews remain readable
    on a tombstoned meeting.
- **New LLM transport package:** `internal/llm` with a
  Moonshot/Kimi OpenAI-compatible client + sentinel error
  model (`ErrAuth`, `ErrRateLimit`, `ErrTimeout`,
  `ErrEmptyResponse`) + a `FakeClient` for tests. Single
  method interface (`ChatComplete`); the lead-prep service
  is the only consumer in v1.
- **New service:** `meetings.GenerateLeadPrep` +
  `meetings.ReadLatestLeadPrep`. Six locked labels
  (`LeadPrepLockedLabels`), seven banned tokens
  (`LeadPrepBannedTokens`), 200-char quote cap, "no
  evidence, no item" rule. Validator rejects the ENTIRE
  model response on any banned-vocab match — no per-item
  repair path.
- **New UI panel:** "Lead prep" section on the meeting detail
  page. Lead-triggered "Generate lead prep" button (no
  auto-generate); silent GET on panel reveal surfaces an
  existing non-expired review without re-calling the LLM.
  Per-item "Use in note" delegates to the existing
  `stageTranscriptText` so the staging contract (200-char
  cap + locked nudge "Review and rewrite in your own words
  before saving") is single-implementation across all three
  Stage 2/3/4 surfaces.

**Required env (production deploys; .env.example fully documents):**

- `M3_AI_ENABLED=true`
- `M3_REQUIRED_POSTURES=fireflies,llm`
- `M3_POSTURE_FIREFLIES_PATH` + `M3_POSTURE_FIREFLIES_MODEL_ID`
- `M3_POSTURE_LLM_PATH=providers/moonshot/posture.md`
- `M3_POSTURE_LLM_MODEL_ID=kimi-k2.5`
- `HR_FIREFLIES_API_KEY=<key>`
- `KIMI_API_KEY=<key>`, `KIMI_API_BASE=https://api.moonshot.ai/v1`,
  `KIMI_MODEL=kimi-k2.5`, `KIMI_TIMEOUT_S=40`

Missing any of the above → the lead-prep panel refuses with
uniform 404; the rest of the page (metadata + transcript +
summary, when those gates pass) continues to render.

**Tests + vet green (full `go test -p 1 ./...` + `go vet ./...` clean):**

- Validator: 12 sub-tests in `internal/meetings/lead_prep_test.go`
  cover the strict JSON contract, no-evidence-no-item rule,
  per-banned-token whole-word case-insensitive scan,
  exact-200 quote-cap boundary, empty-categories-accepted,
  and the locked-labels constant.
- Service: 7 DB tests cover the happy path (encrypted body
  round-trips through `pgp_sym_decrypt`), cross-lead deny,
  tombstoned-meeting refusal, banned-vocab response
  rejection (with `create_failed` audit row), no-evidence
  rejection, TTL-filter on read, and the prompt-shape
  integration with the LLM client.
- API: 8 tripwires in `internal/api/meetings_test.go` cover
  each refusal class (no postures / only-fireflies /
  only-llm / no-clients / route-cid-mismatch / unauthenticated)
  + a static-file tripwire asserting `LEAD_PREP_LOCKED_LABELS`
  in `app.js` is exactly the six service-layer labels in
  order + a static-file scan for banned vocabulary in the
  rendered lead-prep section.
- Workspace-wide banned-vocab + Stage 2 forbidden-label
  scans extended with the new negating-copy strips; the
  `personnel_schema_test` updated for the new record_type
  value + 2 new purposes.

**Acceptance criteria (M3.4.1 §11 + §9 per stage):**

- §3 hard constraints (1–10) ↔ implementation:
  - 1, 2 (verified-email match; ambiguous/unmatched
    invisible) — covered by M3.1a + the `mapping_status='matched'`
    predicate in both the INSERT and SELECT policies.
  - 1 route-corollary — covered by the §6a route assertion
    in both the GET and POST handlers; tripwire
    `TestMeetings_LeadPrep_RouteAssertionEnforced`.
  - 3, 4, 5 (posture gates) — covered by the dual-posture
    runtime gate in `gateStatus()`; tripwires
    `TestMeetings_LeadPrep_RefusedWithOnly{Fireflies,LLM}Posture`.
  - 6 (no auto-coaching-note write) — covered structurally;
    the lead-prep service writes ONLY `meeting_call_reviews`
    and an `audit.write_attempts` row. The "Use in note"
    button stages text in sessionStorage; nothing writes
    `timeline_entries` from this path.
  - 7 ("Use in note" stages only) — covered by reusing
    `stageTranscriptText` (the lead presses Save in the
    composer to actually write).
  - 8 (header label) — covered by the
    `AI-drafted · 7-day window` pill on the panel header +
    the existing footer copy.
  - 9 (no scoring / risk / ranking / sentiment) — covered
    at four layers (validator + Go struct + JS constant +
    static-file tripwire).
  - 10 (no default transcript persistence) — covered
    structurally; the transcript is fetched live during
    each generate call, used in-memory to build the LLM
    prompt, then discarded. The persisted body is the
    structured review, NOT the transcript text.
- §5d.i locked label list — pinned at four layers (see
  edge-case bullet in the access-control matrix).
- §5d.ii banned vocabulary — pinned at four layers.
- §5d.iii evidence discipline — covered by the validator's
  `ParseAndValidateLeadPrep` (rejects items with empty
  evidence).
- §10 four-stage gate matrix — implementation matches:
  Stages 1–3 need Fireflies only; Stage 4 needs both.
- §11 per-stage build authorisation — Stages 1–3 shipped
  earlier; Stage 4's build authorisation was issued in this
  slice's commit 1 (`providers/moonshot/posture.md` signed
  Template C; M3.0a multi-posture CI gate green).

**Open follow-ups (specific to Stage 4; queued, not blocking):**

1. **Single-flight on the generate POST.** A lead who
   double-clicks gets two rows. Both audit. The read path
   returns the latest. Adding a single-flight server-side
   guard is on the M3.4.6 list if the audit-noise turns
   out to matter in practice.
2. **Policy-owner redaction UI for `meeting_call_reviews`.**
   The redaction triple columns are present and the RLS
   policy slot exists; the policy-owner-side flow is
   deferred. M1-status §"Governance & policy" #4 captures
   this as a tracked deferral.
3. **No sweeper for the 7-day TTL.** The read-path filter
   is the sole expiry surface. Future M3.4.6 may add a
   sweeper for ops + storage hygiene.
4. **Posture-revoked-mid-session behaviour.** The deploy
   restarts on posture file changes; mid-session revocation
   is out of scope per design §5e. If a runtime revocation
   path lands later (cron checking posture freshness, etc.),
   the lead-prep generate path needs to inherit the same
   fail-closed shape.

M3.4.1 (all four stages) is accepted.

The product now includes the locked decisions from
[`M3.4-call-review-design.md`](M3.4-call-review-design.md)
v1.2 — TTL=7 days, lead-triggered generation only, model
visibility shown, ≤200-char quote cap, six locked labels,
seven banned tokens. Coupled with the Stage 1–3 surfaces, a
lead can now click a Fireflies meeting card → land on the
detail page → load the Fireflies-native transcript + summary
→ generate an LLM-drafted lead prep → stage spans into the
composer → press Save (the human-authored coaching note path
from M1) — all in a coherent dashboard surface where no
record is mistaken for an HR-of-record by construction.

## Acceptance check, 2026-05-13 (M4.3 commits A–G)

The Clients / Events / Offers / Ledger slice ships end to
end. The seven-stage staging from the M4.3 design's A13
binding maps to the landed surface:

| Commit | Slice | Status |
|---|---|---|
| A | Design doc + `M4_CLIENTS_ENABLED` feature flag plumbing | shipped (2026-05-12) |
| B | Migration 026 schema, enums, RLS policies, GRANT shape, SECURITY DEFINER visibility helpers | shipped (2026-05-12) |
| C | Lead Clients tab — service package + 7 HTTP handlers + UI (list / detail / event detail / inline forms) | shipped + smoke-accepted (2026-05-13) |
| D | Offer send/freeze semantics — POST `/api/events/{id}/offers/{id}/send`, 409 `OFFER_FROZEN` for double-send, A4 snapshot immutability backstop via DB trigger | shipped + smoke-accepted (2026-05-13) |
| E | Assignment write + contractor Clients tab (read-only) — A8 contractor commercial-read audit row pair under `record_type='client_event'`, A10 contact email never on the wire | shipped + smoke-accepted (2026-05-13) |
| F | Ledger append + invoice helper — `POST /api/events/{id}/ledger`, server-side `computeInvoiceHelper`, A7 append-only at the GRANT layer | shipped + smoke-accepted (2026-05-13) |
| G | Acceptance: access-control matrix + this status entry + design-doc status flip + flag default-on (`M4_CLIENTS_ENABLED=false` is now the explicit kill switch) | shipped (2026-05-13) |

**Migrations landed:**

- `026_clients_events_ledger.sql` — six tables
  (`client_orgs`, `client_contacts`, `events`, `offers`,
  `event_assignments`, `event_ledger`), four enums
  (`plan_type`, `offer_status`, `event_status`,
  `ledger_field`), three purposes (`client_view`,
  `client_write`, `ledger_append`), full RLS with
  SECURITY DEFINER helpers
  (`m4_event_visible_to_contractor`,
  `m4_client_org_visible_to_contractor`) to break the
  cross-table policy cycle that would otherwise produce
  42P17. A7 INSERT-only grant on `event_ledger` for the
  app role; A4 snapshot-immutability trigger on `offers`.
- `027_clients_lead_update.sql` — fills the lead-side
  UPDATE policy on `client_orgs` + `client_contacts` that
  the C `AddContact` is_primary-toggle needs.
- `028_record_type_client_event.sql` — adds the
  `client_event` value to the `record_type` enum for the
  A8 audit-row contract.

**APSM smoke fixture (A12 binding):**

- Client: APSM
- Primary contact: Tyson · Director of Sales / Co-owner
- Event: APSM 2025 Offsite (timing: "Targeting first or
  second week of November 2025", status: planning)
- Offer (sent): Concierge Plus, 26 × $60 = **$1,560**
- Assignment: Madison Crane (contractor under the same lead)
- Ledger entry: estimated_headcount, 26 → 30, reason
  "Final attendee count increased after client update"
- Post-ledger invoice helper:
  - original total **$1,560.00** (frozen offer snapshot)
  - current projected total **$1,800.00** (server-computed)
  - signed delta **+$240.00**
  - current headcount source: **ledger**

Both the lead's `/dashboard/clients/{id}/events/{id}` and
Madison's `/dashboard/client-events/{id}` render the same
numbers off the same fixture — same server, same
projection, same wire shape (with the lead surface adding
the ledger append form + assignment controls that the
contractor surface does not have).

**A-binding compliance (live):**

| A | Surface |
|---|---|
| A1 | Kill switch (post-G): `M4_CLIENTS_ENABLED=false` returns uniform 404 on every M4.3 route. Default-on otherwise. |
| A2 | Contractor sees plan + hc + rate + original total + projected total + signed delta + current headcount source + full ledger. |
| A3 | Drafts + cancelled events structurally invisible to contractors via `m4_event_visible_to_contractor`. |
| A4 | Service-level 409 OFFER_FROZEN + DB trigger backstop on every snapshot-field mutation post-send. |
| A5 | Integer cents end to end; overflow guarded service-side. |
| A6 | `computeInvoiceHelper` is the sole source of truth for projected total. |
| A7 | `GRANT INSERT` only on `event_ledger` for the app role; no UPDATE/DELETE policy anywhere. |
| A8 | One auth + one delivery audit row per contractor `GET /api/me/client-events/{id}` fetch. |
| A9 | Every deny class collapses to `{"code":"not_found","message":"Resource not found or access denied."}`; OFFER_FROZEN cannot leak across leads. |
| A10 | Contact email + phone absent from the contractor wire shape regardless of `contractor_visible`. |
| A11 | Two literal Concierge plan-helper strings pinned by static-files tripwire. |
| A12 | APSM fixture seeds + tests both reference it; smoke runs against the canonical fixture. |
| A13 | Seven-commit staging shipped, every commit smoke-accepted before the next started. |

**Open follow-ups (specific to M4.3; queued, not blocking,
all captured in [`docs/M4.3-followups.md`](M4.3-followups.md)):**

1. Compose-form preview doesn't initialize from the
   pre-filled rate field; the user must touch the rate
   input once before the preview updates. C-smoke
   observation.
2. Flag-off list-route copy reads "This client is not
   available." (singular) on the list page instead of a
   list-level "Clients are not available." string.
   C-smoke observation.
3. Send button uses `btn btn--primary` class names that
   don't exist in the dashboard's CSS; renders with
   default browser chrome. D-smoke observation.
4. `sentAt` is on the wire but not rendered on the offer
   card after send. D-smoke observation.
5. No `audit.write_attempts` row on the lead-side `send`
   action (or any C-create surface). A8 does not require
   it; if SOC-2 evidence later demands it, do C + D
   together as one audit-shape pass.
6. The dev-actor switch modal's UUID input listener
   misses programmatic `value` sets — affects test
   automation only, real users typing into the field
   work fine. E-smoke observation.
7. Contractors landing on `/dashboard` root see the
   lead-shell placeholder "Select a contractor to view
   their coaching record." E-smoke observation; outside
   M4.3 chrome scope but newly user-visible since the
   contractor sidebar link routes contractors through the
   dashboard root.

M4.3 (all seven commits A–G) is accepted.

With this slice the dashboard now covers the full
operational arc the lead's role spans: identifying who they
steward (M1 / M2.5 / M3 surfaces), preparing for + recording
the conversations that constitute coaching (M2.3 sources +
M3.1a meetings + M3.2a pulses + M3.4.1 lead-prep + M3.3
review surface), and — with M4.3 — the commercial side of
the client engagements those people are actually delivering
on. Contractors finally have invoice clarity (A2): a
read-only view of the original agreement, the current
projected total, and the immutable trail of changes between
them. The product makes the same commitment to leads (no
silent reinterpretation of recorded changes) and contractors
(no edit, no surprise charge) at the same time.

Out of scope for M4.3 (forward by design, not by accident):
payments, invoice PDFs, e-signature, client portal,
QuickBooks integration, contractor edit of commercial terms.
Each of those is its own design slice and would have its own
A-binding contract.

## Acceptance check, 2026-05-13 (M4.2 slices A–F)

The M4.2 individual-bio slice ships end to end. The six-stage
staging plan from the design doc's §A13 binding maps to the
landed surface:

| Slice | Surface | Commit |
|---|---|---|
| A | Design doc + 13 amendments (`docs/M4.2-individual-bio-pages-design.md`) | `70231fd` |
| B | Migration 029 + history-trigger + RLS + grants | `581ac9c` |
| C | `internal/profiles/` service + 3 HTTP routes + audited wrapper + migration 030 SELECT-policy fill-up | `0307a62` |
| D | Contractor dashboard root + My Profile editor + generated-avatar fallback | `3a3ac96` |
| E | Lead read-only bio view + "View bio →" link from the M3 coaching profile header | `c82cae7` |
| F | This commit — status flip, access-control matrix rows, this acceptance section, final tripwire pass |

### Why M4.2 shipped before M4.1

The design doc originally placed M4.1 (Team / Pod pages) ahead
of M4.2 in the v1.0 mock. We inverted the order during
implementation because: (a) the contractor `/dashboard` root
fix was the highest-impact UX defect on the contractor side
(the M4.3 E-smoke follow-up #7), and M4.2 D delivers that as
a side effect; (b) the M4.1 team roster wants real profile
data — display name + position + avatar — and shipping the
profile substrate first means M4.1 can render its cards from
the real M4.2 wire shape instead of a stub. The cost was
landing the "Team page coming next." placeholder card in
slice D; the benefit is M4.1's roster gets a real backing
store the day it lands.

### Landed surfaces

- **Contractor My Profile editor** at `/dashboard/profile`.
  Subject-authored upsert of `person_profiles` with the A9
  field set: profile_photo_url, hometown, current_location,
  timezone, position_title, hire_date, about_me, phone,
  phone_visible_to_lead.
- **Contractor dashboard root** at `/dashboard` (when actor
  role is contractor). Three cards: My Profile, My Clients
  (only when `/api/me/client-events` returns ≥1), Team
  placeholder.
- **Lead read-only bio view** at
  `/dashboard/contractors/{contractorId}/profile`. Renders
  only fields the wire response carries; phone shows iff
  the subject opted in.
- **"View bio →" link** in the M3 contractor coaching
  profile header.
- **Phone privacy**: contractor-editable `phone_visible_to_lead`
  bool gates lead visibility; lead-side wire drops the
  field entirely when false; the boolean itself is never
  surfaced to a lead.
- **Audit row pair on lead reads** under
  `purpose='bio_view'`, `record_type='person_profile'`.
- **Generated-avatar fallback** when `profile_photo_url`
  is empty: first initial over a deterministic
  name-hashed gradient. No external asset; same name →
  same avatar.

### Privacy + audit grid

| Surface | Phone on wire | Audit |
|---|---|---|
| `GET /api/me/profile` (self) | always included | 0 rows |
| `GET /api/people/{id}/profile`, actor == subject | always included; `editable=true` | 0 rows (self-read short-circuit) |
| `GET /api/people/{id}/profile`, lead with stewardship, `phone_visible_to_lead=true` | included | 1 auth + 1 delivery |
| Same, `phone_visible_to_lead=false` | field ABSENT from response (no `"phone":"…"` substring; no `"phoneVisibleToLead"` either) | 1 auth + 1 delivery |
| Same, stranger lead | 404 uniform | 1 auth (`deny_no_grant`) + 0 delivery |
| `PATCH /api/me/profile`, contractor self | n/a (write) | 0 rows (v1; SOC-2 evidence later may flip this) |
| `PATCH /api/me/profile`, anyone else writing your row | structurally impossible — no API route for cross-actor writes; RLS blocks at the row level | n/a |
| Direct SQL INSERT/UPDATE/DELETE on `person_profile_history` via app role | `permission denied for table person_profile_history` (GRANT-layer enforcement; the trigger is the sole writer) | n/a |

### Migration inventory

- **029_person_profiles.sql** — `person_profiles` table, A9
  columns + repo-conventional redaction triple + length
  CHECKs + HTTPS-shape photo URL CHECK; `person_profile_history`
  mirror; SECURITY DEFINER trigger; RLS for subject + lead
  (current OR past stewardship via the same boundary the M3
  contractor profile uses); GRANT shape gives the app role
  SELECT/INSERT/UPDATE on profiles and SELECT-only on
  history. Adds `bio_view` + `bio_write` to the `purposes`
  table and `person_profile` to the `record_type` enum.
- **030_person_profiles_self_select_broader_purpose.sql** —
  Slice-C fill-up: broadens the self-SELECT RLS predicate
  from `purpose = 'bio_view'` to
  `purpose IN ('bio_view', 'bio_write')` so the service's
  upsert can load the row back in one tx without
  re-binding the purpose mid-transaction. Same pattern as
  M4.3's offers_lead_select policy which accepts three
  purposes.

### A-binding compliance grid (live)

| A | Surface |
|---|---|
| A1 | Status flipped to IMPLEMENTED THROUGH E in §F. |
| A2 | Migration 029 (table + RLS + trigger); 030 (SELECT-policy fill-up). |
| A3 | Photo URL allowlist is service-side; DB CHECK accepts empty / NULL / `https://%`. Empty MUST NOT block save — tested. Generated-avatar fallback fires on empty. |
| A4 | `phone_visible_to_lead` BOOLEAN NOT NULL DEFAULT FALSE; LeadProjection drops Phone + the flag itself; HTTP test pins the raw-body anti-leak. |
| A5 | Lead reads emit 1 auth + 1 delivery row per fetch under `record_type='person_profile'`; self-reads emit zero. |
| A6 | `person_profile_history` ENABLE-without-FORCE; trigger is the sole writer; app role SELECT-only at GRANT layer. Direct app-role writes return permission denied; tested. |
| A7 | n/a (no v1 admin / policy-owner UI). |
| A8 | Lead access bounded by relationships table; `ended_at` unfiltered so past-stewardship reads work; cross-stewardship → uniform 404. |
| A9 | v1 column set landed exactly as specified. No DISC / compensation / performance / manager-editable fields anywhere — static-files tripwire pins absence. |
| A10 | `GET /api/me/profile` + `PATCH /api/me/profile` + `GET /api/people/{personId}/profile` all live. No teammate browsing yet (M4.1 owns it). |
| A11 | Contractor editor at `/dashboard/profile`; contractor dashboard root cards; lead read-only bio view; "View bio →" link from coaching header. All shipped. |
| A12 | Test battery: 14 service tests + 9 API tests + 13 schema sub-tests + 2 static-file tripwires. All green. |
| A13 | Six-slice staging shipped. |

### Open follow-ups (specific to M4.2; queued, not blocking)

1. **Photo upload pipeline.** v1 accepts only an HTTPS URL on
   a small host allowlist. A managed-asset path with
   signed-URL writes would replace the URL-paste field
   entirely and is its own design slice. Until that lands,
   the allowlist is the boundary; expand the list by amending
   `photoURLAllowedHosts` in `internal/profiles/photo_url.go`.
2. **Teammate visibility.** v1 doesn't surface other people's
   profiles via a browse path — leads can only reach
   contractor profiles they steward (current or past). The
   M4.1 Team / Pod surface will route to the existing
   `/dashboard/contractors/{id}/profile` URL once it ships;
   no additional auth surface needed.
3. **Profile history admin / policy-owner UI.** The
   `person_profile_history` table + trigger + SELECT policy
   are in place; no read UI surfaces it yet. When the admin
   surface lands, flip the SELECT policy's purpose check on,
   no migration needed.
4. **Stricter timezone validation.** v1 accepts free-form
   text for `timezone`. A future tightening pass could
   enforce IANA names (`Europe/Berlin`-shape) at the
   service layer; the column type stays unchanged.
5. **Self-write audit row.** A5 v1 explicitly skips per-save
   audit rows. If SOC-2 evidence wants them, the
   `audit.write_attempts` pattern from `meetings.CreateSource`
   is the precedent. Flip in one place; no migration needed.

M4.2 (all six slices A–F) is accepted.

With this slice the dashboard's "who is this person" surface
is end-to-end: contractors author their own bio, leads see it
read-only from the coaching profile header, the appropriate
fields show or hide based on the subject's own privacy
choices, and every cross-actor read is recorded for SOC-2
evidence. The M4.3 follow-up #7 contractor-root regression is
fixed structurally — contractors landing on `/dashboard` see
their own three-card surface instead of the lead-shell
placeholder. M4.1's Team / Pod roster can now ship against
real profile data instead of stubs.

Out of scope (forward by design, not by accident): photo
upload pipeline, teammate browse path, profile history
admin UI, DISC / personality assessments, compensation /
performance / risk fields, manager-authored bios. Each is
its own design slice with its own A-binding contract.

## Acceptance check, 2026-05-13 (M4.1 slices A–F)

The M4.1 team / pod slice ships end to end. The six-stage
staging plan from `docs/M4.1-team-pod-page-design.md` §12
maps to the landed surface:

| Slice | Surface | Commit |
|---|---|---|
| A | Design doc + §0 amendments (`docs/M4.1-team-pod-page-design.md`) | `e87050b` |
| B | Migration 031 — `team_name` column on `person_profiles`; `team_kudos_posts` table + tombstone-only trigger + RLS + GRANTs; `team` + `team_kudos_post` `record_type` enum values; `team_view` + `team_kudos_write` `purposes` rows. Schema only; no service. | `a5bbc38` |
| C | `internal/team/` service (derived-membership roster, audited reads) + `GET /api/team` + `GET /api/teams/{teamId}` + lead sidebar Team link + contractor root Team card + `/dashboard/team` renderer + migration 032 (broaden `person_profiles` SELECT to accept `team_view`). | `790e2a4` |
| D | `internal/team/kudos.go` (List / Create / Tombstone with author + lead moderation) + `GET / POST / DELETE /api/teams/{teamId}/kudos[/{postId}]` (no PATCH per A2) + composer / thread / Remove UI. | `bd603ee` |
| E | `internal/team/pulse.go` (latest team average + response rate + 8-week trend + lead-only per-teammate filter; cohort floor of 5 with delta suppression) + `GET /api/teams/{teamId}/pulse[?memberId=...]` + live pulse panel UI + migration 033 (broaden `pulse_invitations` + `pulse_responses` SELECT to accept `team_view`). | `6fa0fae` |
| F | This commit — status flip, access-control matrix rows, this acceptance section, final tripwire pass. |

### Why M4.1 shipped after M4.2 (and the M4.3 pre-cursor)

The design order in the v0 mock placed M4.1 ahead of M4.2; we
inverted the order during M4.x staging to (a) deliver the
contractor `/dashboard` root fix (M4.3 follow-up #7 regression)
via M4.2 D, and (b) give the M4.1 roster real profile fields to
project against. M4.1 slice C's roster card surfaces
`position_title`, `current_location`, `hometown`, `hire_date`,
and `profile_photo_url` — every one of those columns is the
M4.2-owned `person_profiles` table. Shipping the substrate
first means slice C never had to render a stub.

### Landed surfaces

- **Lead Team tab** at `/dashboard/team` (sidebar nav link
  appears for lead actors alongside the M4.3 Clients link).
  Header (team name + "Lead: X · N members" line + "Edit
  team name" → M4.2 profile editor), roster grid (lead pinned,
  contractors alphabetised), live pulse panel, live kudos
  thread.
- **Contractor Team card** on the M4.2 `/dashboard` root
  + Team tab at the same `/dashboard/team` route. Shows the
  contractor's team (their currently-active lead's team).
  Same shape as the lead view, with two differences:
  - The "Edit team name" link is hidden (only the lead can
    rename their team via the M4.2 PATCH).
  - The pulse filter dropdown is hidden (`perMemberAvailable
    =false`; §5.4 binding — per-teammate pulse data is
    lead-only in v1).
- **Roster cards** link to the M4.2 bio surface
  (`/dashboard/contractors/{id}/profile`). Each card carries
  `displayName`, `positionTitle`, `currentLocation`, the
  generated-avatar fallback from M4.2 D when no photo is
  set, and `tenureDays` derived from `hire_date`. **Phone is
  NEVER on the team roster wire**, regardless of the
  subject's M4.2 `phone_visible_to_lead` opt-in.
- **Kudos thread**: composer (textarea, mention `<select>`
  populated from current roster, Post button) + newest-first
  thread + paged "Load more". Author + lead see "Remove"
  on tombstonable posts; non-author / non-lead members see
  no Remove. Tombstoned rows stay in the thread; the body
  slot renders "[removed by author]" or "[removed by lead]"
  from the wire's `redactedReason`. No edit pencil. No
  anonymous toggle. No reactions.
- **Pulse panel** (descriptive metrics only): latest team
  average tile (one decimal, "—" when below cohort floor),
  response-rate tile (responded / (responded + expired)
  fraction + percent), 8-week trend strip (suppressed bars
  grey for sub-floor weeks). §5.5 empty states ("Team pulse
  needs at least one teammate to compute.", "No team pulse
  data yet…"). Lead-only filter: "All team" + each active
  teammate (alphabetical). Contractor view: no filter at
  all. Free-text pulse bodies are NEVER on this surface;
  the team-page reads value_int only.
- **Audit shape** (A3 binding): one `team_view` auth +
  delivery pair per network fetch. `/api/team` →  one pair;
  `/api/teams/{teamId}/kudos` → one pair per page; `/api/
  teams/{teamId}/pulse` → one pair per filter change.
  `team_kudos_write` writes: one `audit.write_attempts` row
  per POST (`outcome=created`) and per DELETE
  (`outcome=redacted`). Denied explicit reads: one auth
  row with `decision=deny_no_grant`, NO delivery row.

### Privacy + audit grid

| Surface | Audit | Notes |
|---|---|---|
| `GET /api/team` (self-scoped, any role) | 1 auth + 1 delivery under `team_view`, `record_type='team'`, `record_id=teamId` (or `actor.id` on the `noActiveTeam` shape) | NEVER 404s on missing team; contractor without a lead gets `noActiveTeam=true` shape. |
| `GET /api/teams/{teamId}` (explicit) | same shape | Cross-team / past-team / unknown id → uniform 404 + auth deny row (no delivery). |
| `GET /api/teams/{teamId}/kudos` | 1 auth + 1 delivery under `team_view` PER PAGE | Tombstoned rows present with `body=""`, `redactedAt`, `redactedReason`. `canTombstone` is per-actor per-row. |
| `POST /api/teams/{teamId}/kudos` | 1 `write_attempts` row, `purpose='team_kudos_write'`, `outcome='created'` | Body-supplied `authorId` ignored; server always uses actor. |
| `DELETE /api/teams/{teamId}/kudos/{postId}` | 1 `write_attempts` row, `outcome='redacted'` | Author OR lead allowed; sibling contractor → 403; cross-team → 404. SQL DELETE forbidden at GRANT layer. |
| `GET /api/teams/{teamId}/pulse[?memberId=...]` | 1 auth + 1 delivery under `team_view` PER FETCH | Contractor + `memberId=*` → 404. Free-text NEVER on wire; NO `pulse_view_content` audit row from this path. |
| `PATCH /api/me/profile` with `team_name` | 0 audit rows (M4.2 `bio_write` self-write; A5 v1 binding) | The ONLY writer of `team_name`. M4.1 has no team-rename route. |
| Direct SQL `DELETE FROM team_kudos_posts` via app role | `permission denied` (GRANT-layer `REVOKE DELETE`) | Two-layer defense: RLS has no DELETE policy either. |
| Direct SQL UPDATE on body / mention / created_at / team_id / author_id / `edited_at=non-null` | `check_violation` from `team_kudos_tombstone_only_trigger` | A2 binding — five immutable columns + the edited_at forward-compat pin. |

### Migration inventory

- **031_team_kudos.sql** — slice-B core schema. Adds the
  `team_name` column on `person_profiles` (NULLable, 80-char
  CHECK), the `team_kudos_posts` table (1..1200-char body
  CHECK, redaction-completeness CHECK, three indexes incl.
  partial on the optional mention column), the
  `team_kudos_tombstone_only` BEFORE-UPDATE trigger
  (rejects mutations to body / mention / team_id /
  author_id / created_at; pins `edited_at IS NULL` on every
  UPDATE per A2 forward-compat), RLS policies (SELECT
  accepting `team_view OR team_kudos_write` for the
  SELECT-visibility-during-UPDATE workaround; INSERT under
  `team_kudos_write` with `author_id=actor`; UPDATE
  tombstone-only by author or lead), GRANTs (`SELECT,
  INSERT, UPDATE` to app role + `REVOKE DELETE`;
  migration-role has full CRUD for test fixtures), and
  the `team` + `team_kudos_post` `record_type` + the
  `team_view` + `team_kudos_write` purposes.
- **032_person_profiles_team_view_purpose.sql** — slice-C
  fill-up. The roster card needs profile fields (position,
  location, hometown, hire_date, photo URL, team_name)
  under the team-page audit pair. Migration 029's SELECT
  policies were gated to `bio_view` only; 032 drops +
  recreates `person_profiles_self_select` and
  `person_profiles_lead_select` to also accept `team_view`,
  and adds a new `person_profiles_teammate_select` policy so
  contractors can read their lead's and sibling-contractors'
  rows under `team_view`. Same purpose-only broadening
  pattern as migration 030. The active-relationships row-set
  boundary is unchanged.
- **033_pulse_team_view_purpose.sql** — slice-E fill-up.
  The team-pulse aggregate reads invitations + likert
  responses under `team_view`; migration 020's SELECT
  policies were gated to `pulse_view | pulse_send |
  pulse_view_content`. Migration 033 adds
  `pulse_invitations_team_view` and `pulse_responses_team_view`
  policies that gate on team membership (lead-of OR active
  contractor of the team). Free-text bodies remain behind
  `pulse_view_content` — the team-page reads only
  `value_int`. The migration also adds `migration_insert`
  policies on both tables so slice-E tests can seed
  responded + expired rows directly.

### A-binding compliance grid (live)

| A | Surface |
|---|---|
| A1 | `teamId == lead.person_id` on the wire (v1 convenience); product copy never implies the team object IS the lead's person row. Future v2 with explicit `teams` table only flips `team_kudos_posts.team_id`'s FK target. |
| A2 | NO `PATCH /api/teams/.../kudos/.../` route exists. Static tripwire `TestKudos_StaticTripwire_NoPATCHRoute` scans `server.go` + `team.go` + `app.js`. `team_kudos_posts.edited_at` stays NULL — `TestKudos_EditedAtNeverSet` pins `COUNT(*) WHERE edited_at IS NOT NULL = 0` after every v1 write. BEFORE-UPDATE trigger raises on any attempt. |
| A3 | One `team_view` auth + delivery pair per fetch — verified by `TestTeam_AuditRowPair` (re-fetches add new pairs), `TestKudos_AuditRowCounts` (GET/POST/DELETE all hit their own row counts), `TestPulse_AuditPair` (one pair per pulse fetch), `TestPulse_NoFreeTextAuditPurpose` (zero `pulse_view_content` rows from team-pulse). No `team_pulse` purpose anywhere — tripwire `TestPulse_StaticTripwire_NoNewAuditPurpose` scans `internal/team/` + `internal/api/team.go`. |
| §0 constraint 1–5 (no ranking / leaderboard / sentiment / risk / score) | Static tripwire `TestTeam_StaticTripwire_ForbiddenVocab` scans the team-related HTML + JS section. `TestPulse_StaticTripwire_NoBannedVocabInPulseSection` scans the pulse subsection separately. |
| §0 constraint 6 (no anonymous kudos) | `team_kudos_posts.author_id` is `NOT NULL`. Server always sets `author_id=actor`; body-supplied author ignored. Tripwire `TestKudos_StaticTripwire_NoAnonymous` scans the kudos HTML + JS sections. |
| §0 constraint 7 (no Slack relay) | Tripwire `TestKudos_StaticTripwire_NoSlack` scans the team HTML + JS sections for "slack" / "webhook" tokens. |
| §0 constraint 8 (no cross-team) | Tested via `TestTeam_ExplicitOtherLeadTeam404` + `TestKudos_ContractorCrossTeamPost_404` + `TestKudos_LeadCrossTeamPost_404` + `TestPulse_LeadFilterNonMember_404`. |
| §5.2 (no team leaderboard, no sentiment, no risk, no score, no interpretation) | `TestPulse_StaticTripwire_NoBannedVocabInPulseSection` scans the pulse panel HTML + JS for the full banned-token list (ranking, leaderboard, sentiment, at-risk, low-performer, top-performer, performance-score, composite-score, engagement-level, risk, score). `TestPulse_RawResponseNoFreeTextLeak` asserts the pulse response body carries no `"sentiment"` / `"score"` / `"risk"` / `"freeText"` / `"valueEncrypted"` substrings. |
| §5.4 (contractors aggregate-only) | `TestPulse_ContractorGetsAggregateOnly` (aggregate works; `perMemberAvailable=false`; empty `memberOptions`) + `TestPulse_ContractorWithMemberId_404` (contractor with explicit memberId → uniform 404, no data leak). |
| §6.7 (no reactions) | Tripwire `TestKudos_StaticTripwire_NoReactions` scans the kudos HTML section for "reaction" / "heart-btn" / `data-reaction` tokens. |
| §7 (uniform-404 cross-team) | Every deny class returns the SAME envelope: `TestTeam_ExplicitRandomUUID404` asserts byte-identity between random-UUID and other-lead-team denies. The single 403 surface (sibling-contractor tombstone) is feature-bound and explicit; every other deny is 404. |
| §11 test battery | 14 team-pulse cases + 19 kudos cases + 14 team-roster cases + 6 schema sub-tests + 11 static tripwires across the four test files. All green. |

### Open follow-ups (specific to M4.1; queued, not blocking)

1. **Explicit `teams` table.** v1 derives membership from
   `relationships` (A1 + §8). The `team_id` column on
   `team_kudos_posts` is already typed UUID with an FK to
   `people(id)`; a future migration can flip the FK target
   to `teams(id)` after a one-shot UPDATE backfill from
   `relationships`. The §8.3 trigger conditions (co-leads,
   lead handoff with stable team identity, team-level
   moderation policy, team rename without touching the
   lead's profile) are the migration prompt.
2. **Global team directory.** The v0 HTML mock's
   `/dashboard/teams` grid of every pod is deferred. v1
   ships your-team-only; no cross-team browse path. If a
   future amendment opens it, the surface needs its own
   read purpose and a separate audit boundary.
3. **Kudos reactions.** §6.7 reserved the
   `team_kudos_post_reactions` table sketch. Deferred to a
   post-v1 slice. Reactions do NOT audit per click;
   the rollup would ride on the existing `team_view` audit
   pair (the same shape the kudos list payload uses).
4. **Kudos edit / PATCH.** A2 deferred entirely. A future
   amendment would have to land coordinated changes to (a)
   the absent PATCH route, (b) the BEFORE-UPDATE trigger's
   `edited_at IS NOT NULL` guard, (c) the static tripwire,
   and (d) the audit shape question (does edit audit under
   `team_kudos_write`? a new purpose? both?). Until then
   the workflow is "tombstone + repost".
5. **Slack relay / webhook integration.** §0 constraint 7
   deferred. Would be its own wholesale slice (likely on
   its own integration substrate); the team-page surface
   does not anticipate it.
6. **Anonymous kudos opt-in.** §0 constraint 6 binding. Would
   require a per-actor consent record, a UI affordance on
   the contractor's own profile, and an `author_id`-
   relaxation on the storage shape. Not a configuration
   flag; an amendment.
7. **Contractor per-teammate pulse filter.** §5.4 deferred
   pending a new consent purpose (`pulse_view_by_teammate`
   or similar) + a per-contractor opt-in surface + an audit
   shape mirroring `pulse_view_content`. Today contractors
   see aggregate only.

M4.1 (all six slices A–F) is accepted.

With this slice the dashboard has a "who am I working with"
surface that ships at parity for lead and contractor actors.
A new contractor on Madison's pod can land on their first
day, open the Team tab, see who they'll be working with,
read the team's recent kudos, and post a thank-you note. A
lead can rename their pod, send a moderation tombstone on a
post that doesn't belong on the thread, and read an aggregate
pulse without ever seeing free-text body content. The
membership boundary is the active `relationships` row; the
audit boundary is the per-fetch network round-trip; the
privacy floor is the cohort-of-5 aggregate. Every cross-team
probe collapses to the same uniform-404 envelope.

Out of scope (forward by design, not by accident): explicit
`teams` table (deferred to v2 if stable team identity is
needed); global team directory (no cross-team browse); cross-
team posting (uniform 404); anonymous kudos (every post has
`author_id`); edit-body kudos (tombstone + repost is the
workflow); reactions (separate table sketch reserved); Slack
relay; contractor per-teammate pulse filter (gated on a
future consent purpose); free-text pulse on the team page
(stays behind `pulse_view_content`); ranking / leaderboard /
sentiment / risk / performance / "score-as-composite" copy
anywhere on the team surface (tripwire-pinned).

## Acceptance check, 2026-05-14 (M5.1 slices A–F)

The M5.1 milestone — "the people who get invited become real
users, the emails we send actually leave the building, and a lead
can drive a pulse send from the team page they already have" — is
**accepted**. All six slices landed; the acceptance commit (this
status flip) closes the milestone.

### Landed surfaces

- **Account invite create / list / revoke / email-retry** via
  the new `internal/invites` service. `POST /api/invites`,
  `GET /api/invites`, `POST /api/invites/{id}/revoke`,
  `POST /api/invites/{id}/email-retry`. The lead-side
  "+ Invite contractor" affordance on the M4.1 team page is
  live (lead-only — actor.PersonID === pod.teamId gate).
- **Public invite landing** at `GET /invite/{token}` —
  unauthenticated; pending invites 302 to
  `/auth/login?return_to=/dashboard/profile`; every other
  state (revoked / claimed / expired / unknown / malformed)
  returns a byte-identical neutral page.
- **OAuth callback A1 branch** — the third resolution branch
  in `auth.resolveIdentity` (`PendingInviteClaim`). Links a
  Google identity to a pre-created `auth_active=false`
  invitee row, flips `auth_active` true, marks the invite
  claimed, inserts the identity row — all inside one tx under
  purpose `account_invite_claim`. The existing two-branch
  flow is preserved verbatim: `LookupBySubject` then
  `LinkByEmail` (still `auth_active=true` only). When the
  hook is unwired (dev-auth deploys, tests), the third
  branch falls through to the original neutral deny.
- **`internal/email` package** — generic outbound transport
  with `Mailer` interface, `Message` envelope, `Kind` enum
  (`pulse_invite` / `account_invite`), the queued→sent→failed
  deliveries writer, `ConsoleMailer` for dev, and
  `SMTPMailer` for production (STARTTLS-required, pluggable
  `SMTPTransport` for test injection). `email.StartupCheck`
  refuses ConsoleMailer in `HR_ENV=production`.
- **`pulse.EmailMailerAdapter`** — the A3 bridge. Wraps an
  `email.Mailer` and exposes it as a `pulse.Mailer` so the
  existing M3.2a `pulse.InviteService` works unchanged.
  `pulse.Mailer` / `pulse.Message` / `pulse.ConsoleMailer`
  are NOT aliased; a static tripwire pins the rule.
- **Team-page bulk pulse send** via `POST /api/teams/{teamId}/pulses`.
  Recipients resolved by scope (one / selected / all); fan-out
  loops the existing `pulse.InviteService.CreateInvitation`
  one tx per recipient (M3.2a contract preserved per §7.4);
  per-recipient failures aggregate in `failed[]` without
  aborting successes. Response carries `batchId` (= the audit
  request_id) + `sent[]` + `failed[]`.
- **Templates dropdown** via `GET /api/pulse/templates`. Two
  seeded templates (Weekly check-in + Event reflection)
  surface for the modal.
- **Authenticated `/pulse/{token}` landing polish** — invitee
  sees the responder form with a "Posting as <name>" banner;
  a different signed-in actor sees a neutral
  "this link is for a different account" page (NO invitee
  name leaked) with sign-out + dashboard options; anonymous
  visitors get the existing M3.2a form unchanged. POST is
  still token-authoritative — the responder Postgres pool
  never reads the session cookie.

### Migration inventory

| #   | File                                          | Slice | What it lands                                                |
| --- | --------------------------------------------- | ----- | ------------------------------------------------------------ |
| 034 | `account_invites_and_capabilities.sql`        | B     | `person_capabilities` (CHECK-bounded to `invite_manager`),   |
|     |                                               |       | `account_invite_status` enum, `account_invites` table with   |
|     |                                               |       | full CHECK suite (email @offsite.com, token-hash size,       |
|     |                                               |       | claim/revoke consistency, expires_after_create, role↔        |
|     |                                               |       | relationship pairing), one-pending-per-invitee unique        |
|     |                                               |       | partial index, RLS policies per §8.3, 3 new `record_type`    |
|     |                                               |       | enum values (account_invite / email_delivery /               |
|     |                                               |       | admin_invite), 4 new purposes (account_invite_create /       |
|     |                                               |       | _claim / _revoke / email_deliveries_view), 2 SECURITY        |
|     |                                               |       | DEFINER helpers (m5_actor_is_active_admin /                  |
|     |                                               |       | m5_actor_has_active_capability), migration-role policies     |
|     |                                               |       | for test fixtures. REVOKE DELETE on both tables.             |
| 035 | `email_deliveries.sql`                        | B     | `email_delivery_status` + `email_delivery_kind` enums,       |
|     |                                               |       | `email_deliveries` append-with-status-flip log (no queue),   |
|     |                                               |       | token_digest (sha256, 32-byte pinned), redacted_url, status  |
|     |                                               |       | consistency CHECK across 4 states, RLS for admin /           |
|     |                                               |       | policy_owner under email_deliveries_view + sender            |
|     |                                               |       | self-view, REVOKE DELETE.                                    |
| 036 | `invite_writes.sql`                           | D     | GRANT INSERT/UPDATE on `people` + INSERT on `relationships`  |
|     |                                               |       | to `hr_dashboard_app`, tightly RLS-gated on                  |
|     |                                               |       | purpose=`account_invite_create` /                            |
|     |                                               |       | purpose=`account_invite_claim`; 3 SECURITY DEFINER helpers   |
|     |                                               |       | (invites_lookup_by_token_digest, invites_mark_seen,          |
|     |                                               |       | invites_lookup_pending_by_email) for the public landing      |
|     |                                               |       | and the OAuth claim probe.                                   |
| 037 | `account_invites_claim_select.sql`            | D     | Extends the SELECT policy with an extra invitee-self-read    |
|     |                                               |       | branch bounded by purpose='account_invite_claim'. Without    |
|     |                                               |       | this, the claim tx's UPDATE materializes 0 rows because PG   |
|     |                                               |       | runs SELECT before UPDATE.                                   |

### A1 / A2 / A3 compliance (re-pinned)

- **A1** — Pending-invite claim is its own auth branch,
  distinct from `LinkByEmail`. The normal `LinkByEmail`
  still requires `auth_active=true`; the claim branch is
  the only path that can link an `auth_active=false` row,
  and it does so atomically alongside the invite-status flip.
  Test pins: `internal/invites/service_test.go::
  TestInvites_ClaimPending_*` + `internal/auth/
  claim_hook_test.go`.
- **A2** — Invite create commits before mail; mail failure
  surfaces via `delivery.status='failed'` on the API
  response; the retry endpoint is mandatory in v1 (not
  optional). Retry mints a fresh token and revokes the prior
  in one tx with `revoked_reason='superseded_by_resend'`.
  Test pins: `TestInvites_MailerFailure_KeepsInvitePersistent`
  + `TestInvites_EmailRetry_ReplacesPriorAndRevokes`.
- **A3** — `pulse.Mailer` / `pulse.Message` /
  `pulse.ConsoleMailer` interfaces are untouched. The
  `pulse.EmailMailerAdapter` (commit e4beeed) wraps an
  `email.Mailer` and converts on `Send`. Static tripwire
  `TestNoMailerAliasInPulse_StaticTripwire` greps the
  pulse package for the forbidden alias form and refuses
  it.

### Email + provider posture

- **Production deploys** must set the SMTP env block
  (`SMTP_HOST`, `SMTP_PORT`, `SMTP_USERNAME`,
  `SMTP_PASSWORD`, `SMTP_FROM_ADDR`); `SMTP_REQUIRE_TLS`
  defaults to `true` and the `SMTPMailer` constructor
  refuses any other value. `email.StartupCheck` refuses
  the boot if `HR_ENV=production` and the chosen mailer
  is ConsoleMailer.
- **Dev / staging** without SMTP env falls back to
  `email.ConsoleMailer` (writes a readable block to stdout
  + writes the `email_deliveries` row + emits a redacted
  structured log line). The dev preview URL surfaces on
  the API response ONLY when both the env check and the
  mailer's `AllowsPreviewURL()=true` pass.
- **No body persisted** — `email_deliveries` carries the
  subject snapshot + the post-redaction URL only. The raw
  token lives in the rendered email body (handed to the
  mailer's transport) and the row's `token_digest` =
  sha256(raw). Tests pin the no-leak invariant
  (`TestConsoleMailer_NoRawTokenInRow`).
- **Posture file** (`docs/m5-email-posture.md`) for full
  production sign-off is a follow-up; v1 ships the inline
  ConsoleMailer-in-prod refusal as the operational gate.

### Audit + privacy grid

| Surface                                      | Purpose                          | Audit shape                                                                                                                                                                                                                                                          |
| -------------------------------------------- | -------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Account invite CREATE                        | `account_invite_create`          | One `audit.write_attempts` row per call, `record_type='account_invite'`, outcome=`created`, `record_id`=invite.id, `subject_person_id`=invitee.id.                                                                                                                  |
| Account invite EMAIL RETRY                   | `account_invite_create`          | One row per call; `detail = 'email_retry: replaces <prior_id>'`; the prior's status flips to `revoked` with `revoked_reason='superseded_by_resend'` in the same tx.                                                                                                  |
| Account invite REVOKE                        | `account_invite_revoke`          | One row per call; `detail`=reason; record_id=invite.id.                                                                                                                                                                                                              |
| Account invite CLAIM (OAuth callback)        | `account_invite_claim`           | One row per claim; actor=just-resolved person (the invitee); inserts `person_identities` + flips `auth_active=true` + moves `account_invites.status='claimed'` — all in one tx.                                                                                       |
| Email deliveries fetch                       | `email_deliveries_view`          | One audit pair per top-level fetch (admin / policy_owner branch). Per-row reads inside the fetch are NOT separately audited (observational log shape). Sender self-view (`sent_by`=actor) requires no purpose gate.                                                  |
| Public `/invite/{token}` landing             | (n/a — unauthenticated)          | No DB audit row. Structured log line per request with `/invite/[redacted]` path.                                                                                                                                                                                     |
| Bulk pulse send `/api/teams/{id}/pulses`     | `pulse_send`                     | One `pulse_invitations` row per successful recipient (M3.2a unchanged); per-recipient txes bind the SAME `app.request_id` so the audit trail can join the N invitations later. No `audit.write_attempts` row per send (pulse_invitations IS the audit unit).         |
| Authenticated `/pulse/{token}` landing       | (n/a — UI render only)           | No new audit shape; the GET renders three variants based on session-cookie match, but the responder pool path is unchanged (token-authoritative).                                                                                                                    |

### Open follow-ups (specific to M5.1; queued, not blocking)

1. **Bounce-webhook handler.** `email_deliveries.status='bounced'`
   is reserved in the enum but no handler exists. A future slice
   would land an unauthenticated webhook endpoint (provider-signed)
   + a status-flip path on `email_deliveries`. Until then the
   inviter sees `sent` rows that may have asynchronously bounced.
2. **Capability-management UI.** v1 grants `invite_manager` via
   direct migration-role INSERT. A future slice would land an
   admin-only `/api/capabilities` surface + an audit purpose
   (`capability_grant` / `capability_revoke`) + a
   reason-mandatory grant form. The `pc_known_capability` CHECK
   keeps the v1 set closed in the meantime.
3. **CSV bulk invite.** Admin-side CSV ingestion to onboard many
   contractors at once. Out of scope for v1; would inherit the
   single-invite RLS + audit shape with batch-id binding.
4. **Provider mailer alternative.** Slice C ships an SMTP
   transport. A future `email.ProviderMailer` (Postmark / SES /
   Resend) would be a drop-in `email.Mailer` impl with its own
   bounce / open / click hooks; the `EmailMailerAdapter` continues
   to bridge pulse without changes.
5. **Admin invite-list polish.** `/dashboard/admin/invites` is
   not yet a dedicated page — the lead-side "Pending invites"
   list is the only surface. Admin sees own invites via the same
   surface today. A dedicated admin page would group invites by
   inviter + status + provide the email-deliveries deep-link.
6. **Explicit pulse-batch table.** §7.3 reserved
   `pulse_send_batches` as a future promotion if the surface
   needs durable batch identity (e.g. for SOC-2 evidence). v1
   keeps batchId observational.
7. **`docs/m5-email-posture.md` sign-off.** The full production
   posture file (mirroring the M3 posture templates) is a
   follow-up. Slice C ships the inline ConsoleMailer-in-prod
   refusal as the operational gate; the posture-file load + the
   "verified: true" startup check land in M5.2.
8. **Account-invite per-fetch audit.** Today the lead-side
   `GET /api/invites` reads via the RLS-only path with no
   audit row. A future slice would land `account_invite_view`
   as a separate purpose with the standard per-fetch audit
   pair (mirroring `team_view`). Same shape as M4.1's slice E
   call-out about pulse aggregate audit.

M5.1 (all six slices A–F) is accepted.

With this slice the dashboard turns three already-shipped
surfaces (Google SSO link-by-email, the M3.2a pulse invite +
Mailer abstraction, the M4.1 team page) into a coherent
end-to-end flow. An admin (or a `invite_manager`-bearing lead)
sends an account invite via the admin / team page; the invitee
gets a real email; they sign in via Google; the OAuth callback's
A1 third branch links the identity + flips `auth_active` true;
they land on `/dashboard/profile`. A lead opens the team page,
clicks Send pulse, picks one or selected or all teammates, and
fans out N invitations behind one batchId. The neutral landing
shape, the per-recipient failure-aggregation contract, the
no-raw-token-in-logs invariant, and the A3 adapter-not-alias
constraint are all tripwire-pinned. The Madison shape is
resolved without a `role` change: a lead + the `invite_manager`
capability stays a lead.

Out of scope (forward by design, not by accident): no password
auth (Google SSO only); no OAuth auto-create (Principle 5
unchanged — the claim branch only LINKS, never CREATES); no
generic magic-link login; no contractor-side invite UI; no
survey builder; no new survey / pulse storage tables (batch
identity is the audit request_id); no anonymous pulse responses
(the responder pool stays token-bound but the invite carries a
person_id); no bounce-webhook handler (deferred); no CSV bulk
invite (deferred); no capability-management UI (admins grant
via migration-role INSERT in v1).
