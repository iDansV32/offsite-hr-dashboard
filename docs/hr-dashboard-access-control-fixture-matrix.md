# HR/Coaching Dashboard — Access-Control Fixture Matrix

*v2.5 — 2026-05-15 (M5.x PR C — HTTP / API surface hardening: strict JSON decode, MIME-sniffing defense, photo-handler 404 ordering, row-bound photo URL). Interim policy owner: Ivan. Review date: 2026-06-11 or before Milestone 1 launch.*

> **Provenance.** This is the canonical M2 version of the matrix. The
> Phase 0 v1.0 (2026-05-11) original lives at
> [`offsite-cs-wiki-mvp/docs/hr-dashboard-access-control-fixture-matrix.md`](../../offsite-cs-wiki-mvp/docs/hr-dashboard-access-control-fixture-matrix.md)
> and is preserved as the historical Phase 0 design output. From M2.5
> forward, this file is the source of truth and the Phase 0 file is
> not edited.
>
> **Changes from v2.4.2 → v2.5** (M5.x PR C — HTTP / API surface hardening):
> - No new purposes, decisions, or record types. PR C is HTTP / API surface hardening of existing routes; the access-decision matrix is unchanged.
> - Added shared `api.decodeJSON(r, &req)` helper at `internal/api/json.go`: wraps the request body in `http.MaxBytesReader` (64 KiB default cap) and uses `json.Decoder` with `DisallowUnknownFields()`. Every API JSON decode site is migrated to this helper; "best-effort" / optional-body call sites (where an empty body is intentionally accepted) get the same strictness when a body IS present.
> - Added `X-Content-Type-Options: nosniff` to the shared `api.writeJSON` helper in `internal/api/errors.go`. The header propagates automatically to every JSON response (~65 callsites via the existing `writeNotFound` / `writeInvalidInput` / `writeUnauthenticated` / `writeServerError` / `writeConflict` helpers). The profile-photo GET handler sets the header explicitly alongside its `image/jpeg` content type.
> - Reordered the profile-photo handler `GET /api/profile-photos/{personId}/{filename}` so the audited `ReadPersonProfileAudited` check runs IMMEDIATELY after `personID` parses, BEFORE the filename regex check, the stored-URL match check, and the file open. Pre-PR-C the regex check 404'd instantly while the audited check 404'd after a DB roundtrip, producing a timing-shape oracle. Post-PR-C every denial path takes the same audited code path. A `personID` that fails to parse remains a fast 404 with no audit row (consistent with the PR A "audit captures intent against a specific resource" principle).
> - Added migration 041: drops `person_profiles_photo_url_shape` (added by migration 038) and re-adds it as `person_profiles_photo_url_row_bound`. The managed-path branch now requires `profile_photo_url LIKE '/api/profile-photos/' || person_id::text || '/%'` — the URL MUST match the row's own `person_id`. A plant-a-row write that points at another person's path is rejected at INSERT / UPDATE time. The service-layer photo-URL validator at `internal/profiles/photo_url.go` remains the tighter shape gate; the DB constraint is the floor.
> - Added invariants:
>   - **No raw `json.NewDecoder` under `internal/api/`**: grep-based test fails the build if a future handler bypasses `api.decodeJSON`.
>   - **`nosniff` present on every API response**: HTTP-level probe asserts the header on representative endpoints (JSON 404, JSON success, image/jpeg).
>   - **`person_profiles_photo_url_row_bound` constraint exists**: schema test queries `pg_constraint` and fails if the row-binding CHECK is absent or has drifted from the canonical shape.
> - No fixture-row changes. No new test entries in the response-shape matrix. The invariants live in the "Implementation locked behaviors" section at the bottom of this doc.

> **Changes from v2.3 → v2.4.1** (M5.x PR B — DB execution context hardening; revised post-review):
> - No new purposes, decisions, or record types. PR B is hardening of existing surfaces — there are no new access decisions to canonicalize.
> - Added migration 039: pins `SET search_path = pg_catalog, public` on the eight previously-unpinned `SECURITY DEFINER` functions in user schemas (migrations 026 / 029 / 034 / 036). No function body changes; only the `proconfig` setting is added via `ALTER FUNCTION`.
> - **Added migration 040 (post-review correction): re-pins every `SECURITY DEFINER` function (the eight from 039 plus the `policy_helpers.is_authored_by_current_actor` helper from migration 007) to `SET search_path = pg_catalog, public, pg_temp`.** The shape `pg_catalog, public` is incomplete: when `pg_temp` is NOT explicit, Postgres searches the caller's temporary schema FIRST, ahead of every listed entry. Any role with `TEMPORARY` privilege on the database (default unless revoked) can `CREATE TEMP TABLE people` and shadow `public.people` from a SECURITY DEFINER helper's unqualified reference. Listing `pg_temp` last forces it to be searched last. Migration 040 corrects the migration-007 helper at the same time as the eight from 039.
> - Added invariant: every `prosecdef=true` function in user schemas (excluding `pg_catalog` / `information_schema`) MUST have a `search_path=` entry in `proconfig` AND that entry MUST list `pg_temp` EXACTLY ONCE, as the FINAL token. Enforced by `TestSecurityDefinerFunctionsPinSearchPath` (queries `pg_proc` + `unnest(proconfig)`), which surfaces THREE failure modes separately: (1) **unpinned** — no `search_path=` entry at all (proconfig is NULL or has no entry starting with `search_path=`); (2) **missing pg_temp** — `search_path=` is set but `pg_temp` is not listed; (3) **pg_temp not exclusively final** — `pg_temp` is listed but either at a non-final position (`pg_catalog, pg_temp, public`) or as a duplicate with a trailing decoy (`pg_temp, public, pg_temp` — Postgres binds the FIRST occurrence, so the trailing duplicate is decoration). The test is the durable mitigation; new SECURITY DEFINER functions must pin `search_path` correctly at creation or the test fails the migration's CI run. Pattern matches `TestContainment_NoBypassRLSRolesExist`.
> - Coaching-note encryption key handling: `HR_COACHING_NOTE_KEY` is now bound transactionally via `set_config('app.coaching_key', $1, true)` (alongside the existing `app.actor_id` / `app.purpose` / `app.request_id` bindings) and referenced via `current_setting('app.coaching_key')` in `pgp_sym_encrypt` / `pgp_sym_decrypt` calls. The literal key value never appears in a SQL statement string. Ciphertext format is unchanged — pgp_sym_encrypt produces the same bytes regardless of how the key parameter arrived, so pre-PR-B and post-PR-B rows decrypt identically.
> - Startup tripwire: `cmd/hr_dashboard_server` refuses to boot in production when verbose query logging is configured (`log_statement IN ('all','mod')`, `log_min_duration_statement = 0`, or `auto_explain.log_parameters = on`). **Post-review: the tripwire probes `SHOW auto_explain.log_parameters` DIRECTLY rather than gating on a `pg_extension` row first** — `auto_explain` can be loaded via `shared_preload_libraries` or `session_preload_libraries` / `LOAD` without writing a `pg_extension` row, and a `pg_extension` pre-check would miss those mechanisms. The direct SHOW returns SQLSTATE `42704` (undefined_object) when the extension is genuinely not loaded; that error code is the only one treated as "not loaded." **Post-review: the same probe runs on BOTH the app pool AND the pulse-responder pool** (`PULSE_RESPONDER_DATABASE_URL`) — the responder pool also binds `app.coaching_key` (free-text pulse submit) and can connect to a different Postgres or have role-level GUCs that the app pool's check would miss. Non-prod runs the same probes on both pools and emits non-fatal advisory lines. The check is narrow by design — it does NOT probe pooler / replication-target settings (operator's responsibility — captured as a residual risk in Doc 2).
> - No fixture-row changes. No new test entries in the response-shape matrix. The invariants live in the "Implementation locked behaviors" section at the bottom of this doc.

> **Changes from v2.2 → v2.3** (M3.4.1 Stage 4 — lead-prep):
> - Added purposes: `call_review_generate` (lead triggers an LLM-drafted lead-prep review for a meeting), `call_review_view` (lead reads a previously generated lead-prep review).
> - Added record fixture `meeting_call_review`: persisted, pgcrypto-encrypted JSON artifact with a 7-day calendar TTL. One row per (meeting, lead) generation. Latest non-expired row wins the read path.
> - Added migrations 024 (record_type enum value + purpose seed) and 025 (meeting_call_reviews table + RLS + sibling meeting_records SELECT policy for the new purposes).
> - Added the "Lead Prep (M3.4.1 Stage 4) — Read Visibility" section + the "Lead Prep Lifecycle (M3.4.1 Stage 4)" write section.
> - Added rows covering: lead generates a review (POST), lead reads the latest non-expired review (GET), cross-lead deny, route-cid-mismatch uniform 404, generation refused on unavailable meeting, banned-vocabulary response triggers uniform validation failure + `create_failed` audit row.
> - The endpoint stacks four gates: (1) BOTH posture gates configured (Fireflies AND LLM, via `M3_POSTURE_FIREFLIES_*` AND `M3_POSTURE_LLM_*` env vars); (2) BOTH clients wired at boot (`HR_FIREFLIES_API_KEY` AND `KIMI_API_KEY`); (3) route-level cid==subject_person_id assertion (M3.4.1 §6a); (4) service-level RLS + availability + validation. Any gate failure collapses to uniform 404; validation failure returns 422 (transient, retryable) and writes a 'create_failed' audit row.
> - The locked-label contract (M3.4.1 §5d.i) is pinned at three layers: service-side `LeadPrepLockedLabels` constant + Go API response struct + JS `LEAD_PREP_LOCKED_LABELS` constant + a static-file tripwire that asserts the JS constant is exactly the six service-layer labels in the expected order.
> - The banned-vocabulary contract (M3.4.1 §5d.ii) is pinned at four layers: service-side `LeadPrepBannedTokens` whole-word case-insensitive scan rejecting the entire model response on match; Go API response struct's static JSON keys; JS panel renderer that consumes ONLY `LEAD_PREP_LOCKED_LABELS`; a static-file tripwire scanning the served HTML+JS lead-prep section (after stripping documentation comments) for the seven banned tokens.
>
> **Changes from v2.1 → v2.2** (M3.2a):
> - Added purposes: `pulse_send`, `pulse_view`, `pulse_view_content`, `pulse_submit`, `pulse_intake_review`.
> - Added record fixtures for pulse invitations + responses.
> - Added a new Postgres role: `hr_dashboard_pulse_responder` (NOBYPASSRLS), used by the unauthenticated `/pulse/{token}` POST surface. Distinct from `hr_dashboard_app` so a compromise of either does not blast-radius the other.
> - Added the "Pulses (M3.2a) — Read Visibility" section + the "Pulse Lifecycle (M3.2a)" write section.
> - Added rows covering: lead creates an invitation, contractor consumes a token (single-use, Amendment 2), lead reads metric list (no per-row audit), lead reads decrypted free-text (audited via `pulse_view_content`).
> - Added an explicit row asserting the metrics API surface is descriptive-only (Amendment 4 tripwire) and a row asserting `previewUrl` is suppressed in production.
> - Added edge-case notes for: pulse token leak via URL path (mitigated by `auth.RedactSensitivePath`), uniform invalid-link copy on the contractor surface (no oracle), and the dev-only ConsoleMailer / production previewUrl gate.
>
> **Changes from v2.0 → v2.1** (M3.1a): added the "Meetings (M3.1a) — Read Visibility" section + record fixtures + purposes + `service` role. Meeting-write paths sit under a service principal, not a human actor; the matrix tracks them as a `service` row for completeness even though they have no UI.
>
> **M3.5 amendment (within v2.1)**: added two rows for `GET /api/meetings/sync-status` — the aggregate-only sync-freshness indicator that the Meeting intelligence section header renders. The endpoint reuses the `meeting_view` purpose but is RLS-only (no per-call audit) because it returns only `MAX(last_seen_at)` + `COUNT(*)`, no per-record data. The cross-lead "stranger lead" row pins the uniform no-signal response shape (`freshness:"no_visible_meetings_yet"`, `visibleMeetingCount:0`, `lastSyncedAt:null`) so the indicator is structurally incapable of being a cross-tenant oracle.
>
> **M3.4.1 Stage 1 amendment (within v2.1)**: added three rows for `GET /api/contractors/{cid}/meetings/{mid}` — the M3.4.1 internal meeting detail page endpoint. The endpoint wraps `meetings.ReadMeeting` (audited; same `meeting_view` purpose as the existing detail path) and adds a route-level scope assertion (`subject_person_id == cid`) that returns uniform 404 on mismatch even when the lead has RLS access to both records. This catches URL-tampering where a lead could otherwise probe meeting-to-contractor relationships by reshuffling the URL params. The endpoint shape is metadata-only by design; Stages 2-4 will add their own posture-gated endpoints rather than extending this one.
>
> **M3.6 amendment (within v2.1)**: migration 021 widens the lead's `meeting_records` SELECT policy (purpose=`meeting_view`) to allow `availability_status='unavailable'` rows through. M3.1a's original predicate filtered them out, but M3.6 mirror-on-deletion keeps unavailable rows as tombstones so the lead can still see the metadata + a neutral "no longer in Fireflies" state. The M3.4 v1.1 hard-constraint axes (verified-email subject mapping, `mapping_status='matched'`, `redacted_at IS NULL`, active relationship) are PRESERVED — only the availability filter is removed.
>
> The list + detail endpoints both gain `availabilityStatus` (additive). The sweep itself runs server-side under the existing `fireflies_ingest` purpose (service principal); no new audit purpose, no new policy_owner surface. The sanity-gate refusal contract (strict-greater-than threshold) is enforced inside the meetings package, not at the RLS layer.
>
> **M3.4.1 Stage 3 amendment (within v2.1)**: migration 022 creates `audit.transcript_fetches` as the append-only audit surface for the Stage 3 transcript-fetch path (`GET /api/contractors/{cid}/meetings/{mid}/transcript`). RLS: app role can INSERT only (with `actor_id` tx-binding); migration role SELECT for ops. App role cannot read its own audit trail. Transcript content is NEVER stored in the audit row — only `bytes_fetched` + `fetch_outcome` ('delivered' / 'failed' / 'timeout') + `(actor, meeting, request)` provenance.
>
> The endpoint stacks three gates: (1) runtime posture gate via `gateStatus()` (Fireflies posture configured in env); (2) route-level scope assertion (`subject_person_id == cid`, same as M3.4.1 Stage 1); (3) RLS + availability gates inside `meetings.LoadTranscript` (lead must see the meeting under `meeting_view`; M3.6-unavailable meetings refuse the fetch).
>
> **SEC-001 amendment (2026-06 deep-audit follow-up):** `meetings.LoadTranscript` / `LoadSummary` now route the content read through the canonical `audit.ReadRecord` path (upholding AGENTS hard rule 3) rather than a hand-rolled lookup. Audit shape per attempt:
> - **Every decision** — including a deny — writes a `read_authorization_decisions` row (`allow` / `deny_no_grant` / `deny_inactive_auth`). This supersedes the prior "pre-fetch deny leaves NO audit row" contract: a deny is now audited (closes NEW-007). `subject_person_id` is recorded whenever the meeting is loadable under RLS; a no-visible-row deny records NULL subject (the actor had no access — consistent with `ReadMeeting`).
> - **On allow**, a `read_delivery_results` row records the terminal outcome (`delivered` / `failed` / `timeout`). An `availability='unavailable'` tombstone is an `allow` + `failed` pair surfaced as a uniform 404.
> - The supplementary `audit.transcript_fetches` row (byte count + `fetch_kind`) is still written **only when the fetch phase runs** (i.e. on an allow that is not an unavailable tombstone) — so a deny or unavailable attempt has a canonical authorization row but no `transcript_fetches` row. Content is still NEVER stored in any audit row.
>
> **M3.4.1 Stage 2 amendment (within v2.1)**: migration 023 extends `audit.transcript_fetches` with a `fetch_kind` column (`'transcript' | 'summary'`) so the same audit table covers both Stage 2 (Fireflies-native summary fetches) and Stage 3 (transcript-sentences fetches). Same RLS shape; same content-never-stored invariant.
>
> Endpoint: `GET /api/contractors/{cid}/meetings/{mid}/summary`. Same three-gate stack as Stage 3 (posture configured + client wired + route-level scope + RLS + availability). Response carries ONLY Fireflies-native fields (overview, shortSummary, actionItems, topicsDiscussed, outline). NO sentiment / score / risk / ranking / performance fields under any name — banned by M3.4.1 §5d.ii product-copy rules, enforced by a static-file tripwire that scans the served JS for forbidden label tokens.
>
> **Changes from v1.0 → v2.0** (further refinements logged inline; M2.6 swapped the `/api/sources/{id}/open` 302 for an audited HTML interstitial — see edge-case note below):
> - Added purposes: `request_redaction`, `source_view`.
> - Added decisions: `deny_already_pending`, `deny_already_redacted`.
> - Added outcome on writes: `rejected_request` (resolution path).
> - Added record type: `source` (link / excerpt / observation).
> - Added record fixtures for sources and resolved redaction requests.
> - Added rows for the redaction-request lifecycle (lead submits;
>   policy_owner approves/rejects; reviewer-cannot-resolve-own).
> - Added rows for the source lifecycle (attach, list, read, /open
>   redirect, redact, tombstone).
> - Folded in the M2.4 policy widening (policy_owner gets timeline_entries
>   SELECT under `source_view` as well as `note_redact`).
> - Added a "Test Coverage" column on every Read and Write row mapping
>   to the asserting test (or `gap` / `future` where applicable).

This matrix is the canonical test input for RLS policies, the `read_record` service path, and (when they ship) the packet compiler. Every cell maps `(viewer, purpose, record) → (external response, audit decision)`. CI must verify each **M1/M2** row against real Postgres roles. **Later** rows are reserved as future test cases, locked in shape so they don't drift when features ship.

## People Fixtures

| ID | Role | Auth Active | Subject Rights | Notes |
|---|---|---|---|---|
| A  | contractor    | yes | yes | assigned to lead 1 |
| B  | contractor    | yes | yes | assigned to lead 1; revoked consent for `manual_coaching_note` |
| C  | contractor    | yes | yes | assigned to lead 2 |
| D  | contractor    | no  | yes | departed; was lead 1's report historically |
| L1 | lead          | yes | n/a | leads A, B; historically led D |
| L2 | lead          | yes | n/a | leads C |
| LF | lead          | yes | n/a | no contractors assigned |
| E  | admin         | yes | n/a | break-glass capable; no write authority |
| P  | policy_owner  | yes | n/a | redaction and SAR fulfillment authority; in interim same person as E |
| SVC | service      | yes | n/a | Fireflies sync principal (M3.1a). Single seeded UUID; no human session. Writes meeting_records under `fireflies_ingest`; cannot read or write anything else. |

### M5.1 actor additions

The M5.1 account-invite + bulk pulse surface reuses the existing
`lead` / `contractor` / `admin` / `policy_owner` roles. It adds
one new authorization shape — `invite_manager`, a row in the
new `person_capabilities` table — granted to a `lead` to let
them invite users into any team / any role (within
`@offsite.com`) without promoting them to `admin`. The Madison
shape from the design doc §4 is the canonical case.

| ID  | Role    | M5.1 usage                                                                                                            |
| --- | ------- | --------------------------------------------------------------------------------------------------------------------- |
| L1  | lead    | Sends account invites to contractors under L1's team only. Sends bulk pulses to L1's roster (one/selected/all scope). |
| L1cap | lead  | L1 with `invite_manager` capability granted by an admin. Same surface as the admin invite path: invites any role + any team boundary. NEVER `admin` itself. |
| L2  | lead    | Sibling lead; demonstrates the cross-team deny (cannot invite contractors under L1; cannot bulk-pulse L1's team).     |
| E   | admin   | Sends invites for any role + any team. Reads the email-deliveries log under `email_deliveries_view`. NOT given a bulk-pulse affordance (§7.6 binding — bulk send is lead-only).  |
| P   | policy_owner | Reads the email-deliveries log under `email_deliveries_view`. No invite, no bulk pulse — read-only audit surface.  |
| A   | contractor | NEVER sends an invite. NEVER sends a bulk pulse. Reads OWN claimed invite under the SAR-style branch of `account_invites_select`. |

### M4.3 actor additions

The clients/events/ledger surface adds no new role values — it
reuses `lead` and `contractor`. It DOES add an additional usage
pattern of the existing roles:

| ID | Role | M4.3 usage |
|---|---|---|
| L1 | lead | Creates client orgs / contacts / events / draft offers; sends offers; assigns contractors to sent events; appends ledger entries. All under `client_write` or `ledger_append`. |
| L2 | lead | Same surface, scoped to L2's own crew. Cross-lead writes and reads of L1's events collapse to uniform 404 (A9). |
| A | contractor | When assigned to a sent/accepted event, reads the event-detail surface (commercial card + ledger + invoice helper) under `client_view`. Reads are audited per A8. Has no write surface anywhere on the M4.3 stack. |
| B | contractor | Same surface; demonstrates the "assigned to lead 1 but not to this specific event" deny path (uniform 404). |
| C | contractor | Lead 2's contractor — demonstrates cross-stewardship deny on assignment INSERT (L1 cannot assign C; L2 cannot assign A). |

## Record Fixtures

| ID | Kind | Subject | Notes |
|---|---|---|---|
| N-shared-A     | coaching_note | A | kind=shared, alive |
| N-private-A    | coaching_note | A | kind=private, alive, body encrypted |
| N-redacted-A   | coaching_note | A | tombstoned via `redacted_at` |
| N-correction-A | coaching_note | A | corrects N-shared-A |
| N-shared-B     | coaching_note | B | kind=shared, alive; created before B revoked consent |
| N-shared-C     | coaching_note | C | kind=shared, alive |
| N-historical-D | coaching_note | D | created when D was L1's report |
| S-link-A       | source        | A | kind=link, attached to N-shared-A, alive |
| S-excerpt-A    | source        | A | kind=excerpt, attached to N-shared-A, body encrypted, alive |
| S-obs-A        | source        | A | kind=observation, attached to N-shared-A, body encrypted, alive |
| S-redacted-A   | source        | A | kind=link, attached to N-shared-A, tombstoned via `redacted_at` |
| RR-pending-A   | redaction_request | A | submitted by L1 on N-shared-A, no resolution |
| RR-resolved-A  | redaction_request | A | submitted by L1 on N-correction-A, resolved=redacted |
| RR-rejected-A  | redaction_request | A | submitted by L1 on N-private-A, resolved=rejected |
| RR-selfsub-P   | redaction_request | A | submitted by P (self-submit edge case for the "cannot resolve own" check) |
| AUD-A | audit_event | (about A) | read event referencing A's notes |
| M-matched-A | meeting | A | metadata-only; one_on_one between L1 + A; mapping_status=matched |
| M-ambig-A-B | meeting | (NULL) | both A and B in attendance; mapping_status=ambiguous; subject_person_id NULL |
| M-unmatched | meeting | (NULL) | no contractor participants; mapping_status=unmatched; subject_person_id NULL |
| PI-responded-A | pulse_response | A | weekly invitation submitted by A; one likert (=4) + one free-text answer (encrypted at rest); single-use token consumed |
| PI-expired-A   | pulse_response | A | weekly invitation that timed out; `responded_at IS NULL`, `expires_at` < now(), `status='expired'`; contributes to response-rate denominator |
| PI-event-A     | pulse_response | A | event-based invitation with `event_label` + `event_date` populated; surfaces under "Event-specific feedback" |
| CR-A | meeting_call_review | A | lead L1 generated a lead-prep review against M-matched-A; status='ready', body pgcrypto-encrypted with HR_COACHING_NOTE_KEY, expires_at = generated_at + 7 days |
| CR-expired-A | meeting_call_review | A | same generation as CR-A but with expires_at < NOW(); read path filters it out (TTL boundary) |
| CR-failed-A | meeting_call_review | A | model returned a banned-vocabulary response; row has status='failed', body_encrypted=NULL; audit row outcome='create_failed' lands inside the generate path |
| D-A   | draft_artifact   | A | reserved fixture, drafts are **Later** |
| K-A   | compiled_packet  | A | reserved fixture, packets are **Later** |

### M4.3 record fixtures

The M4.3 schema does not subject-scope its rows the way coaching
notes do — clients/events/offers/ledger entries are tenant data
about external organisations, not HR records about people.
Visibility rules differ accordingly: lead-owned (events / offers /
ledger / assignments) vs. cross-lead-shared (client_orgs per
§7) vs. assignment-gated (the contractor surface). Subject-rights
mechanics (consent, SAR) don't apply.

| ID | Kind | Owner / scope | Notes |
|---|---|---|---|
| CO-APSM       | client_org    | L1 (created_by); §7 shared with all leads | The canonical A12 fixture used by every M4.3 smoke and integration test. Name="APSM". |
| CC-Tyson      | client_contact | child of CO-APSM | Primary; name="Tyson", title="Director of Sales / Co-owner". `contractor_visible=false` by default. v1 hides the `email` column from every contractor projection regardless of the flag (A10). |
| EV-APSM2025   | event         | L1 (created_by) | Name="APSM 2025 Offsite", timing="Targeting first or second week of November 2025", status='planning'. |
| OF-APSM-sent  | offer (sent)  | L1 (created_by), child of EV-APSM2025 | plan_type='concierge_plus', estimated_headcount=26, rate_per_person_cents=6000, original_total_cents=156000. Status='sent' (D smoke transitioned it from 'draft'). A4 freezes the snapshot quartet. |
| EA-APSM-A     | event_assignment | child of EV-APSM2025 | contractor_id=A, assigned_by=L1, ended_at=NULL. Visibility of the event to A is gated by this row + the offer.status check inside `m4_event_visible_to_contractor`. |
| EL-APSM-hc30  | event_ledger  | child of EV-APSM2025 | field='estimated_headcount', old_value='26', new_value='30', reason='Final attendee count increased after client update', author_id=L1. The F binding fixture — drives current_projected=$1,800 and signed_delta=+$240 via `computeInvoiceHelper`. |
| OF-DraftOnly  | offer (draft) | L1 | An event with no sent/accepted offer demonstrates the A3 deny: contractors see no event at all (the helper requires status IN sent/accepted). |

### M5.1 record fixtures

The M5.1 surface adds two new record kinds — `account_invite`
and `email_delivery` — and a side-row `record_type` value
`admin_invite` for the §12.7 "admin invites admin" tripwire
audit row. No new pulse storage: bulk pulse fans out over the
existing `pulse_invitations` table; the response's `batchId`
is the audit-layer `request_id` (no `pulse_send_batches`
table — design §7.3).

| ID                  | Kind            | Notes                                                                                                                                                            |
| ------------------- | --------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| AI-pending-NewLead  | account_invite  | Admin invited a new `lead` (e.g. `incoming.lead@offsite.com`). `invitee_role='lead'`, `relationship_id=NULL`, `status='pending'`, `expires_at = NOW() + 14d`.    |
| AI-pending-NewC-L1  | account_invite  | L1 invited a new contractor under L1's team. `invitee_role='contractor'`, `relationship_id` points to the freshly-created `relationships` row, `status='pending'`. |
| AI-pending-NewC-Cap | account_invite  | L1cap (invite_manager) invited a new contractor under L2's team — demonstrates the capability branch.                                                            |
| AI-revoked          | account_invite  | Inviter revoked before claim. `status='revoked'`, `revoked_at/by/reason` populated. Landing page collapses to neutral.                                           |
| AI-claimed          | account_invite  | Invitee completed Google SSO. `status='claimed'`, `claimed_at` + `claimed_identity` populated. The corresponding `people` row has `auth_active=true`.            |
| AI-expired          | account_invite  | `expires_at < NOW()` AND `status='pending'`; the landing handler renders the neutral page. (No background job moves status='expired' in v1 — it's a derived state.) |
| AI-superseded       | account_invite  | The PRIOR row of an email-retry. `status='revoked'`, `revoked_reason='superseded_by_resend'`. Paired with a fresh `pending` row carrying a new token.            |
| ED-sent-AI-NewC-L1  | email_delivery  | The successful send of AI-pending-NewC-L1. `kind='account_invite'`, `status='sent'`, `token_digest=sha256(raw)`, `redacted_url='/invite/[redacted]'`. Sender=L1. |
| ED-failed-AI-NewLead| email_delivery  | The send that failed for AI-pending-NewLead (e.g. SMTP relay refused). `status='failed'`, `provider_response` carries a short error. Triggers the UI retry CTA.   |
| ED-pulse-team       | email_delivery  | A bulk-pulse fan-out row. `kind='pulse_invite'`, `record_type='pulse_invitations'`, `record_id` points at the freshly-minted pulse_invitations.id, sender=L1.     |
| PI-bulk-A           | pulse_invitation | One of N rows from a single bulk send. Inherits the M3.2a row shape; `sent_at`, `expires_at`, `status='sent'` until consumed. The batch's audit `request_id` is shared across the N rows via `app.request_id` binding (no DB column joins on it). |
| PI-bulk-B           | pulse_invitation | Another recipient from the same batch.                                                                                                                            |
| PI-bulk-D-stranger  | (n/a)           | A nonmember probe (e.g. L2's contractor) appearing in L1's `scope=selected` request — the membership check refuses the whole call with 400 invalid_input (per §7.2). No row ever lands. |
| PC-L1cap-invite     | person_capability | The invite_manager grant on L1cap. `capability='invite_manager'`, `granted_by=E (admin)`, `granted_reason` mandatory + free-text (length 1..500). No revoke. |

### M4.1 record fixtures

M4.1 records are the team page surface: the derived team
itself (no row in storage — `teamId == lead.person_id` per
A1), the lead-editable `team_name` column on
`person_profiles`, and the kudos thread rows. Pulse data is
reused from M3.2a — no new pulse storage.

| ID | Kind | Subject | Notes |
|---|---|---|---|
| T-L1            | team           | (derived) | The "Dolphin Pod" — Madison Crane's team. `teamId` on the wire equals `L1.person_id` (A1 v1 binding). Members at fixture time = L1 (lead) + A + B (active contractors); D is a past member (`relationships.ended_at IS NOT NULL`). |
| TN-L1-Dolphin   | person_profiles.team_name | L1 | `team_name='Dolphin Pod'` on L1's profile row. When NULL, the team header derives `"Madison's Pod"` from L1's display_name. Lead-editable via the existing M4.2 `PATCH /api/me/profile`. |
| KP-L1-A         | team_kudos_post | (team T-L1) | Alive kudos posted by contractor A on L1's team. `author_id=A`, `team_id=L1`, `body` plain text, no mention. Demonstrates the happy-path read shape + the canTombstone=true wire field for the author. |
| KP-L1-B         | team_kudos_post | (team T-L1) | Alive kudos posted by contractor B on L1's team. Used to demonstrate author/lead/peer moderation distinctions: A cannot tombstone, B can, L1 can. |
| KP-L1-A-mention | team_kudos_post | (team T-L1) | Alive kudos posted by A with `mentioned_person_id=B`. Demonstrates the mention chip; mention validation is service-side (current team member at post time). |
| KP-L1-B-redacted-author | team_kudos_post | (team T-L1) | Tombstoned by author B; `redacted_at` set, `redacted_by=B`, `redacted_reason='author_deleted'`. Stays on the thread on read with `body=""`; the renderer paints "[removed by author]". |
| KP-L1-A-redacted-lead   | team_kudos_post | (team T-L1) | Tombstoned by lead L1; `redacted_reason='lead_moderated'`. Body cleared on the wire; renderer paints "[removed by lead]". |
| PI-team-A-w1..w5 | pulse_response  | A | Five responded weekly pulses on L1's team — likert=4 — in the latest ISO week. Drives the above-cohort-floor case for `latestAverageRating=4.0`. Reuses M3.2a `pulse_invitations` + `pulse_responses` tables; no new storage. |
| PI-team-A-expired-x3 | pulse_response | A | Three `status='expired'` invitations for A within the 8-week window, used to test the response-rate denominator (responded + expired only; never-sent excluded). |

The kudos thread is append-only at the product layer
(redaction via tombstone, never `DELETE`). The DB GRANT
shape revokes DELETE from the app role, and the
`team_kudos_tombstone_only_trigger` refuses any UPDATE that
mutates anything except the `redacted_*` triple. A2 binding:
v1 NEVER sets `edited_at` to a non-NULL value; the trigger
raises on any attempt.

### M4.2 record fixtures

M4.2 records are `person_profiles` rows — one per `people` row,
self-authored. The privacy + visibility shape is different from
both coaching notes and the M4.3 commercial surface: the row is
contractor-editable (subject-only writes), readable by the same
lead-stewardship boundary the M3 coaching profile uses (current
OR past stewardship), and contains a per-row opt-in for phone
disclosure to the lead (A4 binding).

| ID | Kind | Subject | Notes |
|---|---|---|---|
| PP-A-full    | person_profile | A | All M4.2 A9 fields set: profile_photo_url (allowed-host HTTPS), hometown, current_location, timezone, position_title, hire_date, about_me. `phone_visible_to_lead=true`. The "lead sees everything" fixture for the live-bio happy path. |
| PP-A-private | person_profile | A | Same body fields as PP-A-full, but `phone_visible_to_lead=false`. The "phone hidden from lead" fixture for the A4 anti-leak test. |
| PP-B-empty   | person_profile | B | No row in person_profiles at all (contractor hasn't filled in a profile yet). `ReadMyProfile` and the lead-side GET both return an empty shape with display_name + role populated; no DB row created from the read. |
| PP-C-other-lead | person_profile | C | Lives outside L1's stewardship. Demonstrates the cross-stewardship 404 path: L1's lead-side GET returns uniform 404; the audit row pair records deny_no_grant. |
| PP-history-A | person_profile_history | A | Append-only mirror written by the SECURITY DEFINER trigger. Test fixtures exercise the trigger by INSERTing into the parent person_profiles row; the trigger captures (changed_at, changed_by, old_snapshot, new_snapshot). App role has SELECT only on this table (A6 GRANT-layer enforcement). |

## Consent Fixtures

| Subject | Source | Purpose | Granted | Revoked |
|---|---|---|---|---|
| A | direct | manual_coaching_note | yes | — |
| A | direct | timeline_view        | yes | — |
| A | direct | subject_export       | yes | — |
| B | direct | timeline_view        | yes | — |
| B | direct | manual_coaching_note | yes (historical) | revoked 2026-04-01 |
| C | direct | manual_coaching_note | yes | — |
| C | direct | timeline_view        | yes | — |
| D | direct | manual_coaching_note | yes (historical) | — |
| D | direct | subject_export       | yes | — |

## Purpose Registry

**M1/M2 (live):** `manual_coaching_note`, `timeline_view`, `note_redact`, `subject_export`, `admin_break_glass`, `audit_review`, `request_redaction` (M2; lead submits a redaction request on a visible note), `source_view` (M2; lead or policy_owner reads source content).

**M3.1a (live):** `fireflies_ingest` (service principal writes meeting metadata), `meeting_view` (lead reads meeting metadata + audited detail), `meeting_intake_review` (policy_owner reviews ambiguous / unmatched meetings; SELECT policy in place; UI deferred).

**M3.2a (live):** `pulse_send` (lead creates a pulse invitation; service executes email send under the same purpose), `pulse_view` (lead reads pulse metric list + invitation list), `pulse_view_content` (lead reads a single decrypted free-text body; audited via `audit.ReadRecord`), `pulse_submit` (pulse-token-verifier service principal consumes a single-use token, writes responses), `pulse_intake_review` (policy_owner reviews / redacts pulse data; SELECT/UPDATE policy in place; UI deferred).

**M3.4.1 Stage 4 (live):** `call_review_generate` (lead triggers a structured lead-prep review generation; one row per click; INSERT-only under this purpose), `call_review_view` (lead reads the latest non-expired non-redacted review for a meeting; audited via `audit.ReadRecord` against `meeting_call_reviews`).

**M4.3 (live):** `client_view` (lead or contractor reads client / event / offer / ledger detail; contractor reads of commercial terms are audited under A8 via `audit.ReadRecord` with `record_type='client_event'`), `client_write` (lead creates or edits client / contact / event / draft offer / assignment), `ledger_append` (lead appends an immutable ledger entry to a non-draft event; INSERT-only at the GRANT layer per A7).

**M4.2 (live):** `bio_view` (subject reads own profile OR lead reads contractor's profile under current-or-past stewardship; lead reads emit one auth + one delivery audit row per fetch under `record_type='person_profile'` per A5; self-reads do NOT audit in v1), `bio_write` (subject upserts their own row; pointer fields in the PATCH body distinguish "field omitted" from "field cleared"; the BEFORE-UPDATE trigger writes one append-only history row on every INSERT or UPDATE).

**M4.1 (live):** `team_view` (lead OR active contractor reads the team page — roster, kudos thread, pulse aggregate — under one auth + delivery audit pair per fetch; `record_type='team'`, `record_id=teamId`. The same purpose gates the standalone kudos thread fetch and the pulse aggregate endpoint, so a team-page session that pages through kudos AND switches pulse filters emits one pair per network round-trip rather than per surface — A3 binding). `team_kudos_write` (kudos create OR tombstone: one `audit.write_attempts` row per call, `record_type='team_kudos_post'`, outcome=`created` on POST or `redacted` on DELETE. The team-page surface introduces no new pulse audit purpose; pulse aggregate reads ride on `team_view` and free-text bodies remain behind M3.2a's `pulse_view_content` — the team page never decrypts a free-text response).

**M5.1 (live):** `account_invite_create` (admin / `invite_manager` lead / lead-on-own-team creates an account_invites row + pre-creates `people` (auth_active=false) + optional `relationships`; one `audit.write_attempts` row per call, `record_type='account_invite'`, outcome=`created`). `account_invite_claim` (the to-be-claimed person flips `auth_active=true` on their own row + moves `account_invites.status='claimed'` + INSERTs a `person_identities` row, inside one tx; bound by the auth handler's A1 third branch — never broadens the normal `LinkByEmail` to inactive rows). `account_invite_revoke` (inviter / admin / invite_manager moves a pending invite to `status='revoked'`; one `audit.write_attempts` row, outcome=`created`, detail carries the revoke reason). `email_deliveries_view` (admin / policy_owner reads the email send log under a single audit pair; per-row reads inside that fetch are NOT separately audited — see edge case below).

**Later:** `packet_view`, `packet_compile`, `draft_promote`.

## Capability Registry

M5.1 introduces `person_capabilities` — a tightly-scoped table of
additive permissions beyond `person_role`. The registry is small
and audited; v1 ships exactly one capability. Adding a new
capability requires a written amendment AND a one-line update to
the `pc_known_capability` CHECK in the migration.

| Capability     | Description                                                                                                                                                                                          | Granters | Self-grant?                                                                                                                                                                                              |
| -------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| invite_manager | Lets a `lead` invite users into ANY team / ANY role (within `@offsite.com`) without being an `admin`. Resolves the Madison shape from design doc §4 — broker-role permissions without admin privileges. | admin    | No. The `pc_grantor_distinct` CHECK on `person_capabilities` refuses any row where `granted_by = person_id` AND `capability='invite_manager'`. Defense-in-depth atop the handler-side admin role check. |

The registry is closed: any other capability name is rejected by
the `pc_known_capability` CHECK constraint at the DB layer. A
capability-management UI is **out of scope** for M5.1; admins
grant via direct migration-role INSERT in v1.

## External Response Codes (canonical)

`read`, `redacted`, `read_limited`, `uniform_not_found`, `created`, `denied`, `created_request` (M2; redaction request submitted), `resolved_redacted` (M2; queue approve → tombstone), `resolved_rejected` (M2; queue reject).

The principle: response shape must not leak record existence. `uniform_not_found` is byte-identical regardless of underlying reason (no grant, no break-glass, subject inactive, etc.). `denied` for write paths must not distinguish "subject doesn't exist" from "subject not visible to actor" — both collapse to `uniform_not_found` for writes when the actor lacks visibility to the subject.

## Audit Decision Codes (canonical)

`allow`, `allow_redacted`, `allow_break_glass`, `allow_redacted_break_glass`, `allow_subject_audit_view`, `deny_no_grant`, `deny_inactive_auth`, `deny_no_break_glass`, `deny_break_glass_read_only`, `deny_purpose_invalid_for_kind`, `deny_policy_review_required`, `deny_consent_missing`, `deny_already_pending` (M2; redaction request already pending on this note), `deny_already_redacted` (M2; the target is already tombstoned).

## Write Outcome Codes (audit-side, canonical)

`created`, `denied`, `create_failed`, `redacted` (M2; note or source tombstone applied), `rejected_request` (M2; redaction request closed without a tombstone).

**Implementation may add codes ONLY by written amendment to this doc.** Tests assert these strings; drift is a test failure.

## Read Visibility Matrix

| Viewer | Purpose | Record | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| L1 | timeline_view | N-shared-A | read | allow | M1 | `TestReadCoachingNote_LeadReadsOwnSubject` |
| L1 | timeline_view | N-private-A | read | allow | M1 | `TestReadCoachingNote_LeadReadsOwnSubject` (private variant) |
| L1 | timeline_view | N-redacted-A | redacted | allow_redacted | M1 | `TestRedact_ReadOfRedactedReturnsAllowRedacted` |
| L1 | timeline_view | N-correction-A | read | allow | M1 | `TestReadCoachingNote_LeadReadsOwnSubject` |
| L1 | timeline_view | N-shared-B | uniform_not_found | deny_consent_missing | M1 | `TestReadCoachingNote_ConsentRevokedDenied` (M2.5) |
| L1 | timeline_view | N-shared-C | uniform_not_found | deny_no_grant | M1 | `TestReadCoachingNote_LeadReadsOtherLeadsSubject` (covers no-grant deny structurally) |
| L1 | timeline_view | N-historical-D | read | allow | M1 (historical grant persists) | gap (historical-grant fixture not seeded in test scenarios; defer to M2.5b) |
| L1 | timeline_view | AUD-A | uniform_not_found | deny_purpose_invalid_for_kind | M1 | gap (reserved row; audit-event surface not implemented) |
| L2 | timeline_view | N-shared-A | uniform_not_found | deny_no_grant | M1 | `TestReadCoachingNote_LeadReadsOtherLeadsSubject` (covers no-grant deny structurally) |
| L2 | timeline_view | N-private-A | uniform_not_found | deny_no_grant | M1 | `TestReadCoachingNote_LeadReadsOtherLeadsSubject` (covers no-grant deny structurally) |
| L2 | timeline_view | N-shared-C | read | allow | M1 | `TestReadCoachingNote_LeadReadsOwnSubject` |
| LF | timeline_view | N-shared-A | uniform_not_found | deny_no_grant | M1 | `TestReadCoachingNote_LeadReadsOtherLeadsSubject` (LF deny path is structurally the same — no grant = no read) |
| LF | timeline_view | N-shared-C | uniform_not_found | deny_no_grant | M1 | covered by `NoContractorsActorDenied` shape |
| E | timeline_view | N-shared-A | uniform_not_found | deny_no_break_glass | M1 | gap (admin/break-glass paths not in M1/M2 code) |
| E | timeline_view | N-private-A | uniform_not_found | deny_no_break_glass | M1 | gap (admin/break-glass paths not in M1/M2 code) |
| E | audit_review | AUD-A | read | allow | M1 | gap (admin audit review surface not implemented) |
| E (+just.) | admin_break_glass | N-shared-A | read | allow_break_glass | M1 | gap (admin/break-glass paths not in M1/M2 code) |
| E (+just.) | admin_break_glass | N-private-A | read | allow_break_glass | M1 | gap (admin/break-glass paths not in M1/M2 code) |
| E (+just.) | admin_break_glass | N-redacted-A | redacted | allow_redacted_break_glass | M1 | gap (admin/break-glass paths not in M1/M2 code) |
| A | timeline_view | N-shared-A | read | allow | **Later** (contractor surface = v1) | future |
| A | timeline_view | N-private-A | uniform_not_found | deny_purpose_invalid_for_kind | **Later** | future |
| A | timeline_view | N-redacted-A | redacted | allow_redacted | **Later** | future |
| A | timeline_view | N-shared-C | uniform_not_found | deny_no_grant | **Later** | future |
| A | subject_export | N-shared-A | read | allow | **Later** (SAR endpoint) | future |
| A | subject_export | N-private-A | uniform_not_found | deny_policy_review_required | **Later** (SAR endpoint) | future |
| A | audit_review | AUD-A | read_limited | allow_subject_audit_view | **Later** | future |
| B | audit_review | AUD-A | uniform_not_found | deny_no_grant | **Later** | future |
| B | timeline_view | N-shared-A | uniform_not_found | deny_no_grant | **Later** | future |
| D | timeline_view | N-historical-D | uniform_not_found | deny_inactive_auth | **Later** | future |
| D (via SAR token) | subject_export | N-historical-D | read | allow | **Later** (SAR endpoint) | future |
| L1 | timeline_view | P-A | read | allow | **Later** (pulse feature) | future |
| L2 | timeline_view | P-A | uniform_not_found | deny_no_grant | **Later** (pulse feature) | future |
| L1 | timeline_view | D-A | uniform_not_found | deny_no_grant | **Later** (drafts isolated by schema) | future |
| service-compiler | draft_promote | D-A | read | allow | **Later** (drafts feature) | future |
| L1 | packet_view | K-A | read + manifest | allow | **Later** (packets feature) | future |
| L2 | packet_view | K-A | uniform_not_found | deny_no_grant | **Later** (packets feature) | future |

### Sources (M2.3 / M2.4) — Read Visibility

| Viewer | Purpose | Record | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| L1 | source_view | S-link-A (metadata via timeline list) | read | (no per-list audit; metadata only) | M2 | `TestSources_TimelineListMetadataOnly` |
| L1 | source_view | S-link-A (GET /api/sources/{id}) | read (metadata; URL excluded) | allow | M2 | `TestSources_DetailForLinkExcludesURL` + `TestSources_DetailAuditsRead` |
| L1 | source_view | S-link-A (GET /api/sources/{id}/open) | 200 HTML interstitial (Continue anchor with `rel="noreferrer noopener"`; destination visible) | allow + delivery row | M2 | `TestSources_OpenRendersInterstitialForAuthorized` |
| L1 | source_view | S-excerpt-A | read (decrypted body) | allow | M2 | `TestReadSource_ExcerptDecrypts` + `TestSources_DetailAuditsRead` |
| L1 | source_view | S-obs-A | read (decrypted body) | allow | M2 | `TestReadSource_ExcerptDecrypts` (kind variant) |
| L1 | source_view | S-redacted-A (GET /api/sources/{id}) | redacted (tombstone metadata only) | allow_redacted | M2 | `TestRedactSource_PolicyOwnerCanTombstone` (assertion arm) |
| L1 | source_view | S-redacted-A (/open) | uniform_not_found | allow_redacted (no interstitial, no destination leak) | M2 | `TestSources_OpenForRedactedLinkReturns404` |
| L2 | source_view | S-link-A (any path) | uniform_not_found | deny_no_grant | M2 | `TestListSourcesForEntry_VisibilityBoundedByParent` + `TestSources_OpenDoesNotLeakURLOnUnauthorized` |
| L2 | source_view | S-excerpt-A | uniform_not_found | deny_no_grant | M2 | `TestReadSource_NonGrantDenied` |
| P | source_view | S-link-A (queue detail chip; via M2.4 policy widening) | read (detail metadata; URL excluded from /api/sources/{id}) | allow | M2 | `TestQueueDetail_IncludesSourcesMetadata` (chip metadata visible) + `TestSourceRedact_PolicyOwnerSucceeds` (audited content read precedes redact) |
| L1 | timeline_view | timeline includes S-redacted-A as `redacted=true` chip | read (metadata; URL/body absent) | (no per-list audit) | M2 | `TestSourceRedact_PolicyOwnerSucceeds` (timeline arm) |

### Meetings (M3.1a) — Read Visibility

Meeting metadata only. AI-derived content (summaries, action items)
is out of scope until M3.1b lands behind the provider-posture gate.
Transcript body is out of scope for all of M3.

| Viewer | Purpose | Record | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| L1 | meeting_view | M-matched-A (list via GET /api/contractors/{id}/meetings) | read (metadata; no body, no AI content) | (no per-list audit; metadata only) | M3 | `TestMeetings_ListVisibleToAssignedLead` |
| L1 | meeting_view | M-matched-A (GET /api/meetings/{id}) | read (metadata + participant list; no AI content) | allow + delivery row | M3 | `TestMeetings_DetailAuditedAllow` |
| L1 | meeting_view | M-matched-A (GET /api/meetings/{id}/open) | 200 HTML interstitial with `rel="noreferrer noopener"`; security headers (`Cache-Control: no-store`, `Referrer-Policy: no-referrer`, `X-Frame-Options: DENY`) | allow + delivery row | M3 | `TestMeetings_OpenInterstitial` |
| L1 | meeting_view | M-ambig-A-B (any path) | uniform_not_found | deny_no_grant (subject NULL → RLS no match) | M3 | `TestMeetings_DetailAmbiguous404` + `TestListForContractor_AmbiguousHiddenFromLead` |
| L1 | meeting_view | M-unmatched (any path) | uniform_not_found | deny_no_grant | M3 | covered structurally by `TestMeetings_DetailAmbiguous404` (same RLS predicate path) |
| L2 | meeting_view | M-matched-A (list) | empty list | (no per-list audit) | M3 | `TestMeetings_ListHiddenFromOtherLead` |
| L2 | meeting_view | M-matched-A (GET detail / open) | uniform_not_found | deny_no_grant | M3 | `TestMeetings_DetailCrossLeadUniform404` + `TestMeetings_OpenInterstitialUniform404` + `TestMeetings_OpenDoesNotLeakURLOnDeny` |
| L1 | meeting_view | M-matched-A when L1.auth_active=false | uniform_not_found | deny_inactive_auth | M3 | `TestReadMeeting_InactiveAuthDeny` |
| L1 | meeting_view | M-matched-A when relationship has ended | empty list / uniform 404 | deny_no_grant (relationship-derived RLS no match) | M3 | `TestListForContractor_EndedRelationshipDeny` |
| P | meeting_view | M-matched-A (any path) | uniform_not_found | deny_no_grant (policy_owner does not have meeting_view; cross-purpose escalation denied) | M3 | `TestReadMeeting_PolicyOwnerCannotUseLeadPurpose` + `TestMeetings_OpenInterstitialPolicyOwner404` |
| P | meeting_intake_review | M-ambig-A-B | read (RLS allows; no UI in M3.1a) | allow (policy in place; review UI deferred) | M3 future | gap (UI deferred; SELECT policy exists in migration 018) |
| SVC | fireflies_ingest | M-matched-A SELECT (during upsert) | read (the service can SELECT only under fireflies_ingest, to support ON CONFLICT DO UPDATE) | allow | M3 | `TestSync_Idempotent` (exercises the upsert SELECT-via-RETURNING path) |
| L1 | meeting_view | sync-status aggregate (GET /api/meetings/sync-status; M3.5) | 200 with `{lastSyncedAt, visibleMeetingCount, freshness}` over RLS-scoped MAX/COUNT — no per-record data | (no per-call audit; aggregate-only, mirrors the list endpoint's no-audit contract) | M3 | `TestMeetings_SyncStatus_FreshForAssignedLead` + `TestMeetings_SyncStatus_AggregateOnlyShape` |
| L2 | meeting_view | sync-status aggregate (M3.5) when no relationships | 200 with `freshness:"no_visible_meetings_yet"`, `visibleMeetingCount:0`, `lastSyncedAt:null` — uniform no-signal shape (no cross-tenant oracle) | (no per-call audit) | M3 | `TestMeetings_SyncStatus_StrangerLeadGetsNoVisibleSignal` |
| L1 | meeting_view | M-matched-A (GET /api/contractors/{contractorA}/meetings/{mid}; M3.4.1 Stage 1) | 200 with metadata + per-meeting sync freshness + gate-status snapshot — NO AI fields, NO transcript, NO summary | allow + delivery row (audited via meetings.ReadMeeting) | M3 | `TestMeetings_ContractorMeetingDetail_HappyPath` + `TestMeetings_ContractorMeetingDetail_AggregateOnlyShape` |
| L1 | meeting_view | M-matched-A (GET /api/contractors/{contractorB}/meetings/{mid}) — route-level scope mismatch (M3.4.1 §6a) | uniform_not_found — route check rejects after RLS would otherwise allow both records | allow on the underlying ReadMeeting (audit pair lands), then the route-level cid check writes a uniform 404 — the audit trail preserves the read attempt for forensics | M3 | `TestMeetings_ContractorMeetingDetail_RouteAssertionMismatch` |
| L1 | meeting_view | M-ambig-A-B (any contractor in URL; subject NULL) | uniform_not_found | deny_no_grant (subject NULL → RLS no match) | M3 | `TestMeetings_ContractorMeetingDetail_AmbiguousMeeting404` |
| L2 | meeting_view | M-matched-A (cross-lead; lead2 has no relationship to contractorA) | uniform_not_found | deny_no_grant | M3 | `TestMeetings_ContractorMeetingDetail_CrossLeadDenied` |

### Pulses (M3.2a) — Read Visibility

Pulse responses are their own data type. They are NOT
`timeline_entries` and they inherit nothing from the coaching
surface (per design v1.1 §"Principle"). Metric surfaces are
descriptive only (Amendment 4). Free text is verbatim only —
never converted into a score, sentiment, risk label, or hidden
conclusion (Amendment 1).

| Viewer | Purpose | Record / Surface | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| L1 | pulse_view | PI-responded-A (list via GET /api/contractors/{id}/pulse) | read (descriptive metrics shape — exhaustive list: latestAverageRating, responseRate, trendSeries, latestFreeText, eventFeedback) | (no per-list audit; metric / aggregate surface) | M3 | `TestPulse_LeadOnAssignedContractor_HappyPathMetrics` (also asserts Amendment-4 forbidden-field absence) |
| L1 | pulse_view | PI-responded-A (list via GET /api/contractors/{id}/pulse/invitations) | read (metadata + per-question summary; HasFreeText bool but body NOT decrypted) | (no per-list audit) | M3 | `TestPulse_ReadFreeText_AuditedAllow` (uses the list to find the response id; verifies the body is absent until audited fetch) |
| L1 | pulse_view_content | PI-responded-A free-text answer (GET /api/pulse/responses/{id}) | read (decrypted free-text body, verbatim) | allow + delivery row | M3 | `TestPulse_ReadFreeText_AuditedAllow` |
| L1 | pulse_view_content | PI-responded-A free-text answer when L1.auth_active=false | uniform_not_found | deny_no_grant (RLS predicate fails the relationship+role join) | M3 future | gap (no test today; relies on the relationship-derived RLS predicate that also covers it) |
| L2 | pulse_view | PI-responded-A (list) | empty list | (no per-list audit) | M3 | implicit in `TestPulse_CrossLead404` (cross-lead cannot CREATE; the same RLS predicate gates SELECT) |
| L2 | pulse_view_content | PI-responded-A free-text answer | uniform_not_found | deny_no_grant | M3 | `TestPulse_ReadFreeText_CrossLeadDenied` |
| Contractor (no session) | (none) | NO browse, NO list, NO history | n/a | n/a | M3 | (structural: there is no contractor session in v0.5; the only contractor entrypoint is the token form) |
| Anyone with token | pulse_submit (token-validating service path) | GET /pulse/{token} renders the form when valid; uniform invalid-link copy on any "not a live pulse" state | (no oracle on valid vs invalid; uniform 200 HTML in both cases) | n/a (no DB write on GET) | M3 | `TestPulse_PublicHeaders`; `TestPulse_TokenSingleUse` (re-resolve after submit → uniform invalid) |
| P | pulse_intake_review | PI-responded-A | read (RLS allows; no UI in M3.2a) | allow (policy in place; review UI deferred to a later slice) | M3 future | gap (UI deferred; SELECT policy exists in migration 020) |

### Lead Prep (M3.4.1 Stage 4) — Read Visibility

Lead-prep reviews are LLM-drafted from the meeting transcript and persisted with a 7-day calendar TTL (pgcrypto-encrypted body, HR_COACHING_NOTE_KEY). Rule Zero binding: the persisted artifact is a draft, never an HR record. The Read path filters on `status='ready' AND expires_at > NOW()` so expired and failed rows are structurally invisible to the lead.

| Viewer | Purpose | Record / Surface | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| L1 | call_review_view | CR-A (GET /api/contractors/{contractorA}/meetings/{matchedID}/lead-prep) | 200 with six locked-label arrays (`clientSignals`, `winsToReinforce`, `followUpQuestions`, `possibleFriction`, `unansweredItems`, `next11Prompts`) + provenance (`provider`, `modelId`, `generatedAt`, `expiresAt`). `Cache-Control: no-store`. | allow + delivery row (audited via `audit.ReadRecord` against `meeting_call_reviews`; one auth + one delivery row per call) | M3 | `TestReadLatestLeadPrep_HappyPath` (service); `TestMeetings_LeadPrep_RouteAssertionEnforced` (API tripwire pin) |
| L1 | call_review_view | CR-expired-A (any meeting with only expired reviews) | uniform_not_found | (`audit.ReadRecord` writes the auth row with `deny_no_grant`; no delivery row) | M3 | `TestReadLatestLeadPrep_ExpiredFilteredOut` (service) |
| L1 | call_review_view | CR-failed-A (no successful generations yet for this meeting) | uniform_not_found | (auth row with `deny_no_grant`; no delivery row) | M3 | covered structurally by the expired test (same `WHERE status='ready' AND expires_at > NOW()` predicate) |
| L1 | call_review_view | CR-A when L1.auth_active=false | uniform_not_found | `deny_inactive_auth` | M3 | covered structurally by the meeting-read inactive-auth test (`ReadLatestLeadPrep` checks `people.auth_active` inside the same tx; mirrors `ReadMeeting`) |
| L2 | call_review_view | CR-A (cross-lead; lead2 has no relationship to contractorA) | uniform_not_found | `deny_no_grant` (RLS predicate fails the relationship join) | M3 | `TestReadLatestLeadPrep_NotFoundForUnauthorisedLead` (service) |
| L1 | call_review_view | CR-A when meeting is M3.6-tombstoned (availability='unavailable') | 200 with the existing review body (tombstone visibility — prior reviews remain readable) | allow | M3 | structural (the lead SELECT policy on `meeting_call_reviews` accepts both available + unavailable rows under `call_review_view`, mirroring the M3.6 meeting-detail tombstone-visibility shape) |
| L1 | call_review_view | CR-A when the URL's cid != meeting.subject_person_id (M3.4.1 §6a route assertion) | uniform_not_found — route check rejects after ReadMeeting would otherwise allow | allow on the underlying ReadMeeting audit pair; the route-level cid check writes a uniform 404 | M3 | `TestMeetings_LeadPrep_RouteAssertionEnforced` |
| L1 | call_review_view | GET when LLM posture is NOT configured | uniform_not_found (gate-level refusal — runtime gate inspects `M3_POSTURE_LLM_*` env vars) | none (refusal happens before any DB or LLM call) | M3 | `TestMeetings_LeadPrep_RefusedWithOnlyFirefliesPosture` |
| L1 | call_review_view | GET when Fireflies posture is NOT configured | uniform_not_found (both postures required) | none | M3 | `TestMeetings_LeadPrep_RefusedWithOnlyLLMPosture` |
| L1 | call_review_view | GET when LLM client is not wired (`KIMI_API_KEY` empty) | uniform_not_found (fail-closed misconfigured deploy) | none | M3 | `TestMeetings_LeadPrep_RefusedWhenClientsNotWired` |

### Clients / Events / Offers / Ledger (M4.3) — Read Visibility

The lead-side surface is bulk-read scoped by RLS (events / offers
/ ledger / assignments are lead-owned; client_orgs and contacts
are shared per §7). The contractor-side surface is locked-down
to assignment-gated reads of sent/accepted offers, with per-
event-detail-fetch audit (A8). Drafts are structurally invisible
to contractors (A3). Contact email + phone are NEVER on the wire
for contractors in v1 (A10).

| Viewer | Purpose | Record / Surface | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| L1 | client_view | GET /api/clients | 200 with every visible client_org + per-row latest-offer summary | (no per-list audit; bulk read per §10.3) | M4 | `TestM4Clients_FlagGate_DefaultOn` + `TestM4Clients_CreateClient_HappyPath` (covers list shape) |
| L1 | client_view | GET /api/clients/{orgID} for CO-APSM | 200 with org + contacts + events list | (no per-list audit) | M4 | `TestService_APSMFixture` |
| L2 | client_view | GET /api/clients/{orgID} for CO-APSM | 200 — org visible per §7 (orgs are not lead-scoped); but events list is filtered to L2's own events | (no per-list audit) | M4 | `TestService_ListClients_OrgsAreNotLeadScoped` |
| L1 | client_view | GET /api/events/{EV-APSM2025} | 200 with event + every offer (incl. drafts) + assignments + ledger entries + server-computed invoice helper | (no per-fetch audit on the lead side in M4.3; A8 binds only the contractor read) | M4 | `TestService_CreateDraftOffer_HappyPath` + `TestM4Clients_AppendLedger_HappyPath` (covers the GET-side shape) |
| L2 | client_view | GET /api/events/{EV-APSM2025} | uniform_not_found | deny_no_grant (RLS filters; events_lead_select requires created_by=actor) | M4 | `TestService_ReadEvent_CrossLeadDeny` + `TestM4Clients_CrossLead_ReadEventReturns404` |
| L1 | client_view | GET /api/me/client-events | uniform_not_found | (handler short-circuits non-contractor roles BEFORE the audit boundary; no audit row written) | M4 | `TestM4Clients_ContractorList_RoleGate_404` |
| A | client_view | GET /api/me/client-events | 200 with EV-APSM2025 in the list (assignment + sent offer make it visible via `m4_event_visible_to_contractor`) | (no per-list audit; bulk read per §10.3) | M4 | `TestService_ContractorRead_SeesAssignedSentEvent` + `TestM4Clients_ContractorList_Empty` |
| A | client_view | GET /api/me/client-events/{EV-APSM2025} | 200 with the A2 commercial card + ledger + invoice helper; contact name+title only (no email field anywhere in the response, regardless of `contractor_visible`) | allow + delivery row via `audit.ReadRecord` (record_type='client_event', record_id=EV-APSM2025); one auth + one delivery per fetch (A8 + §10.3) | M4 | `TestService_ContractorRead_SeesAssignedSentEvent` + `TestM4Clients_ContractorDetail_EndToEnd` + `TestService_ReadContractorEventDetailAudited_EmitsRowPair` + `TestM4Clients_AppendLedger_ContractorReadsLedger` |
| A | client_view | GET contractor detail with `contractor_visible=true` on the contact row | 200 with the same shape (name+title only) — v1 hides email regardless of the column value (A10 v1 binding) | allow + delivery row | M4 | `TestService_ContractorRead_ContactEmailHiddenA10` |
| B | client_view | GET /api/me/client-events/{EV-APSM2025} (B is assigned to L1's crew but not to THIS event) | uniform_not_found | deny_no_grant via `audit.ReadRecord` (auth row writes `deny_no_grant`; no delivery row) | M4 | `TestService_ContractorRead_UnassignedDeny` + `TestM4Clients_ContractorDetail_Unassigned_404` |
| A | client_view | GET /api/me/client-events/{EV-DraftOnly} (assignment exists; offer is draft, not sent) | uniform_not_found | deny_no_grant — `m4_event_visible_to_contractor` requires `offer.status IN ('sent','accepted')` (A3) | M4 | `TestService_ContractorRead_DraftHiddenA3` |
| A | client_view | GET contractor detail on a cancelled event (assignment + sent offer, but event.status='cancelled') | uniform_not_found | deny_no_grant — helper requires `event.status != 'cancelled'` | M4 | `TestService_ContractorRead_CancelledHidden` |
| L1 | client_view | GET /api/me/client-events/{EV-APSM2025} (lead probes the contractor surface) | uniform_not_found | (handler short-circuits non-contractor roles BEFORE the audit boundary) | M4 | `TestM4Clients_ContractorDetail_LeadAccess_404` |
| Any | client_view | unauthenticated GET on any M4.3 read route | 401 (auth chain fires before the flag gate) | n/a | M4 | `TestM4Clients_UnauthenticatedDenied` |

### Individual Bio (M4.2) — Read Visibility

Self-authored profile pages. Subject reads own under
`bio_view` without an audit row (v1 binding); lead reads
under `bio_view` are audited via `audit.ReadRecord` with
`record_type='person_profile'`. The lead-side projection
drops the `phone` field on the wire unless the subject opted
in via `phone_visible_to_lead=true` (A4); the
`phoneVisibleToLead` boolean itself is private metadata and
is dropped from the lead-side wire shape regardless of value.

| Viewer | Purpose | Record | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| A | bio_view | PP-A-full (GET /api/me/profile) | read (full struct including phone + phoneVisibleToLead) | (no audit row; A5 v1 binding — self-reads NOT audited) | M4 | `TestProfile_GetMyProfile_EmptyShape` + `TestReadMyProfile_EmptyShape` |
| A | bio_view | PP-A-full (GET /api/people/{A}/profile via self-route) | read (same shape as /api/me/profile; Editable=true) | (no audit row; the audited wrapper short-circuits self-reads) | M4 | `TestProfile_GetPersonProfile_SelfWorks` + `TestReadPersonProfileAudited_SelfNoAuditRow` |
| L1 | bio_view | PP-A-full (GET /api/people/{A}/profile; L1 currently leads A) | read (LeadProjection — phone present because `phone_visible_to_lead=true`; phoneVisibleToLead absent; Editable=false; LeadDisplayName populated when an active lead exists) | allow + delivery row via `audit.ReadRecord` (`record_type='person_profile'`, `record_id=A`); one auth + one delivery per fetch | M4 | `TestProfile_LeadRead_PhoneVisibleWhenFlagTrue` + `TestProfile_LeadRead_AuditRowPair` + `TestReadPersonProfileAudited_LeadEmitsRowPair` |
| L1 | bio_view | PP-A-private (GET /api/people/{A}/profile; L1 currently leads A) | read (LeadProjection — phone field ABSENT from wire; raw response body contains no `"phone"` substring and no `"phoneVisibleToLead"` either) | allow + delivery row | M4 | `TestProfile_LeadRead_PhoneHiddenByDefault` + `TestService_ContractorRead_ContactEmailHiddenA10` (anti-leak pattern) |
| L1 | bio_view | PP-A-* when relationship has ended (past stewardship) | read (LeadProjection; same shape as active-stewardship) | allow + delivery row | M4 | `TestReadPersonProfile_LeadPastStewardship` + `TestM4ProfilesSchema/lead_CAN_SELECT_contractor_profile_when_relationship_has_ended_(past_stewardship)` |
| L2 | bio_view | PP-A-full (cross-stewardship; L2 does not lead A) | uniform_not_found | deny_no_grant via `audit.ReadRecord` (auth row writes deny_no_grant; NO delivery row) | M4 | `TestProfile_StrangerLead_404` + `TestReadPersonProfile_StrangerLeadDenied` + `TestReadPersonProfileAudited_LeadEmitsRowPair` (deny arm) |
| L1 | bio_view | PP-B-empty (subject hasn't filled in profile yet) | 200 with identity-only shape: `personId`, `displayName`, `role`, `editable=false`. No `aboutMe`, no `hometown`, etc. The UI renders an empty-state "This contractor hasn't written a profile yet" message. | allow + delivery row (the read succeeded even though the person_profiles row is missing — loadProfile returns the joined people-row shape and HasRow=false) | M4 | `TestReadMyProfile_EmptyShape` (covers the empty-shape projection) |
| Any | bio_view | unauthenticated GET on either route | 401 (auth chain fires before the handler) | n/a | M4 | `TestProfile_Unauthenticated_401` |
| Any contractor / lead | (other purposes) | direct SELECT on person_profile_history | 0 rows for non-policy-owner roles (the SELECT policy on history requires `audit_review` purpose + policy_owner role) | n/a | M4 | `TestM4ProfilesSchema/app_role_CANNOT_directly_INSERT/UPDATE/DELETE_person_profile_history` (GRANT-layer anti-write) |

### Team / Pod (M4.1) — Read Visibility

Team page surface. `teamId` is the lead's `person_id` in v1
(A1 — wire-side convenience, not a permanent product
binding). Membership is DERIVED from active `relationships`
rows at every read; there is no `teams` table in v1.
`team_view` is the single read purpose for the whole team
page — roster, kudos thread, and pulse aggregate all audit
under it per network round-trip. Cross-team / past-team /
unknown-id reads collapse to a single uniform-404 envelope
(A9 pattern from M4.3).

| Viewer | Purpose | Record / Surface | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| L1 | team_view | GET /api/team (self-scoped) | 200 with `teamId=L1.id`, `teamName='Dolphin Pod'`, lead pinned in `members[0]`, A + B as active contractors. `kudos.status='ready'` + `posts=[]` + `pulse.status='ready'` — the UI fetches `/kudos` and `/pulse` separately so each emits its own pair (A3 keeps "one team_view pair per /api/team fetch" honest). | allow + delivery row via `audit.ReadRecord` (`record_type='team'`, `record_id=L1.id`) | M4 | `TestTeam_LeadReadsOwnTeam_HappyPath` + `TestTeam_AuditRowPair` |
| L1 | team_view | GET /api/teams/{L1.id} (explicit-team) | identical shape to /api/team | allow + delivery row | M4 | `TestTeam_ExplicitOwnTeamAllowed` |
| L1 | team_view | GET /api/teams/{L2.id} (cross-lead team probe) | uniform_not_found — byte-identical body to a random-UUID 404 | deny_no_grant (auth row with the PROBED teamId; no delivery row) | M4 | `TestTeam_ExplicitOtherLeadTeam404` + `TestTeam_ExplicitRandomUUID404` (byte-identity assertion) + `TestTeam_DenyAuthRowOnly` |
| A | team_view | GET /api/team (contractor self-scoped — resolves to L1's team) | 200 with `teamId=L1.id`, L1 as lead, A + B in members. `pulse.perMemberAvailable=false` on the dedicated /pulse call (§5.4 — lead-only filter). | allow + delivery row | M4 | `TestTeam_ContractorReadsOwnTeam` + `TestPulse_ContractorGetsAggregateOnly` |
| A | team_view | GET /api/teams/{L2.id} (contractor cross-team probe) | uniform_not_found | deny_no_grant | M4 | structural — same code path as the lead cross-team test; uniform deny shape inherits |
| A (ex-contractor of L1 — `relationships.ended_at IS NOT NULL`) | team_view | GET /api/team | 200 with `noActiveTeam=true`, single panel "you aren't currently assigned to a team", `members=[self]`. NOT a 404 — self-scoped reads NEVER 404 on missing team (§4.2). | allow + delivery row; audit `record_id` is `actor.id` as a sentinel (no real teamId to record) | M4 | `TestTeam_ContractorNoActiveLead` |
| A (past contractor of L1) | team_view | GET /api/teams/{L1.id} (explicit former team) | uniform_not_found — the moment the relationship ends, the contractor loses explicit-team visibility | deny_no_grant on the probed teamId | M4 | `TestTeam_PastContractorDenied` |
| L1 | team_view | GET /api/team — raw response bytes contain ZERO `"phone"` substring | n/a (anti-leak assertion) | n/a | M4 | `TestTeam_RosterOmitsPhone` (asserts no `"phone"` / no `"555 TEAM"` / no `"phoneVisibleToLead"` regardless of `phone_visible_to_lead=true` on the underlying M4.2 profile) |
| L1 | team_view | team_name resolution: `team_name IS NULL` on lead's profile | 200 with `teamName="{lead first name}'s Pod"` (default-derived from `people.display_name`) | allow + delivery row | M4 | `TestTeam_TeamNameFallbackAndCustom` (fallback arm) |
| L1 | team_view | team_name resolution: `team_name='Dolphin Pod'` set | 200 with `teamName='Dolphin Pod'` verbatim | allow + delivery row | M4 | `TestTeam_TeamNameFallbackAndCustom` (custom arm) |
| Any | team_view | unauthenticated GET on /api/team or /api/teams/{id} | 401 (auth chain fires before service-layer audit) | n/a | M4 | `TestTeam_Unauthenticated_401` |
| L1 | team_view | GET /api/teams/{L1.id}/kudos (paged thread, first page) | 200 with `posts[]` newest-first, `hasMore`, `nextCursor` (opaque base64). Each row carries `canTombstone` capability projected for THIS actor — true on own posts and any team post (lead). Tombstoned rows present with `body=""`, `redactedAt` set, `redactedReason` populated. | allow + delivery row (A3 — standalone kudos GET audits under `team_view`, not a separate purpose). One pair per page. | M4 | `TestKudos_EmptyThread` + `TestKudos_LeadCreates` (covers GET round-trip after POST) + `TestKudos_AuditRowCounts` (GET arm) |
| A | team_view | GET /api/teams/{L1.id}/kudos | 200 with `canTombstone=true` on A's own posts, `false` on others. Same shape as the lead's read. | allow + delivery row | M4 | `TestKudos_ContractorCreatesOnOwnTeam` (covers GET round-trip after POST) |
| A | team_view | GET /api/teams/{L2.id}/kudos (cross-team kudos probe) | uniform_not_found | deny_no_grant (audit row with the probed teamId; no delivery row) | M4 | `TestKudos_DeniedGET_AuditDenyAuthOnly` (lead-probing-other-team variant — same code path) |
| L1 | team_view | GET /api/teams/{L1.id}/pulse (All Team aggregate) | 200 with `latestAverageRating` (one decimal, null when below cohort floor of 5), `responseRateResponded` / `responseRateDenominator` (denominator = responded + expired; never-sent excluded), `trendSeries` (8 weekly buckets, `suppressed=true` per bucket below floor), `perMemberAvailable=true`, `memberOptions=[active contractors of the team]` alphabetised. No free-text. | allow + delivery row (A3 — pulse audits under `team_view`, NOT under any new purpose) | M4 | `TestPulse_AggregateLeadAboveFloor` + `TestPulse_BelowFloorSuppressed` + `TestPulse_ResponseRateDenominator` + `TestPulse_AuditPair` |
| L1 | team_view | GET /api/teams/{L1.id}/pulse?memberId=A (lead per-member filter) | 200 with metrics scoped to A only; `memberFilterId=A.id` echoed on the wire. §5.3 — re-render of data the lead is already authorised to read under M3.2a's per-contractor pulse path. | allow + delivery row | M4 | `TestPulse_LeadPerMemberFilter` |
| L1 | team_view | GET /api/teams/{L1.id}/pulse?memberId=C (lead asks for L2's contractor) | uniform_not_found — the filter target must be a current active contractor on this team | deny_no_grant | M4 | `TestPulse_LeadFilterNonMember_404` |
| A | team_view | GET /api/teams/{L1.id}/pulse (contractor — aggregate only) | 200 with `perMemberAvailable=false`, `memberOptions=[]`. Aggregate metrics still compute. §5.4 binding. | allow + delivery row | M4 | `TestPulse_ContractorGetsAggregateOnly` |
| A | team_view | GET /api/teams/{L1.id}/pulse?memberId=B (contractor probes teammate-scoped data) | uniform_not_found — contractors are §5.4-blocked from per-teammate filters; no teammate data revealed | deny_no_grant | M4 | `TestPulse_ContractorWithMemberId_404` |
| L1 | team_view | GET /api/teams/{L1.id}/pulse — raw bytes scanned for free-text leakage | response carries no `"freeText"` / `"latestFreeText"` / `"valueEncrypted"` / `"body"` / `"sentiment"` / `"score"` / `"risk"` substrings | n/a (anti-leak assertion) | M4 | `TestPulse_RawResponseNoFreeTextLeak` |
| L1 | team_view | GET /api/teams/{L1.id}/pulse — no `pulse_view_content` audit row emitted | (no decryption happens on this code path) | `TestPulse_NoFreeTextAuditPurpose` asserts the `pulse_view_content` row count is unchanged across the team-pulse fetch | M4 | `TestPulse_NoFreeTextAuditPurpose` |
| L1 | team_view | team-page lead with EMPTY pulse data | 200 with `noData=true`, metric fields empty / null. §5.5 empty-state. | allow + delivery row | M4 | `TestPulse_NoData` |
| L1 | team_view | lead-only team (no active contractors) | 200 with `needsTeammate=true`, metric fields empty. §5.5 "needs at least one teammate" empty-state. | allow + delivery row | M4 | `TestPulse_NeedsTeammate` |

### Redaction Queue (M2.1) — Read Visibility

| Viewer | Purpose | Record | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| P | note_redact | RR-pending-A (queue list) | read (metadata; body / justification absent) | (no per-list audit; metadata only) | M2 | `TestQueue_PolicyOwnerCanList` |
| P | note_redact | RR-pending-A (queue detail) | read (decrypted note body + decrypted justification) | allow (record_type=coaching_note, audited via M2.2b) | M2 | `TestQueue_PolicyOwnerCanReadDetail` + `TestReadForRedactionReview_AuditTargetsTimelineEntry` |
| P | note_redact | resolved history list | read (metadata; body / decrypted notes absent) | (no per-list audit) | M2 | `TestQueue_ResolvedAfterApprove_ExcludesBody` |
| L1 | note_redact | queue list / detail / resolved | uniform_not_found | deny_policy_review_required (service); 404 (HTTP) | M2 | `TestQueue_LeadCannotList` + `TestQueue_LeadCannotReadDetail` + `TestQueue_LeadCannotListResolved` |

## Write / Mutation Authorization Matrix

| Viewer | Purpose | Operation | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| L1 | manual_coaching_note | create note about A | created | allow | M1 | `TestWriteManualCoachingNote_LeadOnAssignedContractor` |
| L1 | manual_coaching_note | create correction of N-shared-A | created | allow | M1 | `TestCorrectionEntry` |
| L1 | manual_coaching_note | create note about B | uniform_not_found | deny_consent_missing | M1 | `TestWriteManualCoachingNote_ConsentRevoked` |
| L2 | manual_coaching_note | create note about A | uniform_not_found | deny_no_grant | M1 | `TestWriteManualCoachingNote_LeadOnNonAssigned` |
| LF | manual_coaching_note | create note about A | uniform_not_found | deny_no_grant | M1 | `TestWriteManualCoachingNote_LeadOnNonAssigned` (LF deny path is structurally the same — no relationship) |
| E | manual_coaching_note | create note about A | uniform_not_found | deny_no_grant | M1 | gap (admin write paths not in M1/M2 code) |
| E (+just.) | admin_break_glass | create note about A | denied | deny_break_glass_read_only | M1 | gap (break-glass paths not implemented) |
| L1 | note_redact | redact N-shared-A directly | denied | deny_policy_review_required | M1 | `TestRedact_LeadDenied` |
| E (+just.) | note_redact | redact N-shared-A | denied | deny_policy_review_required | M1 | `TestRedact_AdminDenied` |
| P | note_redact | redact N-shared-A directly (no request id) | redacted | allow | M1 | `TestRedact_PolicyOwnerSucceeds` |

### Redaction Request Flow (M2.1 / M2.2 / M2.2c)

| Viewer | Purpose | Operation | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| L1 | request_redaction | submit RR on N-shared-A | created_request | allow + outcome=created on `redaction_requests` | M2 | `TestRequestRedaction_LeadSucceeds` |
| L1 | request_redaction | submit RR on N-shared-A when one already pending | denied | deny_already_pending | M2 | `TestRequestRedaction_DuplicatePendingDenied` |
| L1 | request_redaction | submit RR on N-redacted-A | denied | deny_already_redacted | M2 | `TestRequestRedaction_AlreadyRedactedDenied` |
| L2 | request_redaction | submit RR on N-shared-A (no grant) | uniform_not_found | deny_no_grant | M2 | `TestRequestRedaction_LeadWithoutGrantDenied` |
| P | note_redact | approve RR-pending-A (with category) | resolved_redacted | allow + outcome=redacted (note tombstoned + resolution row in same tx) | M2 | `TestQueue_Approve_TombstonesNote` + `TestQueue_ApproveStoresCategory` |
| P | note_redact | reject RR-pending-A (with category) | resolved_rejected | allow + outcome=rejected_request | M2 | `TestQueue_Reject_DropsFromQueue` + `TestQueue_RejectStoresCategory` |
| P | note_redact | approve OR reject without `resolutionCategory` | 400 (invalid_input) | (no audit row; rejected at API boundary) | M2 | `TestQueue_ApproveRequiresCategory` + `TestQueue_RejectRequiresCategory` |
| P | note_redact | resolve RR a second time | uniform_not_found | (none; pre-decider guard) | M2 | `TestQueue_DoubleResolveFails` |
| P | note_redact | resolve RR-selfsub-P (own submission) | uniform_not_found | deny_policy_review_required (service); DB-level `WITH CHECK` is the wall | M2 | `TestQueue_SelfApproveDenied` + `TestQueue_SelfRejectDenied` |

### Meeting Ingest (M3.1a)

| Viewer | Purpose | Operation | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| SVC | fireflies_ingest | upsert M-matched-A | created (or updated on rerun) | n/a (structured log line per page + per meeting; no DB audit row for ingest — see edge-case note) | M3 | `TestSync_InsertsMatchedMeeting` + `TestSync_Idempotent` |
| SVC | fireflies_ingest | upsert M-ambig-A-B (NULL subject) | created with mapping_status=ambiguous | n/a (see above) | M3 | `TestSync_AmbiguousAndUnmatched` |
| SVC | fireflies_ingest | upsert M-unmatched (NULL subject) | created with mapping_status=unmatched | n/a | M3 | `TestSync_AmbiguousAndUnmatched` |
| SVC | fireflies_ingest | upsert transcript with is_live=true | skipped (sync filters before upsert) | n/a | M3 | `TestSync_SkipsLiveTranscripts` |
| SVC | fireflies_ingest | dry-run sync (DryRun=true) | no DB writes | n/a | M3 | `TestSync_DryRunDoesNotWrite` |
| SVC | fireflies_ingest | upsert with redacted_at IS NOT NULL | denied (RLS WITH CHECK forbids) | n/a | M3 | (RLS-enforced; covered indirectly by `TestSync_InsertsMatchedMeeting` — the INSERT does not set the redaction columns) |
| L1 / P / E | fireflies_ingest | any meeting write | denied (RLS WITH CHECK requires actor.role='service') | n/a | M3 | (RLS-enforced; the policy's role check is the wall) |

### Pulse Lifecycle (M3.2a)

The pulse write surface has two actors: the **lead** (creates an
invitation under `pulse_send`) and the **pulse-token-verifier
service principal** running through the dedicated
`hr_dashboard_pulse_responder` Postgres role (consumes a
single-use token under `pulse_submit`). The two paths are
deliberately separated so a compromise of `hr_dashboard_app`
cannot blast-radius the responder, and vice versa.

> **Post-review amendment (NEW-003, migration 042):** the responder
> Postgres role's RLS policy on `people` was tightened from
> `USING (true)` to
> `USING (id::text = current_setting('app.actor_id', true) AND role = 'service')`
> — the same predicate the responder's `pulse_invitations` /
> `pulse_responses` policies already use. migration 020 had granted the
> only internet-facing DB role a standing SELECT over the entire identity
> table; it now reads only a SERVICE-PRINCIPAL row matching its bound
> actor. The `role = 'service'` clause is the wall: binding any human id
> returns zero rows, so a compromised responder reaches at most the
> service-account rows, never human PII. The handler never SELECTs
> `people` directly. The table GRANT is retained; with `app.actor_id`
> unset the predicate matches no row (fail closed).

| Viewer | Purpose | Operation | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| L1 | pulse_send | create PI-responded-A (POST /api/pulse/invitations, weekly template) | 201 with `id`, `cadence`, `expiresAt`; `previewUrl` echoed ONLY when env != production AND ConsoleMailer wired | n/a (no DB audit row in M3.2a; structured log on previewUrl surfacing) | M3 | `TestPulse_CreateAndResolveHappyPath`; `TestPulse_PreviewURLAllowedHelper` (env x mailer matrix) |
| L1 | pulse_send | create with event-based template + event_label + event_date | 201, cadence='event_based' | n/a | M3 | `TestPulse_EventInvitation_RequiresLabelAndDate` |
| L1 | pulse_send | create with event-based template + MISSING event fields | 400 invalid_input | n/a (rejected at the service layer; DB CHECK is the defence-in-depth wall) | M3 | `TestPulse_EventInvitation_RequiresLabelAndDate` |
| L1 | pulse_send | create for contractor C (cross-lead) | uniform_not_found | n/a (RLS WITH CHECK fails; the service maps it to ErrNotAssignedContractor → 404) | M3 | `TestPulse_CrossLead404` |
| L1 | pulse_send | API response in production | 201 WITHOUT `previewUrl` field (even when ConsoleMailer is wired) | structured log line `pulse_invitation_preview_url_returned` is the tripwire | M3 | `TestPulse_PreviewURLAllowedHelper` (env=production case) |
| PULSE-VERIF (service) | pulse_submit | consume single-use token (GET /pulse/{token} → POST /pulse/{token}) | 200 HTML "Thanks" on success; 200 HTML uniform invalid-link on any "not a live pulse" state — single uniform copy across unknown / expired / already-consumed / redacted (Amendment 2) | n/a (no DB audit row on submit in M3.2a; structured log per resolve + per submit) | M3 | `TestPulse_CreateAndResolveHappyPath`; `TestPulse_TokenSingleUse` |
| PULSE-VERIF | pulse_submit | resolve a malformed / unknown token | 200 HTML uniform invalid-link (no oracle) | n/a | M3 | `TestPulse_PublicHeaders` (exercises a junk token); `TestResolveToken_UniformInvalidStates` (service-level shape) |
| PULSE-VERIF | pulse_submit | submit answers that don't match the template | 200 HTML re-renders the form with a neutral error; token NOT consumed | n/a | M3 | `TestSubmit_RequiresAllRequired`; `TestSubmit_RejectsLikertOutOfRange` |
| PULSE-VERIF | pulse_submit | re-submit a consumed token | 200 HTML uniform invalid-link (no oracle that the token WAS valid) | n/a | M3 | `TestPulse_TokenSingleUse` |
| PULSE-VERIF | (other purposes) | any path NOT under purpose=pulse_submit | denied (RLS USING fails) | n/a | M3 | (RLS-enforced; the policy's purpose + service-principal id check is the wall) |
| PULSE-VERIF | pulse_submit | read any human `people` row (e.g. bind app.actor_id to a contractor/lead id) | denied — `people_responder_select` matches only `id = app.actor_id AND role='service'`, so a human-id bind returns zero rows | n/a | M3 | `TestResponderPeopleScope_OnlyServicePrincipal` (migration 042, NEW-003) |
| Any non-responder role | pulse_submit | any pulse write | denied at the table-grant + RLS layer | n/a | M3 | (only the dedicated `hr_dashboard_pulse_responder` Postgres role has INSERT on pulse_responses + UPDATE on pulse_invitations) |
| Any actor | URL path / request log | `/pulse/{token}` GET or POST | path appears in structured logs as `/pulse/[redacted]` (never the raw token) | n/a | M3 | `TestRedactSensitivePath`; `TestRequestLogMiddleware_RedactsPulseToken`; `TestPulse_RequestLogRedactsToken` |

### Lead Prep Lifecycle (M3.4.1 Stage 4)

Lead-prep generation is lead-triggered ONLY (no auto-generate, no scheduler path). One click → one POST → one new row (idempotency / single-flight is NOT enforced in v1; re-clicks generate new rows and the latest non-expired one wins the read path). Both transcript fetch + LLM call happen inside the generate handler; transcript content NEVER lands in the persisted row or any audit row (M3.4 v1.2 invariant).

| Viewer | Purpose | Operation | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| L1 | call_review_generate | POST /api/contractors/{contractorA}/meetings/{matchedID}/lead-prep — happy path (matched meeting, both postures, both clients wired) | 200 with the just-generated artifact in the same JSON shape as the GET response; `Cache-Control: no-store` | allow + outcome='created' on `audit.write_attempts` (same tx as the `meeting_call_reviews` INSERT). The handler ALSO writes one `meetings.ReadMeeting` audit pair on the route-assertion path; total = 1 read-auth + 1 read-delivery + 1 write-attempt + 1 transcript-fetches row | M3 | `TestGenerateLeadPrep_HappyPath` (service-level happy path through the LLM/persist/audit chain) |
| L1 | call_review_generate | POST when meeting is M3.6-tombstoned (availability='unavailable') | uniform_not_found — generate refuses on tombstoned meetings | none on `meeting_call_reviews` (RLS WITH CHECK requires `availability_status='available'`); the ReadMeeting audit pair still lands | M3 | `TestGenerateLeadPrep_RejectsUnavailableMeeting` |
| L1 | call_review_generate | POST when LLM returns banned vocabulary (sentiment / score / risk / ranking / performance / evaluation / negatives) | 422 with `code='lead_prep_generation_failed'` — uniform retryable-error shape (NOT a deny: the lead's request triggered the work; an error is transient) | outcome='create_failed' on `audit.write_attempts` (best-effort; written in a separate tx after the validation failure) | M3 | `TestGenerateLeadPrep_RejectsBannedVocabResponse` |
| L1 | call_review_generate | POST when LLM emits an item with no evidence (claim without quote anchor) | 422 with `code='lead_prep_generation_failed'` (no-evidence-no-item rule binding, M3.4.1 §5d.iii) | outcome='create_failed' | M3 | `TestGenerateLeadPrep_RejectsNoEvidenceItem` |
| L1 | call_review_generate | POST when the URL's cid != meeting.subject_person_id | uniform_not_found — route check rejects BEFORE any LLM call | allow on the underlying ReadMeeting audit pair; no `meeting_call_reviews` row; no `create_failed` audit row | M3 | `TestMeetings_LeadPrep_RouteAssertionEnforced` |
| L2 | call_review_generate | POST against a meeting whose subject is on L1's crew (cross-lead) | uniform_not_found | `deny_no_grant` on the underlying ReadMeeting (the RLS predicate on `meeting_records` fails the relationship join) | M3 | `TestGenerateLeadPrep_CrossLeadDenied` |
| L1 | call_review_generate | POST when LLM posture is NOT configured | uniform_not_found (gate-level refusal) | none | M3 | `TestMeetings_LeadPrep_RefusedWithOnlyFirefliesPosture` |
| L1 | call_review_generate | POST when Fireflies posture is NOT configured | uniform_not_found (both postures required) | none | M3 | `TestMeetings_LeadPrep_RefusedWithOnlyLLMPosture` |
| L1 | call_review_generate | POST when LLM client not wired at boot (`KIMI_API_KEY` empty) | uniform_not_found | none | M3 | `TestMeetings_LeadPrep_RefusedWhenClientsNotWired` |
| Any non-lead role | call_review_generate | POST (admin, policy_owner, contractor) | uniform_not_found | (RLS WITH CHECK predicate requires `actor.role='lead'`) | M3 | structural (no UI surface; the route is in the same authenticated chain as the meeting-view path) |

### Clients / Events / Offers / Ledger (M4.3) — Write Authorization

Three write surfaces: lead-only `client_write` (create org /
contact / event / draft offer / assign contractor), lead-only
state transitions (send offer), and lead-only `ledger_append`.
Contractors have NO write surface on M4.3 — every contractor
POST collapses to uniform 404 BEFORE the audit boundary (the
handler short-circuits non-lead roles). The A4 snapshot
immutability trigger fires at the DB layer as a backstop for
the service-level "OFFER_FROZEN" 409 contract.

| Viewer | Purpose | Operation | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| L1 | client_write | POST /api/clients (create org + optional primary contact) | 201 with orgId + contactId | (no audit row in M4.3; lead-side writes deferred to a future audit-shape pass — see follow-up #5) | M4 | `TestService_CreateClient_HappyPath` + `TestM4Clients_CreateClient_HappyPath` |
| L1 | client_write | POST /api/clients/{orgID}/contacts (add contact) | 201 with contactId | (no audit row in M4.3) | M4 | `TestService_AddContact` |
| L1 | client_write | POST /api/clients/{orgID}/events (create event) | 201 with eventId | (no audit row in M4.3) | M4 | `TestService_CreateEvent_HappyPath` |
| L2 | client_write | POST /api/clients/{orgID-of-L1}/events (cross-lead — org is shared but events are lead-scoped) | 201 with eventId — events_lead_insert policy only requires `created_by=actor AND actor.role='lead'`; orgs are not lead-scoped per §7 | (no audit) | M4 | structural — covered by the orgs-not-lead-scoped test |
| L1 | client_write | POST /api/events/{EV-APSM2025}/offers (create draft offer) | 201 with offerId + server-computed originalTotalCents (A5/A6) | (no audit) | M4 | `TestService_CreateDraftOffer_HappyPath` + `TestM4Clients_CreateDraftOffer_ServerComputesTotal` |
| L1 | client_write | POST /api/events/{EV-APSM2025}/offers with overflow headcount × rate | 400 invalid_input (service-layer `safeMultiplyCents` rejects before DB CHECK) | (none) | M4 | `TestService_CreateDraftOffer_MoneyOverflow` + `TestM4Clients_CreateDraftOffer_RejectsBadMath` |
| L1 | client_write | POST /api/events/{EV-APSM2025}/offers/{offerID}/send (transition draft → sent) | 200 with refreshed offer view (status='sent', sent_at populated) | (no audit) | M4 | `TestService_SendOffer_HappyPath` + `TestM4Clients_SendOffer_HappyPath` |
| L1 | client_write | POST /api/events/{eventID}/offers/{offerID}/send when offer is already sent | 409 with body `{"code":"OFFER_FROZEN","message":"This offer has already been sent and cannot be modified."}` | (no audit) | M4 | `TestService_SendOffer_DoubleSend_OfferFrozen` + `TestM4Clients_SendOffer_DoubleSend_409_OFFER_FROZEN` |
| L2 | client_write | POST send on L1's offer | uniform_not_found (404, never 409 — the 409 code would be an existence oracle, A9 collapses this to the same envelope as "no such offer") | (no audit) | M4 | `TestService_SendOffer_CrossLeadDeny_UniformNotFound` + `TestM4Clients_SendOffer_CrossLead_404` |
| L1 | client_write | POST send with URL-tampered (eventID, offerID) pair (valid offer from different event) | uniform_not_found — service WHERE clause requires the (id, event_id) compound to match | (no audit) | M4 | `TestService_SendOffer_WrongEventScope_UniformNotFound` |
| any | client_write | mutate snapshot fields (plan_type / hc / rate / total / currency / notes / client_contact_id) on a non-draft offer via direct SQL | DB raises `M4.3 A4: <field> is immutable after offer leaves draft` (PL/pgSQL RAISE EXCEPTION) | n/a | M4 | `TestM4ClientsSchema/A4 snapshot trigger rejects mutation of frozen fields` |
| L1 | client_write | POST /api/events/{eventID}/assignments (assign A to EV-APSM2025) | 201 with assignedAt | (no audit) | M4 | `TestService_AssignContractor_HappyPath` + `TestM4Clients_AssignContractor_HappyPath` |
| L1 | client_write | POST assignments AGAIN for an already-active (event, contractor) — retry / double-submit (DATA-002) | 201 with the EXISTING `assignedAt` (idempotent; role_label unchanged); exactly one active row remains | (no audit) | M4 | `TestService_AssignContractor_Idempotent` + `TestM4ClientsSchema` (partial unique index) |
| L1 | client_write | POST assignments with contractor=C (whom L2 leads) | uniform_not_found — service-side stewardship gate fails (relationships.ended_at IS NULL required between actor and contractor) | (no audit) | M4 | `TestService_AssignContractor_CrossStewardship_UniformNotFound` + `TestM4Clients_AssignContractor_CrossStewardship_404` |
| L1 | client_write | POST assignments on L2's event with own contractor A | uniform_not_found — RLS WITH CHECK fails (event not owned by actor) | (no audit) | M4 | `TestService_AssignContractor_CrossLeadEvent_UniformNotFound` + `TestM4Clients_AssignContractor_CrossLeadEvent_404` |
| L1 | client_write | POST assignments with `contractorId=actor.id` (self-assign) | 400 invalid_input — service refuses structurally (a lead is not their own contractor) | (no audit) | M4 | `TestService_AssignContractor_SelfAssign_InvalidInput` |
| L1 | ledger_append | POST /api/events/{EV-APSM2025}/ledger field='estimated_headcount' newValue='30' | 201 with the new entry + post-state invoice helper (currentProjectedTotalCents=180000, signedDeltaCents=24000, currentHeadcountSource='ledger'); old_value resolved from offer snapshot ('26') for the first entry on this field | (no audit) | M4 | `TestService_AppendLedger_HappyPath` + `TestM4Clients_AppendLedger_HappyPath` (asserts both the entry shape AND the subsequent GET carrying the same numbers) |
| L1 | ledger_append | Second + third + N-th append on the same field | 201; old_value chains to the prior entry's new_value (e.g. 26→30→32→35) | (no audit) | M4 | `TestService_AppendLedger_ChainOldValue` |
| L1 | ledger_append | POST ledger on a draft-only event (no sent/accepted offer) | uniform_not_found — RLS WITH CHECK on event_ledger_lead_insert requires offer.status IN ('sent','accepted','declined','withdrawn'); a draft-only event fails the EXISTS | (no audit) | M4 | `TestService_AppendLedger_DraftOnlyRejected` |
| L2 | ledger_append | POST ledger on L1's event | uniform_not_found — RLS refuses (event not owned by actor) | (no audit) | M4 | `TestService_AppendLedger_CrossLeadDeny` + `TestM4Clients_AppendLedger_CrossLead_404` |
| A (or any contractor) | ledger_append | POST ledger on any event | uniform_not_found — handler short-circuits non-lead roles BEFORE the audit boundary; defense in depth, RLS would also refuse | (no audit) | M4 | `TestService_AppendLedger_ContractorReadOnly` + `TestM4Clients_AppendLedger_ContractorCannotAppend_404` |
| L1 | ledger_append | POST ledger field=`made_up_field` | 400 invalid_input — service-layer validator rejects any field outside the migration 026 `ledger_field` enum before the DB round trip | (no audit) | M4 | `TestService_AppendLedger_InvalidField` + `TestM4Clients_AppendLedger_InvalidField_400` |
| L1 | ledger_append | POST ledger field='estimated_headcount' newValue='not-a-number' / '0' / '-5' | 400 invalid_input — field-specific parser refuses non-positive / non-integer values | (no audit) | M4 | `TestService_AppendLedger_HeadcountMustBePositiveInt` |
| any | ledger_append | direct SQL UPDATE / DELETE on event_ledger via app role | DB rejects at GRANT layer (`hr_dashboard_app` has INSERT only; A7 binding) | n/a | M4 | `TestService_AppendLedger_AppendOnly` + `TestM4ClientsSchema/A7 event_ledger grants` |

### Individual Bio (M4.2) — Write Authorization

Two write surfaces in v1: subject-only `bio_write` upsert
on `person_profiles` (the contractor's `PATCH /api/me/profile`
form) and the implicit `person_profile_history` write performed
by the SECURITY DEFINER trigger on every INSERT or UPDATE of
the parent row. Managers cannot ghostwrite (no lead-side
INSERT or UPDATE policy on person_profiles; A11 / design
body §4). The app role has SELECT only on
person_profile_history at the GRANT layer (A6 two-layer
defense; the trigger is the sole writer).

| Viewer | Purpose | Operation | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| A | bio_write | PATCH /api/me/profile (first save → INSERT path; trigger writes one history row with NULL old_snapshot) | 200 with refreshed profileView (Editable=true) | (no audit row in v1; A5 permits per-save audit but doesn't require it) | M4 | `TestUpdateMyProfile_CreatesAndUpdates` + `TestProfile_PatchMyProfile_CreateAndUpdate` |
| A | bio_write | PATCH /api/me/profile (subsequent save → UPDATE path; trigger writes one history row with prior-state old_snapshot) | 200 with refreshed profileView (changed field + preserved fields) | (no audit row) | M4 | `TestUpdateMyProfile_CreatesAndUpdates` + history-count assertion in `TestM4ProfilesSchema/contractor_INSERT_+_UPDATE_own_profile_under_bio_write` |
| A | bio_write | PATCH with `profilePhotoUrl="https://lh3.googleusercontent.com/..."` (allowlisted host + HTTPS) | 200 | (no audit) | M4 | `TestUpdateMyProfile_PhotoURLAllowlist` (allowed-host case) |
| A | bio_write | PATCH with `profilePhotoUrl=""` (empty) | 200 — empty MUST NOT block save (A3 binding); generated avatar fallback fires on render | (no audit) | M4 | `TestProfile_PatchMyProfile_EmptyPhotoURL` + `TestUpdateMyProfile_PhotoURLAllowlist` (empty case) |
| A | bio_write | PATCH with `profilePhotoUrl="https://evil.com/img"` (HTTPS but non-allowlist) | 400 invalid_input with body `{"code":"invalid_input", "message":"…profile_photo_url host \"evil.com\" is not on the v1 allowlist"}` | (no audit; service-layer reject before DB) | M4 | `TestProfile_PatchMyProfile_InvalidPhotoURL` + `TestUpdateMyProfile_PhotoURLAllowlist` (rejected-host case) |
| A | bio_write | PATCH with `profilePhotoUrl="http://gravatar.com/..."` (non-HTTPS even on allowlisted host) | 400 invalid_input | (no audit) | M4 | `TestUpdateMyProfile_PhotoURLAllowlist` (http case) |
| A | bio_write | PATCH with `profilePhotoUrl="https://evilgoogleusercontent.com/..."` (suffix-not-prefix; matches `googleusercontent.com` only by string-contains, not by host-suffix anchor) | 400 invalid_input — the allowlist matches HOST.endsWith("." + allowed) or HOST === allowed; this string fails both | (no audit) | M4 | `TestUpdateMyProfile_PhotoURLAllowlist` (suffix-not-prefix case) |
| A | bio_write | PATCH with `aboutMe` > 4000 chars | 400 invalid_input — service-level guard before the DB CHECK | (no audit) | M4 | `TestUpdateMyProfile_AboutMeLimit` |
| A | bio_write | PATCH with `hireDate="2024-03-14"` (YYYY-MM-DD) | 200 with hireDate round-tripped | (no audit) | M4 | `TestUpdateMyProfile_HireDateRoundtrip` |
| A | bio_write | PATCH with `hireDate=""` (clear path) | 200 with hireDate cleared (DB column NULL) | (no audit) | M4 | `TestUpdateMyProfile_HireDateRoundtrip` (clear case) |
| A | bio_write | PATCH with `hireDate="not-a-date"` | 400 invalid_input | (no audit) | M4 | structural — covered by the date parse in `UpdateMyProfile` |
| L1 | bio_write | PATCH /api/people/{A}/profile (lead cannot edit a contractor's row) | n/a route — the API surface is `/api/me/profile` only, no PATCH on the `/api/people/{id}/profile` route. Cross-actor writes structurally impossible at the HTTP layer. RLS additionally has no lead-INSERT or lead-UPDATE policy on person_profiles. | n/a | M4 | `TestM4ProfilesSchema/lead_CANNOT_UPDATE_contractor_profile` (RLS-level defense) |
| A | bio_write | direct SQL INSERT into person_profiles for B (cross-actor) | "new row violates row-level security policy" — RLS WITH CHECK fails (person_id must equal app.actor_id) | n/a (no Go service path; tested at the DB layer) | M4 | `TestM4ProfilesSchema/contractor_CANNOT_INSERT/UPDATE_another_person's_profile` |
| A | bio_write | direct SQL UPDATE on person_profiles row owned by B | matches zero rows (RLS USING filters out non-self rows) | n/a | M4 | same test, UPDATE arm |
| Any | (n/a) | direct app-role INSERT on person_profile_history | `ERROR: permission denied for table person_profile_history` (A6 GRANT-layer enforcement; the app role has SELECT only) | n/a | M4 | `TestM4ProfilesSchema/app_role_CANNOT_directly_INSERT/UPDATE/DELETE_person_profile_history` |
| Any | (n/a) | direct app-role UPDATE on person_profile_history | `ERROR: permission denied` | n/a | M4 | same test, UPDATE arm |
| Any | (n/a) | direct app-role DELETE on person_profile_history | `ERROR: permission denied` | n/a | M4 | same test, DELETE arm |
| Trigger (SECURITY DEFINER) | n/a (runs as table owner) | INSERT into person_profile_history on every parent INSERT/UPDATE | written; carries (person_id, changed_at = NEW.updated_at, changed_by = NEW.updated_by, old_snapshot JSONB, new_snapshot JSONB) | n/a | M4 | `TestM4ProfilesSchema/history_trigger_writes_on_insert_AND_update` |

### Team Kudos (M4.1) — Write Authorization

Two write surfaces in v1: kudos `POST` (any team member can
create a post on their own team) and kudos `DELETE`
(tombstone — author may tombstone own row any time; lead may
tombstone any row in their team; everyone else 403 forbidden
on a known same-team row, uniform 404 on cross-team probes).
A2 binding: **no PATCH route exists** for editing a kudos
body — `team_kudos_posts.edited_at` stays NULL forever in v1
(BEFORE-UPDATE trigger raises `check_violation` on any
attempt to set it). The `team_name` column is updated via the
existing M4.2 `PATCH /api/me/profile` route, NOT via any M4.1
write endpoint — only the lead can rename their own team.

| Viewer | Purpose | Operation | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| L1 | team_kudos_write | POST /api/teams/{L1.id}/kudos (own team, body 1..1200, no mention) | 201 with full `kudosPostView` (author projected from `people.display_name` + `person_profiles.profile_photo_url`); `canTombstone=true` for the author | allow + outcome=`created` on `audit.write_attempts` (same tx as the INSERT; `record_type='team_kudos_post'`, `record_id=` new post id) | M4 | `TestKudos_LeadCreates` + `TestKudos_AuditRowCounts` (POST arm) |
| A | team_kudos_write | POST /api/teams/{L1.id}/kudos (own team) | 201 | allow + outcome=`created` | M4 | `TestKudos_ContractorCreatesOnOwnTeam` |
| A | team_kudos_write | POST with `mentionedPersonId=B` (current team member) | 201 with `mentionedDisplayName` populated from `people.display_name` join | allow + outcome=`created` | M4 | `TestKudos_MentionTeammate_Succeeds` |
| A | team_kudos_write | POST with `mentionedPersonId=C` (not a current team member) | 400 invalid_input — "mentionedPersonId is not a current team member"; no DB row written | (no audit row; service-layer reject before the audit boundary) | M4 | `TestKudos_MentionNonMember_Rejected` |
| L1 | team_kudos_write | POST with `body=""` or whitespace-only | 400 invalid_input — service trims + checks 1..1200 | (no audit) | M4 | `TestKudos_BodyEmpty_Rejected` |
| L1 | team_kudos_write | POST with `body` length > 1200 | 400 invalid_input — service-layer guard before the DB CHECK | (no audit) | M4 | `TestKudos_BodyTooLong_Rejected` |
| L1 | team_kudos_write | POST with body-supplied `authorId`/`author_id` claiming to be L2 | 201 — server IGNORES the body-supplied author; `author_id` in the DB is `actor.id` regardless of the body shape. The RLS WITH CHECK on `team_kudos_posts.author_id` mirrors this at the DB layer (defense in depth). | allow + outcome=`created` (author_id = actor) | M4 | `TestKudos_AuthorCannotBeSpoofed` |
| A | team_kudos_write | POST /api/teams/{L2.id}/kudos (cross-team post; contractor of L1) | uniform_not_found — membership probe collapses cross-team to 404; no DB row written | deny audit (best-effort write_attempts row with `decision='deny_no_grant'`, outcome=`denied`) | M4 | `TestKudos_ContractorCrossTeamPost_404` |
| L1 | team_kudos_write | POST /api/teams/{L2.id}/kudos (lead probing other lead's team) | uniform_not_found | deny audit | M4 | `TestKudos_LeadCrossTeamPost_404` |
| A | team_kudos_write | DELETE /api/teams/{L1.id}/kudos/{KP-L1-A} (author tombstones own post — any time, no edit window) | 200 with the tombstoned row (`body=""`, `redactedAt` populated, `redactedReason='author_deleted'` default). The row STAYS in the table; only the `redacted_*` triple changed. | allow + outcome=`redacted` on `audit.write_attempts` (same tx as the UPDATE) | M4 | `TestKudos_AuthorTombstonesOwnPost` + `TestKudos_AuditRowCounts` (DELETE arm) |
| L1 | team_kudos_write | DELETE /api/teams/{L1.id}/kudos/{KP-L1-B} (lead moderates a team member's post) | 200 with `redactedReason='lead_moderated'` default. Lead's moderation rationale is NOT surfaced on the thread per §6.5 — only the canonical reason category lands on the wire. | allow + outcome=`redacted` | M4 | `TestKudos_LeadTombstonesMemberPost` |
| B | team_kudos_write | DELETE /api/teams/{L1.id}/kudos/{KP-L1-A} (sibling contractor tries to tombstone A's post) | 403 forbidden with `{"code":"forbidden","message":"Only the author or the team lead can remove a kudos."}` — the ONLY 403 case in M4.1; every other deny class returns 404 to keep the cross-team probe surface uniform | deny audit (best-effort write_attempts row with `decision='deny_no_grant'`) | M4 | `TestKudos_OtherContractorTombstone_403` |
| C | team_kudos_write | DELETE /api/teams/{L1.id}/kudos/{KP-L1-A} (cross-team contractor) | uniform_not_found — cross-team membership probe fails BEFORE the post is loaded | deny audit | M4 | `TestKudos_CrossTeamTombstone_404` |
| Any | (n/a) | direct SQL `DELETE FROM team_kudos_posts` via app role | `ERROR: permission denied` — app role has `SELECT, INSERT, UPDATE` only; `REVOKE DELETE` is enforced at the GRANT layer. RLS has no DELETE policy either (two-layer defense). | n/a | M4 | structural — covered by the `TestKudos_NoSQLDelete` assertion that a tombstoned row is still present in `team_kudos_posts` (the row count stays at 1) |
| Any | team_kudos_write | UPDATE `team_kudos_posts.body` via the API (PATCH route) | 405 / route-not-registered — there is NO PATCH route in `internal/api/server.go`. A2 forward-compat: the column `edited_at` stays NULL across every v1 write. | n/a (route doesn't exist) | M4 | `TestKudos_StaticTripwire_NoPATCHRoute` + `TestKudos_EditedAtNeverSet` (asserts `COUNT(*) FROM team_kudos_posts WHERE edited_at IS NOT NULL = 0` after every v1 write) |
| Any | (DB-level) | direct SQL UPDATE that mutates body / `mentioned_person_id` / `team_id` / `author_id` / `created_at` | `M4.1 A2: team_kudos_posts.<field> is immutable; v1 supports tombstone-only UPDATE` (PL/pgSQL RAISE EXCEPTION from the BEFORE-UPDATE trigger) | n/a | M4 | `TestM4TeamKudosSchema/trigger rejects body update` (and 4 sibling sub-tests for the other immutable columns + the `edited_at IS NOT NULL` pin) |
| L1 (or any lead) | bio_write (M4.2 path, NOT a new M4.1 purpose) | PATCH /api/me/profile with `team_name='Pod Apollo'` | 200 — the only writer of `person_profiles.team_name` is the lead's own M4.2 `PATCH /api/me/profile`. M4.1 introduces NO new write route for team rename. | (no audit row; M4.2 self-writes are unaudited in v1 per M4.2 A5) | M4 | `TestTeam_TeamNameFallbackAndCustom` (covers both fallback + custom round-trip) |

### Source Lifecycle (M2.3 / M2.4)

| Viewer | Purpose | Operation | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| L1 | manual_coaching_note | attach link source to N-shared-A | created | allow + outcome=created on `sources` | M2 | `TestAttachSource_LinkByAuthor` |
| L1 | manual_coaching_note | attach excerpt source to N-shared-A | created | allow (body encrypted at rest) | M2 | `TestAttachSource_ExcerptByAuthor_EncryptedAtRest` |
| L2 | manual_coaching_note | attach source to N-shared-A (not author) | uniform_not_found | deny_no_grant | M2 | `TestAttachSource_NonAuthorDenied` |
| L1 | manual_coaching_note | attach source with kind/columns mismatch | 400 (invalid_input) | (no audit; service-level validate) | M2 | `TestAttachSource_InvalidKindShape` (5 sub-cases) |
| P | note_redact | redact S-link-A | resolved_redacted | allow + outcome=redacted on `sources` (record_type=source) | M2 | `TestSourceRedact_PolicyOwnerSucceeds` |
| L1 | note_redact | redact S-link-A (lead, not policy_owner) | uniform_not_found | deny_policy_review_required | M2 | `TestSourceRedact_LeadCannot` + `TestRedactSource_LeadDenied` |
| P | note_redact | redact S-redacted-A (already redacted) | uniform_not_found | deny_policy_review_required | M2 | `TestSourceRedact_AlreadyRedactedIs404` |
| P | note_redact | redact non-existent source id | uniform_not_found | deny_no_grant | M2 | `TestSourceRedact_NonexistentSourceIs404` |
| P | note_redact | redact S-link-A — parent note unaffected | (parent timeline_entry.redacted_at remains NULL) | n/a | M2 | `TestRedactSource_IndependentOfParentNote` |

### Account Invites + Email Deliveries (M5.1) — Read Visibility

Account-invite reads come in three audit shapes:

1. **Authenticated invite list / detail** — `account_invite_create`
   purpose (we reuse the create purpose for read-side audit binding
   in v1; a dedicated `account_invite_view` purpose is reserved for
   a future slice if we need separate read attribution).
2. **Public `/invite/{token}` landing** — unauthenticated; the
   handler uses `invites_lookup_by_token_digest` (SECURITY DEFINER)
   to read the row's lifecycle state ONLY, without exposing the
   email, the inviter, or any other PII. Every non-Pending state
   collapses to a byte-identical neutral page.
3. **Email-deliveries log** — `email_deliveries_view` purpose
   (admin / policy_owner) OR sender self-view (sent_by matches
   actor).

| Viewer | Purpose | Record | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| E | account_invite_create | GET /api/invites (full list) | read (every visible invite) | (no per-row audit; list shape mirrors M3.2a invitation list — see edge case) | M5.1 | `TestInviteAPI_LeadInvitesContractor_201` (covers list shape after a create); structural for the broader-than-own-team admin case |
| L1cap | account_invite_create | GET /api/invites | read | (no per-row audit) | M5.1 | structural — `m5_actor_has_active_capability` short-circuits the RLS USING |
| L1 | account_invite_create | GET /api/invites (own pending) | read (only invites where inviter_id=L1.id) | (no per-row audit) | M5.1 | structural — RLS USING `inviter_id::text = actor_id` branch |
| A | account_invite_create | GET /api/invites | empty list — RLS filters out every row (contractor is not admin / not invite_manager / not inviter) | (no audit) | M5.1 | structural |
| Invitee | (n/a) | GET /api/invites/{ownInviteID} after claim | read (own row only; AI-claimed-style) | (no audit) | M5.1 | structural — RLS USING `invitee_person_id::text = actor_id AND status='claimed'` branch |
| (unauth) | (n/a) | GET /invite/{token} for AI-pending-NewC-L1 | 302 → /auth/login?return_to=/dashboard/profile | (no audit; structured log line w/ `/invite/[redacted]`) | M5.1 | `TestInviteAPI_PublicLanding_PendingRedirects` |
| (unauth) | (n/a) | GET /invite/{token} for AI-revoked / AI-claimed / AI-expired / malformed | 200 HTML neutral "no longer available" page — byte-identical across all four cases | (no audit) | M5.1 | `TestInviteAPI_PublicLanding_MalformedToken_NeutralBody` + service-level `TestInvites_Landing_Revoked_Neutral` + `TestInvites_Landing_Malformed_Neutral` |
| (unauth) | (n/a) | GET /invite/{token} sets `seen_at` on first view of a Pending invite | seen_at populated once; subsequent views idempotent (the SECURITY DEFINER helper's UPDATE is gated on `seen_at IS NULL AND status='pending'`) | (no audit) | M5.1 | `TestInvites_Landing_PendingMarksSeen` |
| E | email_deliveries_view | GET /api/email-deliveries?inviteId=AI-pending-NewC-L1 | read (every delivery on that invite) | (no per-row audit; one audit pair per fetch is the design §8.2 contract — see edge case) | M5.1 | (slice F reserved; the API surface is the inviter-self-view today, listed below) |
| P | email_deliveries_view | GET /api/email-deliveries?inviteId=… | read (same as admin, scoped to the purpose) | (no per-row audit) | M5.1 | (slice F reserved; SAR-side packet is **Later**) |
| L1 | (sender self-view) | reads ED-sent-AI-NewC-L1 / ED-failed-AI-NewLead via the invite-detail surface's `delivery` block | read | (no per-row audit; the delivery row is co-returned with the invite list) | M5.1 | `TestInvites_*` family of service tests asserts `LatestDelivery` populates on the lead's own invites |
| A | email_deliveries_view | GET /api/email-deliveries | uniform_not_found (no admin / policy_owner role; no sent_by match) | (no audit) | M5.1 | structural — RLS USING branches both fail |

### Bulk Pulse Send (M5.1) — Read Visibility

The bulk pulse path adds one read surface — `GET /api/pulse/templates`
— for the modal dropdown. The bulk-send response carries
`batchId` (= the audit `request_id`) but no DB row joins on it
yet (design §7.3). The authenticated `/pulse/{token}` landing
adds two render variants over the existing M3.2a public form.

| Viewer | Purpose | Record | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| L1 | (n/a) | GET /api/pulse/templates | 200 with active templates (Weekly + Event reflection seeded by migration 020) | (no audit; metadata-only read of the seeded template registry) | M5.1 | `TestBulkPulse_PulseTemplatesList` |
| (unauth) | pulse_submit | GET /pulse/{validToken} — anonymous landing | renders the M3.2a public responder form (unchanged) | (no audit) | M5.1 | `TestPulseLanding_UnauthenticatedRendersForm` |
| Invitee | pulse_submit | GET /pulse/{validToken} signed in as the invited contractor | renders the form PLUS a "Posting as <name>" banner; submit URL unchanged | (no audit) | M5.1 | `TestPulseLanding_AuthenticatedAsInviteeShowsBanner` |
| Non-invitee | (n/a) | GET /pulse/{validToken} signed in as a different person | 200 HTML neutral "this link is for a different account" page — INVITEE NAME NOT LEAKED; offers Sign-out + Continue-as-<actor> links | (no audit) | M5.1 | `TestPulseLanding_AuthenticatedAsDifferentActorShowsNeutral` |
| Non-invitee | (n/a) | POST /pulse/{anyToken} signed in as a different person | token still authoritative; the responder pool does NOT consult the session cookie. POST collapses to the same uniform invalid-link page when the token doesn't resolve. | n/a | M5.1 | `TestPulseLanding_WrongActorPOSTRejectsOnInvalidToken` |

### Account Invites + Email Deliveries (M5.1) — Write Authorization

Three write surfaces: `POST /api/invites` (create), `POST
/api/invites/{id}/revoke`, and `POST /api/invites/{id}/email-retry`.
The retry path is **mandatory in v1** per design §0 A2; it
replaces the prior invite (revoke + new row in one tx) so a fresh
token can be mailed without ever persisting raw tokens.

| Viewer | Purpose | Operation | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| E   | account_invite_create | POST /api/invites with `role=lead`, no leadId | 201 with AI-pending-NewLead; delivery=sent (or failed; the row persists either way per A2) | allow + outcome=`created` on `audit.write_attempts`, `record_type='account_invite'`, `record_id=invite.id` | M5.1 | `TestInvites_AdminInvitesLead_Succeeds` |
| E   | account_invite_create | POST /api/invites with `role=contractor`, leadId=L1.id | 201 with a new contractor under L1's team | allow + created | M5.1 | structural — admin branch covered by `TestInvites_AdminInvitesLead_Succeeds` |
| L1cap | account_invite_create | POST /api/invites with `role=lead` | 201 — invite_manager branch | allow + created | M5.1 | `TestInvites_InviteManagerLead_InvitesLead_Succeeds` |
| L1  | account_invite_create | POST /api/invites with `role=contractor`, leadId=L1.id | 201 with AI-pending-NewC-L1 | allow + created | M5.1 | `TestInvites_LeadInvitesOwnContractor_Succeeds` + `TestInviteAPI_LeadInvitesContractor_201` |
| L1  | account_invite_create | POST /api/invites with `role=contractor`, leadId=L2.id (cross-team) | uniform_not_found | RLS denial maps to `ErrUniformNotFound` (the `account_invites_insert` policy's lead branch requires `relationship.lead_id=actor`) | M5.1 | `TestInvites_LeadCannotInviteUnderOtherLead` + `TestInviteAPI_LeadInvitesInOtherTeam_404` |
| L1  | account_invite_create | POST /api/invites with `role=lead` (no capability) | uniform_not_found | RLS denial — `account_invites_insert` admin/cap branch fails AND the lead branch requires `role=contractor` | M5.1 | `TestInvites_LeadWithoutCapabilityCannotInviteLead` |
| A   | account_invite_create | POST /api/invites (any role) | uniform_not_found | RLS — no contractor branch on `account_invites_insert` | M5.1 | structural — RLS WITH CHECK fails for any contractor inviter_id |
| any | account_invite_create | POST /api/invites with `email=stranger@gmail.com` | 400 invalid_input — service-level shape check before the DB CHECK (`ai_email_at_offsite`) | (no audit; rejected at the service boundary) | M5.1 | `TestInvites_NonOffsiteEmailRejected` + `TestInviteAPI_NonOffsiteEmail_400` |
| L1  | account_invite_create | POST /api/invites for an email that ALREADY has a pending invite | 409 `{"code":"invite_pending"}` | (no audit) | M5.1 | `TestInvites_DuplicatePending_Conflict` |
| L1  | account_invite_create | POST /api/invites for an email of an ALREADY active person | 409 `{"code":"already_exists"}` | (no audit) | M5.1 | `TestInvites_ActivePersonConflict` |
| L1  | account_invite_create | POST /api/invites when Mailer.Send fails AFTER the tx commits (A2) | 201 — invite row PERSISTS; response carries `delivery.status='failed'` + `provider_response` | allow + created (the invite-create audit row is independent of the mail outcome) | M5.1 | `TestInvites_MailerFailure_KeepsInvitePersistent` |
| L1  | account_invite_create | POST /api/invites/{AI-pending-NewC-L1}/email-retry | 201 with a NEW invite id; prior moves to `status='revoked'` with `revoked_reason='superseded_by_resend'`. New token; new email send. | one `audit.write_attempts` row, purpose=`account_invite_create`, detail=`email_retry: replaces <prior_id>` | M5.1 | `TestInvites_EmailRetry_ReplacesPriorAndRevokes` + `TestInviteAPI_RevokeAndRetry` |
| L1  | account_invite_revoke | POST /api/invites/{id}/revoke (own pending invite) | 204 No Content | allow + outcome=`created` on `audit.write_attempts`, purpose=`account_invite_revoke`, detail=reason | M5.1 | `TestInvites_Revoke_MovesToRevoked` + `TestInviteAPI_RevokeAndRetry` |
| L2  | account_invite_revoke | POST /api/invites/{L1's invite}/revoke | uniform_not_found — RLS USING refuses (the actor is not admin/cap, not inviter, not invitee) | (no audit) | M5.1 | structural — `account_invites_update` policy USING branches |
| A   | account_invite_revoke | POST /api/invites/{any id}/revoke | uniform_not_found | (no audit) | M5.1 | structural |

### OAuth Callback Pending-Invite Claim (M5.1 A1) — Write Authorization

The claim branch is the third resolution branch in `auth.resolveIdentity`,
attempted ONLY when `LookupBySubject` AND `LinkByEmail` both miss.
Triggered by `api.Server.WithInvites` wiring; tests that don't
wire the hook fall through to the original neutral
`ErrIdentityNotLinked` deny.

| Viewer | Purpose | Operation | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| (Google SSO callback) | account_invite_claim | claims.Email matches AI-pending-NewC-L1.invite_email; status='pending' AND not expired | session created; `auth_active` flipped true; `account_invites.status='claimed'`; one new `person_identities` row | allow + outcome=`created` on `audit.write_attempts`, purpose=`account_invite_claim`, `record_id=invite.id`, `subject_person_id=invitee.id` | M5.1 | `TestInvites_ClaimPending_MatchSucceeds` |
| (Google SSO callback) | account_invite_claim | claims.Email does NOT match any pending invite | ErrIdentityNotLinked (neutral deny — same shape as M1's unrecognized-email rejection) | (no audit; the lookup probe doesn't write) | M5.1 | `TestInvites_ClaimPending_NoMatch_Refused` |
| (Google SSO callback) | account_invite_claim | claims.Email matches AI-revoked | ErrIdentityNotLinked — the lookup probe filters to `status='pending'` only | (no audit) | M5.1 | `TestInvites_ClaimPending_Revoked_Refused` |
| (Google SSO callback) | (normal LinkByEmail) | claims.Email matches an existing `auth_active=true` people row without a Google identity | session created via the existing branch (UNCHANGED from M1) — does NOT touch the invite branch | (no audit) | M5.1 | `TestResolveIdentity_LinkByEmail_FiresWhenSubjectMisses` |
| (Google SSO callback) | (no branch matches) | claims.Email matches an `auth_active=false` row that has NO pending invite | ErrIdentityNotLinked — the original LinkByEmail branch refuses (`auth_active=true` required); the claim branch refuses (no pending row) | (no audit) | M5.1 | structural — `TestInvites_ClaimPending_NoMatch_Refused` covers the no-invite case |

### Team Bulk Pulse Send (M5.1) — Write Authorization

Lead-only bulk pulse fan-out. Recipients are resolved by scope
(`one` / `selected` / `all`); each per-recipient call runs as
its own pulse-tx (preserving M3.2a's abort-on-mailer-failure-
inside-tx contract per §7.4); per-recipient failures aggregate
into the response's `failed[]` array without aborting the rest
of the loop. The handler binds the outer batchId as
`app.request_id` on every per-recipient tx so the audit chain
can join the N invitations later (no DB row joins on it yet —
batch identity is observational, design §7.3).

| Viewer | Purpose | Operation | External | Audit | Scope | Test Coverage |
|---|---|---|---|---|---|---|
| L1  | pulse_send | POST /api/teams/{L1.id}/pulses with `scope=one, recipientIds=[A]` | 200 with `sent[1]`, `failed[]=[]`, `batchId` | one `pulse_invitations` row inserted by the inner `CreateInvitation`; no `audit.write_attempts` (pulse_invitations is the audit unit, mirroring M3.2a) | M5.1 | `TestBulkPulse_LeadSendsOneRecipient` |
| L1  | pulse_send | POST with `scope=selected, recipientIds=[A,B,A]` (duplicates) | 200 with `sent[2]` (deduped); `failed[]=[]` | two pulse_invitations rows | M5.1 | `TestBulkPulse_LeadSendsSelectedRecipients` |
| L1  | pulse_send | POST with `scope=all` | 200 with `sent[N]` where N is the count of active contractors under L1 | N pulse_invitations rows | M5.1 | `TestBulkPulse_LeadSendsToAllScope` |
| L1  | pulse_send | POST with `scope=selected, recipientIds=[]` | 400 invalid_input — scope=selected requires at least one id | (none) | M5.1 | `TestBulkPulse_SelectedEmpty_400` |
| L1  | pulse_send | POST with `scope=selected, recipientIds=[A, C-stranger]` | 400 invalid_input — the lead already knows the team boundary so we DO leak "this id is not in your team" (design §7.2) | (none) | M5.1 | `TestBulkPulse_SelectedNonMember_400` |
| L1  | pulse_send | POST with `scope=one, recipientIds=[C-stranger]` | uniform_not_found — scope=one with a non-member is the cross-team probe class | (none) | M5.1 | `TestBulkPulse_OneNonMember_404` |
| L1  | pulse_send | POST with `scope=one, recipientIds=[A, B]` (too many ids for scope=one) | 400 invalid_input | (none) | M5.1 | `TestBulkPulse_OneMultipleIds_400` |
| L2  | pulse_send | POST /api/teams/{L1.id}/pulses (cross-team) | uniform_not_found — handler refuses BEFORE recipient resolution (`actor.PersonID != teamID`) | (none) | M5.1 | `TestBulkPulse_NonLeadActor_404` |
| A   | pulse_send | POST /api/teams/{anyTeam}/pulses | uniform_not_found — contractor cannot be the lead of any team | (none) | M5.1 | `TestBulkPulse_ContractorActor_404` |
| E   | pulse_send | POST /api/teams/{anyTeam}/pulses | uniform_not_found — §7.6 binding: bulk send is lead-only; admins do NOT get a team-page affordance | (none) | M5.1 | structural — admin's actor.PersonID is never any team's lead identity |
| L1  | pulse_send | POST with `scope=one` + an event_based template + MISSING event fields | 200 with `sent[]=[]`, `failed[]=[{reason:invalid_input}]` — per-recipient validation surfaces through the failed array, NOT a top-level 400 (the bulk shape aggregates per-recipient outcomes per §7.4) | (no audit; the inner CreateInvitation rejects before any DB write) | M5.1 | `TestBulkPulse_EventTemplateWithoutEventFields_HasFailedEntry` |
| L1  | pulse_send | POST with `scope=selected` containing a contractor whose relationship.ended_at IS NOT NULL | 400 invalid_input — the membership probe respects ended_at; ended relationships are treated as non-members | (none) | M5.1 | `TestBulkPulse_PerRecipientFailureDoesNotAbortOthers` |

## Edge Cases Called Out

- **Historical grants persist (L1 ↔ N-historical-D):** visibility_grants record the assignment at the time the record was created; reassignment doesn't retroactively revoke prior leads' read access to their own coaching history. Test: L1 still reads D's notes after D departs.
- **`uniform_not_found` is byte-identical across deny reasons:** L2 reading N-private-A and E without break-glass reading N-private-A return the same external shape. Audit decision differs. Test: response bodies are byte-identical.
- **Break-glass is a purpose, not a role:** E without `admin_break_glass` + justification gets `uniform_not_found` on content. Same E with `admin_break_glass` + justification gets `read` with `allow_break_glass` audit and review-required flag.
- **Break-glass does not imply write access:** E with break-glass attempting to create or redact returns `denied` with `deny_break_glass_read_only`. Reads only.
- **Lead cannot redact directly:** L1 attempting `note_redact` returns `denied` with `deny_policy_review_required`. Redaction is policy_owner only.
- **Consent revocation invalidates new reads of pre-revocation data:** B's note N-shared-B exists from before consent revocation. New reads return `uniform_not_found` with `deny_consent_missing`. Record itself is not deleted; redaction is a separate policy decision.
- **Departed contractor self-read via app fails closed:** D directly hitting the API gets `deny_inactive_auth`. SAR token path is separate and Later.
- **Redacted records remain visible-as-redacted to authorized viewers:** preserves timeline continuity. Unauthorized viewers get `uniform_not_found`, indistinguishable from a record that never existed.
- **Audit rows are not timeline records:** `timeline_view` on AUD-A returns `deny_purpose_invalid_for_kind`. Admin audit access requires `audit_review` purpose. Subject audit-view (Later) returns `read_limited` filtered per multi-axis transparency policy.
- **(M2.2a) Reviewer cannot resolve own request:** policy_owner who submitted a request can't approve or reject it. Enforced in the service-layer decider AND a DB-level `WITH CHECK` on `redaction_request_resolutions`. Surfaces externally as uniform 404 — no "you submitted this" leak.
- **(M2.2c) Resolution category required:** approve/reject without `resolutionCategory` is rejected at the API boundary with 400. The DB enum is the final guard for invalid values.
- **(M2.3) Source visibility bounded by parent:** RLS on `sources` re-enters `timeline_entries` via `EXISTS`. No new visibility surface — sources are exactly as visible as their parent note.
- **(M2.3, refined in M2.6) Link URLs never leak to the DOM of an unauthorized actor:** `GET /api/sources/{id}` deliberately omits the URL for `kind=link`. `GET /api/sources/{id}/open` is the only authorized path to the URL; it audits first, then **renders an internal HTML interstitial** (not a 302). The interstitial shows the destination to the authorized actor and offers a Continue anchor with `rel="noreferrer noopener"`. Hardening headers on the interstitial: `Cache-Control: no-store`, `Referrer-Policy: no-referrer`, `X-Frame-Options: DENY`. Unauthorized / redacted / non-http(s)-scheme actors get a uniform 404 with NO interstitial body and NO destination leak.
- **(M2.3) Encryption is consistent across content surfaces:** coaching note bodies, redaction justifications, resolution notes, and source excerpt/observation bodies all use the same `HR_COACHING_NOTE_KEY` via pgcrypto. Per-purpose subkeys are on the post-M2 hardening list.
- **(M2.4) policy_owner timeline_entries SELECT under `source_view`:** migration 016 broadens the policy_owner SELECT policy on `timeline_entries` to match `purpose=source_view` (in addition to `note_redact`) so the source-detail endpoint works for policy_owners through the same `ReadSource` code path leads use. The role check (auth_active + role='policy_owner') is unchanged — the purpose set is just broader. Audit rows still record `purpose=source_view` for the read, which keeps the audit trail honest about what was actually being done.
- **(M2.4) Source redaction is independent of parent note redaction:** redacting a source via `POST /api/sources/{id}/redact` does NOT redact the parent timeline_entry, and vice-versa. The two columns are separate; the redacted source becomes a tombstone chip on the lead's timeline while the parent note continues to render normally.
- **(M3.1a) Meetings are not coaching notes:** Fireflies-derived meeting records live in their own table (`meeting_records`) with their own RLS and audit shape. They never appear in `timeline_entries`. Rule Zero: a Fireflies-ingested meeting can never be confused with a human-authored coaching note. The UI renders them in a visually distinct "Meeting intelligence" section above the timeline.
- **(M3.1a) Meeting ingest has no human actor:** the sync runs as a seeded `service` principal (`role='service'`, deterministic UUID). It cannot be re-used for human-facing flows: the `fireflies_ingest` purpose is only accepted under `actor.role='service'` (RLS WITH CHECK). The service identity has no email, no SSO link, and no session.
- **(M3.1a) Ingest is not per-row audited; sync is observable instead:** writes to `meeting_records` and `meeting_participants` do not currently land an `audit.write_attempts` row per meeting — the rationale is that the sync is a batch, idempotent, service-owned process whose canonical record is the structured log (`fireflies_sync_started`, `fireflies_sync_page`, `fireflies_sync_meeting`, `fireflies_sync_completed`) emitted on every run. The lead-facing reads (`GET /api/meetings/{id}` and `/open`) are per-call audited via the same two-event model as coaching notes. Per-meeting ingest audit is a future hardening item (logged in `docs/M3.0-fireflies-design.md` open follow-ups).
- **(M3.1a) Meeting → contractor mapping is verified-email-only:** participants are matched against `people.email` (case-insensitive). No fuzzy name matching. A meeting with multiple contractor matches becomes `mapping_status=ambiguous`, subject_person_id NULL. A meeting with zero contractor matches becomes `mapping_status=unmatched`. Both states are invisible to leads under `meeting_view`; only `policy_owner` under `meeting_intake_review` can SELECT them. The intake-review UI is deferred.
- **(M3.1a) Lead visibility derives from active relationships, not per-meeting grants:** unlike coaching notes (which use per-record `visibility_grants`), meeting RLS joins against `relationships` (lead_id, contractor_id, ended_at IS NULL). When a relationship ends, the lead immediately stops seeing the contractor's meetings — historical visibility is NOT preserved across relationship transitions. (This is a deliberate divergence from coaching-note semantics; lifetime of meeting visibility is shorter because the data is ingested metadata, not authored content.)
- **(M3.1a) Meeting "open in Fireflies" mirrors the M2.6 source-interstitial pattern:** `GET /api/meetings/{id}/open` audits via `meetings.ReadMeeting`, then renders an internal HTML page (not a 302) with `rel="noreferrer noopener"` on the Continue anchor and the same hardening headers (`Cache-Control: no-store`, `Referrer-Policy: no-referrer`, `X-Frame-Options: DENY`). Unauthorized actors get a uniform 404 with no Fireflies URL in the body.
- **(M3.1a) The AI-content gate does NOT apply to M3.1a:** the M3.0a provider-posture CI check (`m3_posture_check`) is gated on `M3_AI_ENABLED=true`. M3.1a copies no AI-derived content; the gate is correctly a no-op for this slice. M3.1b will turn the gate on when summaries + action items land.
- **(M3.2a) Pulse responses are NOT coaching notes.** They live in their own tables (`pulse_invitations`, `pulse_responses`) with their own RLS shape, their own purposes, their own audit pattern. They never appear in `timeline_entries`. Free text is visible to the assigned lead as contractor-submitted text only — never converted into a score, sentiment, risk label, tone classification, or hidden coaching conclusion (design v1.1 Amendment 1). The UI renders them in a "Pulse" section visually distinct from both the meeting intelligence surface and the coaching timeline.
- **(M3.2a) Pulse tokens are URL-path bearer credentials and require explicit log redaction.** `r.URL.Path` for `/pulse/{token}` contains the raw token; without `auth.RedactSensitivePath` (added in M3.2a.5), every contractor token would land in structured request logs and panic-recovery logs the moment a `/pulse/{token}` hit happens. Both the request-log middleware and the API panic-recovery handler route `r.URL.Path` through the scrubber. The scrubber is registry-driven (`sensitivePathPrefixes`) so future bearer-token URL surfaces only need a single new entry. Tripwire tests: `TestRedactSensitivePath`, `TestRequestLogMiddleware_RedactsPulseToken`, `TestPulse_RequestLogRedactsToken`.
- **(M3.2a) Production NEVER returns the contractor `previewUrl` via the API.** `Server.pulsePreviewURLAllowed()` is double-gated: HR_ENV must not be production/prod, AND the configured Mailer must satisfy `AllowsPreviewURL()`. The ConsoleMailer reports true (dev-only delivery channel); the future SMTPMailer will report false. Production deploys therefore omit `previewUrl` from the API response under ALL configurations. A misconfigured Mailer cannot leak the URL: the env gate is the floor. Tripwire test: `TestPulse_PreviewURLAllowedHelper`.
- **(M3.2a) Public pulse pages set conservative headers on every response — allow OR deny.** `Cache-Control: no-store`, `Referrer-Policy: no-referrer`, `X-Frame-Options: DENY`, `Content-Security-Policy: default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'`. No inline JS. No external loads. Uniform invalid-link copy across unknown / expired / consumed / redacted token states — there is no oracle that would let a probe distinguish "this token WAS valid" from "this token never existed."
- **(M3.2a) Single-use tokens (Amendment 2).** Submit consumes the token by flipping `pulse_invitations.responded_at` + `status='responded'` in the same transaction as the response inserts. The responder SELECT policy USING was deliberately widened to match the post-submit state too (PG requires the post-update row to remain visible), so the substantive single-use guarantee lives at the service-layer WHERE clause (`WHERE token_hash = $1 AND responded_at IS NULL AND status = 'sent' FOR UPDATE NOWAIT`). Any future multi-use / edit-until-expiry behaviour requires a separate written design amendment — it is NOT a configuration flag.
- **(M3.2a) Free-text bodies encrypted at rest via pgcrypto; same key as coaching notes for MVP.** `pulse_responses.value_encrypted` is populated via `pgp_sym_encrypt(:plaintext, :key)` using `HR_COACHING_NOTE_KEY`. The lead reads a single body via `GET /api/pulse/responses/{id}` under `purpose=pulse_view_content` — audited via `audit.ReadRecord` with record_type='pulse_response'. Per-purpose subkeys remain on the post-M2 hardening list (same item M3.0 logged).
- **(M3.2a) Descriptive metrics only (Amendment 4 tripwire).** The `/api/contractors/{id}/pulse` JSON shape has an EXHAUSTIVE field list: `latestAverageRating`, `responseRate`, `trendSeries`, `latestFreeText`, `eventFeedback`. Adding any field whose semantics cross into evaluation (health score, performance label, risk tag, sentiment, rank, percentile, benchmark, cohort average) requires a separate amendment AND fails the tripwire test `TestPulse_LeadOnAssignedContractor_HappyPathMetrics`, which asserts both the allowed key set AND the absence of every forbidden substring.
- **(M3.2a) Event-based invitations require both `event_label` and `event_date` (Amendment 5).** Enforced at the service-input layer AND by a DB-level CHECK on `pulse_invitations`. Non-event cadences must have both fields NULL. No calendar / external-event integration in MVP — the lead types both fields.
- **(M3.2a) Non-response is participation data, not performance data.** The contractor-facing email copy includes: "You can ignore this email if you don't want to respond. Nothing in our system flags non-response." This is binding on the product: response rate appears as a participation indicator (`X/Y`), never as a percentage with a colour-banded threshold, never as a "trending down" arrow, never weighted into any future score.
- **(M3.4.1 Stage 4) Lead prep is a draft, not an HR record.** The persisted artifact lives in `meeting_call_reviews` — a NEW table, NOT `timeline_entries`. The Rule Zero invariant from M3.2a applies: a generated review can never be confused with a human-authored coaching note. The UI renders the panel with a `7-day window` pill + a `Generated by <provider> · <model_id> · expires in N days` provenance footer (M3.4 v1.2 §3 binding). Promoting any span of the review into a coaching note happens via the existing M2.3 composer path under the lead's authorship — the staging `Use in note` button caps each excerpt at 200 chars and surfaces the same locked nudge as transcript / summary staging ("Review and rewrite in your own words before saving"). No auto-save, no "promote to note" shortcut.
- **(M3.4.1 Stage 4) Both posture gates required.** The lead-prep endpoints refuse with uniform 404 unless BOTH `M3_POSTURE_FIREFLIES_*` AND `M3_POSTURE_LLM_*` env vars are set AND both vendor clients are wired at boot (`HR_FIREFLIES_API_KEY` AND `KIMI_API_KEY`). A deploy that signed only the Fireflies posture lights up Stages 2 + 3 but NOT Stage 4. A deploy that wired only the LLM client but didn't sign the LLM posture refuses Stage 4 the same way. Either-but-not-both is the SAME refusal shape as both-missing; no oracle.
- **(M3.4.1 Stage 4) Locked-label contract is pinned at four layers.** The six review categories (`client_signals`, `wins_to_reinforce`, `follow_up_questions`, `possible_friction`, `unanswered_items`, `next_1_1_prompts`) are encoded as (a) the service-side `LeadPrepLockedLabels` constant + JSON struct tags; (b) the Go API response struct's static JSON keys (`meetingLeadPrepResponse`); (c) the JS panel renderer's `LEAD_PREP_LOCKED_LABELS` array, frozen client-side constant; (d) a static-file tripwire (`TestMeetings_LeadPrep_StaticFiles_LockedLabels`) asserting the JS constant is EXACTLY the six service-layer labels in EXACTLY the expected order. Adding a seventh category or renaming one requires coordinated changes across all four layers; any drift fails the tripwire.
- **(M3.4.1 Stage 4) Banned-vocabulary contract is service-side AND surface-side.** The service-side validator (`ParseAndValidateLeadPrep`) does a whole-word case-insensitive scan for `sentiment`, `score`, `risk`, `ranking`, `performance`, `evaluation`, `negatives` in the model response and rejects the ENTIRE response on any match (no per-item dropping — the model failed to produce coachable output, so the lead retries). The static-file tripwire (`TestMeetings_LeadPrep_StaticFiles_NoBannedVocabInUI`) strips HTML/JS comments from the lead-prep section then scans for the same seven tokens — catches a UI label drift that the JSON-shape tripwire can't see. Comments documenting WHY each word is banned are allowed (they're stripped before the scan); bare occurrences anywhere user-visible fail.
- **(M3.4.1 Stage 4) Encryption-at-rest reuses HR_COACHING_NOTE_KEY.** The persisted body (JSON-serialized validated review) is pgcrypto-`pgp_sym_encrypt`-ed at the service layer using `HR_COACHING_NOTE_KEY` — the SAME key that protects coaching note bodies (M1) and pulse free-text bodies (M3.2a). One key, three encrypted surfaces. Per-purpose subkeys remain on the post-M2 hardening list (same item M3.0 logged). The migration role can SELECT + UPDATE encrypted rows for ops + test-fixture mutations (e.g. backdating `expires_at`) but NOT decrypt the body — `pgp_sym_decrypt` lives in the service layer with the key.
- **(M3.4.1 Stage 4) Expiry is a calendar window, not a status value.** `expires_at` is the SOLE source of truth for the TTL. There is NO `status='expired'` value and NO sweeper job. The read path filters `WHERE status='ready' AND expires_at > NOW()`; expired rows become structurally invisible. Status remains `'ready'` even past the TTL boundary so a future analytics surface that needs to count "leads who generated prep" can do so without joining against a derived expiry flag. Future M3.4.6 may add a sweeper if needed.
- **(M4.3 A1) Feature flag is a kill switch, not a dark-launch gate.** `M4_CLIENTS_ENABLED` defaults ON for every deploy that doesn't explicitly set it to a case-insensitive "false". The historical dark-by-default behavior shipped in commits A–F and was inverted in commit G after end-to-end smoke acceptance. Setting `M4_CLIENTS_ENABLED=false` returns the same uniform-404 envelope every M4.3 route emitted under the original dark mode; SPA nav probes (lead `wireClientsTabNav`, contractor `wireContractorClientsTabNav`) interpret the 404 as "hide the link" and have since C/E. Tests: `TestM4Clients_FlagGate_DefaultOn`, `TestM4Clients_FlagGate_ExplicitFalseDisables`, `TestM4Clients_FlagGate_CaseInsensitive`.
- **(M4.3 A2) Contractor commercial visibility is total, not partial.** Once a contractor is assigned to a sent/accepted event, they see plan_type, original estimated_headcount, rate_per_person_cents, original_total_cents, current_projected_total_cents, signed_delta_cents, current_headcount_value, current_headcount_source, AND the full immutable ledger. This is deliberate per the M4.3 design: contractors need invoice clarity, and the rate/total disclosure is the price of asking them to bill against the event.
- **(M4.3 A3) Draft offers and cancelled events are STRUCTURALLY invisible to contractors.** The `m4_event_visible_to_contractor` SECURITY DEFINER helper requires `offer.status IN ('sent','accepted')` AND `event.status != 'cancelled'`. RLS uses the helper, so a draft-only event with an active assignment yields zero rows for the contractor — not "row visible but offer fields nulled". The contractor cannot distinguish "no such event" from "draft only" or "cancelled"; A9 uniform deny holds at the row level.
- **(M4.3 A4) Offer snapshot immutability is enforced at three layers.** (1) The service-level `SendOffer` refuses to transition a non-draft offer (returns `ErrOfferStateInvalid` → 409 OFFER_FROZEN). (2) The `offers_snapshot_immutable_trigger` BEFORE UPDATE trigger raises `M4.3 A4: <field> is immutable after offer leaves draft` if any caller bypasses the service and mutates plan_type / hc / rate / total / currency / notes / client_contact_id on a non-draft row. (3) The `total_matches_components` DB CHECK pins the arithmetic invariant `original_total_cents = estimated_headcount * rate_per_person_cents` — the row cannot lie about its own math regardless of which layer wrote it. Test: `TestM4ClientsSchema/A4 snapshot trigger rejects mutation of frozen fields`.
- **(M4.3 A5) Money is integer cents end to end.** No float operations anywhere in the M4.3 stack — offer storage, ledger storage, invoice-helper math, and wire-shape projections all carry integer cents. The service-level `safeMultiplyCents` helper rejects hc × rate combinations that would overflow `int32`; the DB CHECK on `original_total_cents` is the floor. Display formatting is the only client-side concern. Test: `TestService_CreateDraftOffer_MoneyOverflow`.
- **(M4.3 A6) `currentProjectedTotalCents` is computed server-side every request.** `computeInvoiceHelper` is the single source of truth: it walks the ledger newest-first for the latest `estimated_headcount` entry and multiplies by the frozen rate. The client never recomputes the persisted projected total; the lead compose form has a preview formatter (`clientsFormatMoneyCents`) for the duration of the form session, but the persisted value is whatever the server returns. Test: `TestService_AppendLedger_HappyPath` (asserts the helper math; the same numbers appear in `TestM4Clients_AppendLedger_HappyPath` over the wire).
- **(M4.3 A7) `event_ledger` is INSERT-only at the GRANT layer.** The `hr_dashboard_app` Postgres role has `GRANT SELECT, INSERT` only — no UPDATE, no DELETE, ever. The service layer has no Update or Delete API. Mistakes are corrected by appending a new entry with the same field name; the old entries remain visible in the chronological list as part of the audit trail. The migration role also has SELECT only on event_ledger (not UPDATE/DELETE) so test fixtures that need to mutate ledger rows must truncate-and-reinsert or write new rows via the app role under `purpose='ledger_append'`. Test: `TestService_AppendLedger_AppendOnly`.
- **(M4.3 A8) Contractor commercial reads are per-fetch audited.** Every `GET /api/me/client-events/{eventId}` writes one `audit.read_authorization_decisions` row + one `audit.read_delivery_results` row (or one auth row with `deny_no_grant` + zero delivery rows on a deny). Lead-side reads of the same data are NOT audited under M4.3 — the design's A8 binding covers contractor reads specifically, and bulk-list reads (lead's `GET /api/clients`, contractor's `GET /api/me/client-events`) are unaudited per §10.3. Test: `TestService_ReadContractorEventDetailAudited_EmitsRowPair`.
- **(M4.3 A9) Uniform deny is the WHOLE deny surface.** Every cross-lead / cross-stewardship / cross-tenant / role-gate / kill-switch / draft-only / cancelled / unassigned / unknown-id case collapses to the same `{"code":"not_found","message":"Resource not found or access denied."}` envelope. The 409 `OFFER_FROZEN` is the only exception, and it fires ONLY when the actor demonstrably owns the offer — cross-lead send returns 404 (test pins this explicitly to forbid `OFFER_FROZEN` leaking as an existence oracle). Test: `TestM4Clients_SendOffer_CrossLead_404` (asserts the response body contains no `OFFER_FROZEN` substring).
- **(M4.3 A10) Contact email + phone are hidden from contractors regardless of the `contractor_visible` flag.** Defense in depth: (1) the `ContractorContactView` Go struct has no Email field — the type system enforces the invariant at compile time. (2) The service projection populates only id/name/title. (3) The HTTP test pins the raw response body must NOT contain the literal substring `"email"`. The `contractor_visible` column exists on `client_contacts` for forward compatibility (a future per-contact opt-in) but v1 binding is "hidden regardless of the flag's value". Test: `TestService_ContractorRead_ContactEmailHiddenA10` + `TestM4Clients_ContractorDetail_EndToEnd` (asserts absence of `"email"` in raw body).
- **(M4.3 A11) Concierge plan-helper copy strings are static and tripwire-pinned.** Two exact strings live in `index.html`: "Client pays Offsite upfront for the event; Offsite covers approved event expenses." and "Concierge plans bill the client for the per-person concierge fee only. Event expenses are not part of this total." Static-files tripwire (`TestM4Clients_StaticFiles`) asserts both literals are present. Changing either requires a written amendment to the M4.3 design doc.
- **(M4.3 §7) `client_orgs` are NOT lead-scoped.** Every lead sees every client org's name + metadata via `GET /api/clients` — the rationale is that two leads at Offsite may approach the same client at different times, and hiding the org-level row would make the dashboard lie about who exists. Events / offers / ledger / assignments ARE lead-scoped (`created_by=actor` on the lead-side SELECT policies). Contractor visibility of orgs piggybacks on event visibility via `m4_client_org_visible_to_contractor`. Test: `TestService_ListClients_OrgsAreNotLeadScoped`.
- **(M4.3 §10.3) The audited unit is the API fetch, not the rendered card.** A contractor event-detail page rendering five cards (event header, client, original agreement, commercial summary, ledger) produces ONE audit row pair on the underlying `GET /api/me/client-events/{eventId}` — not five. Re-rendering the same data from a fresh fetch produces a fresh audit pair. The boundary is the network round trip; the UI is downstream.
- **(M4.2 A3) Empty profile_photo_url is a feature, not a bug.** The DB CHECK on `person_profiles.profile_photo_url` accepts NULL, empty string, or a value matching `'https://%'`. The service-layer allowlist enforces the host suffix match on non-empty values; empty / NULL is passed through unchanged and the UI renders a deterministic generated-avatar fallback (first initial over a name-hashed gradient). "Empty MUST NOT block save" is the binding — a contractor with no public photo can still ship a complete profile.
- **(M4.2 A4) Phone privacy is two-layered.** Storage: `phone TEXT` + `phone_visible_to_lead BOOLEAN NOT NULL DEFAULT false`. Projection: `profiles.Profile.LeadProjection()` zeroes the Phone field when the flag is false AND drops the flag itself from the lead-side wire shape (so a lead can never see "your contractor opted out of phone sharing" — it's private metadata). Anti-leak tripwire: the HTTP test asserts the raw response body contains no `"phone"` substring AND no `"phoneVisibleToLead"` substring when the flag is false. The team-roster (M4.1, future) is REQUIRED to keep phone off the public surface regardless of this flag's value.
- **(M4.2 A5) Lead reads are audited; self-reads are not.** Per-fetch audit pair lands on every `GET /api/people/{personId}/profile` where personID ≠ actorID, under `purpose='bio_view'`, `record_type='person_profile'`. Self-reads (whether via `/api/me/profile` or `/api/people/{actorID}/profile`) short-circuit the audit boundary in `ReadPersonProfileAudited` — no auth row, no delivery row. If a future SOC-2 evidence requirement wants self-read audit, flip the short-circuit in one place without changing the wire shape.
- **(M4.2 A6) `person_profile_history` is trigger-written only.** Two-layer enforcement: (1) the app role has `SELECT` only at the GRANT layer — direct INSERT/UPDATE/DELETE return `permission denied for table person_profile_history` regardless of RLS state; (2) the `person_profiles_write_history` SECURITY DEFINER trigger is the sole writer, runs as the table owner (migration role), and bypasses the absence of any INSERT policy via `ENABLE`-without-`FORCE` on history. The trigger captures both `old_snapshot` (NULL on INSERT) and `new_snapshot` as JSONB so future admin / policy-owner read UIs can render "what changed when" without parsing diffs.
- **(M4.2 A8 / A9 mirror) Lead-stewardship boundary on profile reads matches the M3 coaching profile boundary.** The RLS USING predicate joins `relationships` with NO filter on `ended_at` — past-stewardship reads are allowed, mirroring `loadContractorForLead` in handlers.go. Cross-stewardship reads collapse to uniform 404 (deny_no_grant audit row; no delivery row). The contractor's lead lookup that surfaces as `leadDisplayName` in the profile wire shape DOES filter on `ended_at IS NULL` — past leads don't appear as the current lead, but they CAN still read the profile of the contractor they used to lead.
- **(M4.2 A11 / D follow-up #7 fix) Contractor `/dashboard` is now its own surface.** Pre-M4.2, a contractor landing on `/dashboard` saw the lead-shell placeholder "Select a contractor to view their coaching record." Routing now branches on `state.actor.role === 'contractor'` and renders the three-card root (My Profile / My Clients / Team-placeholder) instead. Closes the long-standing M4.3 E-smoke follow-up #7. The lead-shell route is unchanged for lead and policy_owner actors.
- **(M4.2 out-of-scope tripwires) The served HTML / JS contains zero DISC, compensation, salary, hourly-rate, performance-rating, performance-score, or risk-score tokens.** Static-files tripwires in `TestM4Profiles_StaticFiles` + `TestM4Profiles_StaticFiles_LeadBioView` assert this both whole-page (slice D) and subtree-isolated to the lead-bio view (slice E). Adding any of those fields requires a written amendment to the M4.2 design doc.
- **(M3.4.1 Stage 4) Strict read / write purpose separation.** The lead has SELECT only under `call_review_view` and INSERT only under `call_review_generate`. The two RLS policies do NOT overlap on action — a writer cannot SELECT its own row back through `RETURNING id` (the INSERT in the service handler pre-generates the UUID client-side and omits `RETURNING` for this reason). The handler returns the just-generated artifact directly from in-memory state; a subsequent GET issues a separate audited read pair. Caching the POST response client-side is forbidden (`Cache-Control: no-store`).
- **(M4.1 A1) `teamId` on the wire is the lead's `person_id`, not a `teams.id`.** v1 derives team membership from `relationships` at every read; there is no `teams` table. The wire-side `teamId` field is the lead's UUID for v1 convenience. Product copy must call the team "your team / your pod" — never imply the team object IS the lead's person record. If v2 introduces an explicit `teams` table, only `team_kudos_posts.team_id`'s FK target flips (the column is already UUID); the §8.4 sketch is the reserved shape. The §8.3 trigger conditions (co-leads, lead handoff, team-level config) are the migration prompt.
- **(M4.1 A2) Kudos edit is deferred entirely; the table column carries it forward-compat-only.** v1 ships create + tombstone only. The `team_kudos_posts.edited_at` column EXISTS on the row but `v1 NEVER writes a non-NULL value` — enforced at three layers: (1) no `PATCH /api/teams/{teamId}/kudos/{postId}` route in `internal/api/server.go`; (2) the `team_kudos_tombstone_only_trigger` BEFORE-UPDATE function raises `M4.1 A2: team_kudos_posts.edited_at must be NULL in v1` on any UPDATE that would set it; (3) the RLS WITH CHECK on the INSERT policy additionally pins `edited_at IS NULL` so a future caller can't seed a non-NULL value on creation. A future amendment that adds edit-body MUST coordinate all three layers; the static tripwire `TestKudos_StaticTripwire_NoPATCHRoute` catches drift.
- **(M4.1 A2) Tombstone-only UPDATE is enforced at two RLS-trigger layers.** The RLS UPDATE policy answers "who can touch the row" (author may tombstone own row any time; lead may tombstone any post in their team). The `team_kudos_tombstone_only_trigger` answers "which columns may change" (only the `redacted_*` triple). Either layer alone is incomplete — RLS without the trigger lets an authorised actor mutate body / mention / created_at; the trigger without RLS lets an unauthorised actor attempt the UPDATE and PG would surface the trigger error instead of a uniform 404. Both layers + the GRANT-layer `REVOKE DELETE` is the three-layer defense. Tests: `TestM4TeamKudosSchema/trigger rejects body update` (and siblings) + `TestKudos_OtherContractorTombstone_403` + `TestKudos_NoSQLDelete`.
- **(M4.1 A3) The audited unit is the API fetch, not the rendered surface.** A team-page session that renders roster + pulse + kudos emits one `team_view` auth + delivery pair on `GET /api/team`, plus one MORE pair on the standalone `GET /api/teams/{teamId}/kudos` fetch, plus one MORE on `GET /api/teams/{teamId}/pulse`. Three fetches → three pairs. Filter changes (lead per-member pulse) re-fetch `/pulse` → one more pair. Per-card hover, panel toggle, scroll, etc. emit NO additional audit rows — the data is already in the audited payload. The denied explicit-team probe emits one auth row with `decision='deny_no_grant'` and zero delivery rows; the audit `record_id` is the PROBED teamId so the audit trail records which id was tried (the response body never reveals this). Test: `TestKudos_AuditRowCounts` + `TestTeam_DenyAuthRowOnly` + `TestPulse_AuditPair`.
- **(M4.1 A3 corollary) Inlining pulse on `/api/team` would double the audit.** Slice E's first implementation inlined the All-Team pulse aggregate on `/api/team` to save a round-trip; the side effect was two team_view pairs per page load. Backed out before merge — the wire shape now carries `pulse.status='ready'` (a stub signalling the UI to fetch `/pulse` separately) and the audit math stays at "one team_view pair per fetch". Same pattern applies to kudos: the team-detail response carries `kudos.status='ready'` + `posts=[]` rather than the first page of the thread.
- **(M4.1) `team_view` is BOTH the read audit purpose AND the RLS gate, on multiple tables.** Migration 031 wires `team_view` to gate `team_kudos_posts` SELECT. Migration 032 broadens `person_profiles` SELECT to ALSO accept `team_view` (so the roster card can read profile fields under the one team-page audit pair). Migration 033 broadens `pulse_invitations` + `pulse_responses` SELECT to ALSO accept `team_view` (so the pulse aggregate computation reads invitations + likert response values under the one team-page audit pair). All three migrations follow the "purpose-only broadening" pattern from M4.2's migration 030 — the row-set boundary (active relationships, not-redacted) is unchanged; only the purpose set widens. Free-text pulse bodies (`pulse_responses.value_encrypted`) remain behind `pulse_view_content`; migration 033 does NOT touch that gate. Test: `TestPulse_NoFreeTextAuditPurpose` asserts the team-pulse fetch does not emit any `pulse_view_content` audit row.
- **(M4.1) Roster card never carries phone — even when the subject opted into `phone_visible_to_lead=true`.** The team-page surface is a DIFFERENT audit boundary from the M4.2 bio surface. The M4.2 `LeadProjection` decides whether to surface the phone on a per-bio GET; the team service deliberately does NOT carry phone in its `Member` struct or wire shape. A contractor who set `phone_visible_to_lead=true` exposes their phone on `/api/people/{id}/profile` (audited under `bio_view`); on the team page their roster card shows name + position + location + photo only, period. The anti-leak test asserts the raw `/api/team` response body contains zero `"phone"` substrings regardless of every team member's M4.2 phone-visibility bit. Test: `TestTeam_RosterOmitsPhone`.
- **(M4.1) Cohort floor of 5 with delta suppression — locked global default.** `hr-dashboard-design-principles.md` line 42 pins the cohort floor at 5 with delta suppression as a global product setting. The team-pulse aggregate honours it for BOTH the latest-average tile (Nil when the latest week's responded-likert count < 5; `latestAverageSuppressed=true` signals the UI to paint "—") AND each trend-series bucket (`suppressed=true` per bucket). The privacy rationale (§5.4) is that the aggregate is privacy-safe by construction — a single contractor's data cannot be back-derived from an aggregate built from ≥5 contributing responses with delta suppression. The per-teammate filter lacks that property; §5.4 gates it to lead-only in v1. A future amendment to open per-teammate filters to contractors would ship a new consent purpose (`pulse_view_by_teammate` or similar), a per-contractor opt-in surface on their M4.2 profile, and the same audit shape as `pulse_view_content`. Test: `TestPulse_AggregateLeadAboveFloor` + `TestPulse_BelowFloorSuppressed`.
- **(M4.1) Past kudos posts survive their author's departure; visibility of the THREAD does not.** A kudos's `author_id` is captured at INSERT time. When the author's relationship ends (`relationships.ended_at IS NOT NULL`), they lose visibility to the team page — but their PRIOR posts remain on the thread, authored under their `person_id` and rendered with their current `people.display_name` (or the cached display name as it stood at post time). Mentions to a since-departed teammate still render the chip; the click resolves to a 404 from the M4.2 bio surface (the contractor is no longer in the reader's stewardship — acceptable for v1; we don't rewrite history). The thread is the immutable record; the membership boundary is the access gate. Test: `TestKudos_AuthorTombstonesOwnPost` asserts the row stays in `team_kudos_posts` after tombstone.
- **(M4.1) The only 403 in M4.1 is "team-member-but-neither-author-nor-lead trying to tombstone".** Every other deny class — cross-team probe, past-team explicit read, unknown teamId, unknown postId, contractor passing a per-member pulse filter — collapses to uniform 404. The 403 surface exists ONLY because the actor and the post share a known team boundary: returning 404 would imply "no such post" which the actor demonstrably can see in the rendered thread. The deny envelope is `{"code":"forbidden","message":"Only the author or the team lead can remove a kudos."}` — feature-bound to M4.1 (not a global). Cross-team contractor → 404 instead, because the existence of the post must not leak. Test: `TestKudos_OtherContractorTombstone_403` + `TestKudos_CrossTeamTombstone_404`.
- **(M4.1 §4.2) Self-scoped `/api/team` NEVER 404s — even for contractor without a lead.** Returns 200 with `noActiveTeam=true`, single-panel UI, members = [self only]. The audit `record_id` falls back to `actor.id` as a sentinel (the column is NOT NULL; there's no real teamId to record). Explicit-team `/api/teams/{teamId}` for the same actor DOES return uniform 404 — the contractor has no team, so any teamId they probe is a cross-team probe. Test: `TestTeam_ContractorNoActiveLead` + `TestTeam_PastContractorDenied`.
- **(M4.1) Lead-with-no-contractors team renders the lead alone in the roster.** Not the same as the contractor's `noActiveTeam` shape — the lead surface always shows their own card; "needs at least one teammate to compute" appears only on the pulse panel (`needsTeammate=true`). Test: `TestPulse_NeedsTeammate` (covers the pulse-side shape; the roster-side is structurally the lead-alone case in `TestTeam_LeadReadsOwnTeam_HappyPath` after every contractor relationship is ended).
- **(M4.1) Team rename is a M4.2 write, not a M4.1 write.** The lead-editable `team_name` column lives on `person_profiles` (added by migration 031). The only writer is the lead's own `PATCH /api/me/profile` — there is NO M4.1 route that mutates `team_name`. The team-page UI surfaces an "Edit team name" link that routes to `/dashboard/profile`; the lead edits their own profile, and the team-page header re-fetches `/api/team` to pick up the new name. This keeps the M4.1 service write-free except for kudos, and the audit shape stays clean (the team rename is a `bio_write`, not a new purpose).
- **(M5.1 A1) Pending-invite claim is a SEPARATE branch from `LinkByEmail`.** The auth handler's `resolveIdentity` first tries `LookupBySubject`, then `LinkByEmail` (unchanged — still requires `auth_active=true`), then the new third branch `PendingInviteClaim`. Only the third branch can link a Google identity to an `auth_active=false` invitee row, and the activation flip lives inside the same claim tx (purpose `account_invite_claim`) before session creation. A hook-not-wired deploy falls through to the original neutral deny — the dev-auth path keeps working. Test: `TestResolveIdentity_PendingInviteClaim_FiresAsBranchThree` + `TestResolveIdentity_LinkByEmail_FiresWhenSubjectMisses` (no broadening regression).
- **(M5.1 A2) Account invite creation commits BEFORE the email send.** The service runs the `people` + `relationships` + `account_invites` INSERTs in ONE tx; `Mailer.Send` fires AFTER `tx.Commit`. A send failure surfaces as `delivery.status='failed'` on the 201 response and leaves the invite persistent. The inviter retries via `POST /api/invites/{id}/email-retry`, which mints a fresh token, INSERTs a replacement invite, and revokes the prior in ONE tx with `revoked_reason='superseded_by_resend'`. Raw tokens are never persisted (only the sha256 hash) — retry-as-replace is the only correct shape. Test: `TestInvites_MailerFailure_KeepsInvitePersistent` + `TestInvites_EmailRetry_ReplacesPriorAndRevokes`.
- **(M5.1 A3) `pulse.Mailer` / `pulse.Message` / `pulse.ConsoleMailer` are NOT aliased to `email.*`.** A `pulse.EmailMailerAdapter` wraps an `email.Mailer` and converts at `Send` time. Test: `TestNoMailerAliasInPulse_StaticTripwire` greps `internal/pulse/*.go` for the forbidden `type Mailer = email.Mailer` form (and three variants — `type Mailer  = email.Mailer`, `type Message = email.Message`, `type ConsoleMailer = email.ConsoleMailer`) and fails the build if any appear.
- **(M5.1) `/invite/{token}` is redacted in structured logs.** `internal/auth/logging.go::RedactSensitivePath` was extended with `/invite` alongside the M3.2a `/pulse` entry. The request log middleware applies it before emitting `path=`; the raw token never reaches `slog`. Test: `TestRedactSensitivePath_InviteToken` + `TestInviteAPI_RawTokenRedacted_InRequestLog` (the API-level test seeds an invite, hits the public landing, and inspects the captured slog buffer for the raw token).
- **(M5.1) The neutral invite landing is BYTE-IDENTICAL across non-Pending states.** Every state outside `LandingPending` (revoked / claimed / expired / unknown / malformed) returns the SAME `inviteLandingNeutralHTML()` body with HTTP 200 (deliberately not 4xx — even the status code is uniform). The invitee's email / inviter's name are never on this page. Test: `TestInviteAPI_PublicLanding_MalformedToken_NeutralBody` + `TestInvites_Landing_Revoked_Neutral` + `TestInvites_Landing_Malformed_Neutral`.
- **(M5.1) `/api/email-deliveries` per-row reads are NOT separately audited; one audit pair per fetch.** The `email_deliveries_view` purpose lands one audit pair per top-level fetch (whether scoped by inviteId or not). Per-row reads inside that fetch are not separately audited — the deliveries log is observational metadata, not HR-content. The sender self-view branch (`sent_by = actor_id`) likewise carries no per-row audit; the row is co-returned alongside the invite list. Test: structural — the `account_invites` list endpoint's `LatestDelivery` field demonstrates the co-return shape.
- **(M5.1) `pulse_send_batches` is NOT a table.** The bulk-send response's `batchId` is the audit `request_id` (design §7.3) — a uuid bound on each per-recipient tx as `app.request_id`. The N per-recipient `pulse_invitations` rows share this id at the audit layer but no DB column joins on it today; a future M5.2 slice MAY promote the binding to a `pulse_send_batches` row without changing the API shape. Test: tripwires assert no `pulse_send_batches` / `survey_runs` literal in served HTML (`TestBulkPulse_StaticHTMLHooks` forbidden-tokens arm).
- **(M5.1) Per-recipient bulk-pulse failures do NOT abort the batch.** The fan-out loop runs each `CreateInvitation` in its own tx (preserving M3.2a's abort-on-mailer-failure-inside-tx contract). A failure for recipient #3 lands in `failed[]`; recipients #1, #2, #4 still produce `pulse_invitations` rows + sent emails. The HTTP response aggregates both arrays. Compare with the SINGLE-invite POST `/api/pulse/invitations`, which still rolls back its tx on mailer failure (M3.2a contract unchanged). Test: `TestBulkPulse_EventTemplateWithoutEventFields_HasFailedEntry` (per-recipient invalid_input lands in failed[]) + `TestBulkPulse_PerRecipientFailureDoesNotAbortOthers` (membership-deny case).
- **(M5.1) Wrong-account `/pulse/{token}` POST is gated by the token, NOT the session.** A user signed in as a different person hitting `POST /pulse/{token}` cannot submit on behalf of the invitee — the `RespondService` runs on the dedicated `pulse_responder` Postgres pool, which NEVER reads the session cookie. The wrong-account GET renders a neutral "this link is for a different account" page WITHOUT the invitee's name; the POST is structurally rejected by the same token validation as anonymous POSTs. Test: `TestPulseLanding_AuthenticatedAsDifferentActorShowsNeutral` + `TestPulseLanding_WrongActorPOSTRejectsOnInvalidToken`.
- **(M5.1) Production refuses `email.ConsoleMailer`.** `email.StartupCheck` is called by `cmd/hr_dashboard_server` for BOTH the pulse mailer and the invite mailer. When `HR_ENV=production` AND the chosen mailer is `ConsoleMailer` (or any mailer reporting `AllowsPreviewURL()=true`), the boot path returns a refusal error before the API server constructs its router. Tests: `TestStartupCheck_RefusesConsoleInProduction` + `TestStartupCheck_AcceptsConsoleInNonProd` + `TestStartupCheck_AcceptsSMTPInProduction`.
- **(M5.1) `email.SMTPMailer` REQUIRES STARTTLS.** `SMTPConfig.validate` refuses to construct an SMTPMailer when `SMTP_REQUIRE_TLS=false`. The underlying transport additionally refuses to send when `tls.Config` is nil; double-layer defense. The dialer rejects any peer that doesn't advertise STARTTLS during EHLO. Test: `TestSMTPConfig_RefusesPlaintext`.
- **(M5.x PR B) Every `SECURITY DEFINER` function in user schemas pins `search_path` to `pg_catalog, public, pg_temp` — `pg_temp` exactly once, as the final token.** Two migrations cover this. Migration 039 first pinned the eight previously-unpinned helpers to `pg_catalog, public`: `m4_client_org_visible_to_contractor` + `m4_event_visible_to_contractor` (from 026), `person_profiles_write_history` (from 029), `m5_actor_is_active_admin` + `m5_actor_has_active_capability` (from 034), `invites_lookup_by_token_digest` + `invites_lookup_pending_by_email` + `invites_mark_seen` (from 036). Migration 040 (post-review correction) re-pinned the same eight PLUS the migration-007 `policy_helpers.is_authored_by_current_actor` helper to `pg_catalog, public, pg_temp` — explicit `pg_temp` listed LAST. Without `pg_temp` explicit, Postgres searches the caller's temporary schema FIRST (implicit-first behavior), enabling shadow attacks by any role with `TEMPORARY` privilege on the database; with `pg_temp` listed at a non-final position (or as a duplicate with a trailing decoy), Postgres still binds the first occurrence and preempts every trusted schema after it. Function bodies are unchanged across both migrations; only `proconfig` is touched via `ALTER FUNCTION`. The durable mitigation is the invariant test `TestSecurityDefinerFunctionsPinSearchPath`: it queries `pg_proc` joined with `pg_namespace` for every `prosecdef=true` function in non-system schemas and classifies each into one of THREE failure modes: (1) **unpinned** — no `search_path=` entry at all; (2) **missing pg_temp** — entry exists but does not list `pg_temp`; (3) **pg_temp not exclusively final** — `pg_temp` is listed but either at a non-final position OR as a duplicate with a trailing decoy. The classifier requires `pg_temp` to appear EXACTLY ONCE AND that occurrence to be the trailing token. A standalone unit test `TestSearchPathClassifier` covers every classification case (canonical, non-final, single duplicate, triple duplicate, missing, empty, `pg_temporary` lookalike). The lint is the contract; new SECURITY DEFINER functions must pin `search_path` correctly at creation or the next CI run fails. Pattern matches `TestContainment_NoBypassRLSRolesExist`.
- **(M5.x PR B) The coaching-note encryption key is bound per-transaction, not per-statement.** `HR_COACHING_NOTE_KEY` is no longer passed as a SQL bind parameter to `pgp_sym_encrypt` / `pgp_sym_decrypt`. Each transaction that needs the key issues `SELECT set_config('app.coaching_key', $1, true)` once (alongside the existing `app.actor_id` / `app.purpose` / `app.request_id` bindings), and SQL references it via `current_setting('app.coaching_key')`. The literal key value never appears in a SQL statement string a verbose query log could capture. Ciphertext format is unchanged. The audit `runInTx` helper performs the binding centrally; coaching / pulse / lead-prep / redaction-justification call sites all read the key indirectly via the GUC. Test: `TestCoachingKey_BoundViaSetConfig` asserts the SQL strings sent by the encryption helpers contain `current_setting('app.coaching_key')` and not the key literal.
- **(M5.x PR B) Production boot refuses verbose query logging on EVERY coaching-key-binding pool.** `cmd/hr_dashboard_server` runs `audit.StartupLoggingCheck` against the app pool AND (when configured) against the pulse-responder pool, BEFORE constructing the API server. Both pools bind `app.coaching_key` (the responder pool binds it for free-text pulse submit encryption); checking only the app pool would miss a responder-side leak vector if `PULSE_RESPONDER_DATABASE_URL` points at a different Postgres or the same Postgres with role-level GUC overrides. When `HR_ENV=production`/`prod` AND any of {`log_statement IN ('all','mod')`, `log_min_duration_statement = 0`, `auto_explain.log_parameters = on`} hold on EITHER pool, the boot path returns a refusal error and `os.Exit(1)`. In non-prod the same probes run on both pools and emit non-fatal advisory lines. The `auto_explain` probe is run DIRECTLY via `SHOW auto_explain.log_parameters` — there is no `pg_extension` pre-check, because `auto_explain` can be loaded via `shared_preload_libraries` / `session_preload_libraries` / `LOAD` without writing a `pg_extension` row. SQLSTATE `42704` (undefined_object) is the only error treated as "not loaded"; any other error shape is surfaced and aborts boot. The check is narrow by design — it does NOT probe pooler / replication-target settings; those are the operator's responsibility (residual risk in Doc 2). Tests: `TestStartupLoggingCheck_RefusesVerboseInProd` + `TestStartupLoggingCheck_NonProdAdvisory` + `TestStartupLoggingCheck_AutoExplainAbsent` + `TestStartupLoggingCheck_ErrVerboseQueryLoggingIs`.
- **(M5.x PR C) Every API JSON decoder routes through `api.decodeJSON`.** The helper at `internal/api/json.go` does three things: (1) wraps `r.Body` in `http.MaxBytesReader(w, r.Body, 64*1024)` so a body larger than 64 KiB fails at read time with a clear error; (2) calls `json.NewDecoder(reader).DisallowUnknownFields()` so a JSON object with any field not declared on the destination struct produces an HTTP 400; (3) returns a sentinel `ErrBodyTooLarge` or `ErrUnknownField` the handler can recognize to choose the right response code. The "best-effort" / optional-body call sites (`POST /api/redaction-queue/{requestId}/reject`, `POST /api/sources/{id}/redact`, `POST /api/invites/{id}/revoke` etc.) still tolerate an empty / missing body; what they no longer tolerate is a malformed or over-shaped body. The durable mitigation is a grep-based test `TestNoRawJSONDecoderInAPIHandlers` that walks every production `.go` file under `internal/api/` and fails the build if a `json.NewDecoder(...).Decode` call appears outside `api/json.go` itself. New handlers must use `api.decodeJSON` or the test fails the migration's CI run.
- **(M5.x PR C) Every API response carries `X-Content-Type-Options: nosniff`.** The shared `api.writeJSON` helper in `internal/api/errors.go` sets the header on every JSON response — this propagates automatically to all ~65 callsites via `writeNotFound` / `writeInvalidInput` / `writeUnauthenticated` / `writeServerError` / `writeConflict`. The profile-photo GET handler sets the header explicitly alongside its `image/jpeg` content type. A response-header probe `TestAPIResponsesAreNosniff` issues representative HTTP requests (JSON 404, JSON success, image/jpeg) and asserts `X-Content-Type-Options: nosniff` on each response.
- **(M5.x PR C) Profile-photo GET deny ordering: audit before structural shape.** `GET /api/profile-photos/{personId}/{filename}` orders its checks: (1) parse `personId` UUID — junk shape returns instant 404 with no audit row (no specific resource named); (2) `profiles.ReadPersonProfileAudited(personID)` — every actor / RLS / consent denial path goes through this DB-roundtrip call, writing an audit row; (3) filename regex check; (4) stored-URL match (`profile_photo_url == "/api/profile-photos/" + personID + "/" + filename`); (5) `photoStore.Open`; (6) serve bytes. Pre-PR-C order had (3) firing before (2), producing a timing-shape oracle that distinguished "junk filename" from "wrong-person." Post-PR-C, every (2)–(5) denial takes the same code path (the audited call has already happened) so the timing shape is uniform. Test: `TestProfilePhoto_DenialTimingUniform` asserts the response from a junk-filename request takes the same code path (audit row exists) as a wrong-person request.
- **(M5.x PR C) `person_profiles.profile_photo_url` is bound to the row's own `person_id`.** Migration 041 drops `person_profiles_photo_url_shape` (added by migration 038) and re-adds it as `person_profiles_photo_url_row_bound` with: `profile_photo_url IS NULL OR profile_photo_url = '' OR profile_photo_url LIKE 'https://%' OR profile_photo_url LIKE '/api/profile-photos/' || person_id::text || '/%'`. A row whose `profile_photo_url` points at another person's `/api/profile-photos/<other-id>/...` path is rejected at INSERT / UPDATE time. The service-layer photo-URL validator at `internal/profiles/photo_url.go` remains the tighter shape gate (filename regex, single-segment path); the DB constraint is the structural floor. Tests: `TestPersonProfilesPhotoURLRowBound_AcceptsOwnPath` + `TestPersonProfilesPhotoURLRowBound_RejectsOtherPersonPath` + `TestPersonProfilesPhotoURLRowBound_AcceptsHTTPS` + `TestPersonProfilesPhotoURLRowBound_AcceptsNullAndEmpty`.

## Test Contract

**Three layers of tests assert this matrix:**

1. **Service-layer tests (`read_record`, `coaching` write paths, `RedactCoachingNote`, `ReadForRedactionReview`, `AttachSource`, `ReadSource`, `RedactSource`).** Apply migrations, connect via app code with `SET LOCAL app.actor_id`, `app.purpose`, `app.request_id`. For each M1/M2 row, assert: (a) external response shape matches expected code, (b) `read_authorization_decision` or `write_attempts` audit row contains the expected decision code + outcome, (c) for allowed reads, the matching `read_delivery_result` audit row appears within timeout. Response bodies for any `uniform_not_found` row must be byte-identical.

2. **RLS containment tests (direct SQL under app role).** Apply migrations, connect as `hr_dashboard_app` Postgres role, `SET LOCAL` the actor context, run direct `SELECT` against tables. Assert that no rows outside the actor's grants are returned, regardless of query shape. Service tests prove audit; RLS tests prove containment — no row escapes via any query path. M1/M2 RLS tests cover lead and policy_owner contexts. Contractor-context RLS tests are **Later**, since no contractor surface exists in M1/M2.

3. **API E2E tests (`internal/api/server_test.go`).** HTTP-level assertions: dev-auth header, CSRF on writes, uniform 404 envelope, response shape, structured request logs, redirect headers (Cache-Control / Referrer-Policy / Location-presence) for `/api/sources/{id}/open`. These tests confirm the HTTP surface honours the same contract the service tests assert.

**Decision codes, outcome codes, and external response codes are canonical.** Implementation may add codes only by written amendment to this document. Tests assert exact strings; drift is a test failure.

**Later rows are not optional documentation.** When a feature ships, its reserved rows become passing tests before the feature merges.

**Gap rows are not optional debt.** A row marked `gap` is an asserted requirement that has no test today. Closing gaps is part of the work backlog, not a separate "if we have time" pile. Current gaps (audit-event / admin / break-glass surfaces, /open of a redacted link) are scheduled for the same future slice that brings those surfaces online — they don't block the M1/M2 work that exists, but they do block claiming "M1 admin paths complete" or "break-glass complete."
