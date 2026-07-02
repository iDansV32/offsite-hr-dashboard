# HR/Coaching Dashboard — Design Principles

*v1.0 — 2026-05-11. Interim policy owner: Ivan. Review date: 2026-06-11 or before Milestone 1 launch, whichever comes first.*

> **Provenance.** Copied verbatim from the Phase 0 design conversation
> at [`offsite-cs-wiki-mvp/docs/hr-dashboard-design-principles.md`](../../offsite-cs-wiki-mvp/docs/hr-dashboard-design-principles.md)
> on M2.5 (2026-05-11). The Phase 0 file is preserved as the historical
> original. This in-repo copy is the canonical version going forward —
> implementation in `offsite-hr-dashboard` is tested against this doc.
> Amendments land here first; the Phase 0 file is not edited.

These principles are binding. Implementation deviates only via written amendment to this document.

**1. Rule Zero.** AI output is not an HR record until a human explicitly promotes it. Drafts are transient staging artifacts with TTL. Promotion creates a new human-authored timeline entry. No private AI-judgment bucket exists.

**2. Trust before intelligence.** Manual notes, visibility, consent, audit, retention ship before pulse, AI, or Fireflies. If the foundation feels exciting, it's wrong.

**3. Source → fact → compiled view.** Records are source-backed. Compiled views (1:1 packets, summaries) are derived from source IDs and carry provenance manifests. Compiled output is never hand-edited; recompile from sources.

**4. No secret personnel file.** Lead-only v0.5 is temporary. No new feature lands in v0.5 until all three exist: contractor-facing UI design, consent UX for contractors, audit-visibility view for subjects. Until then, v0.5 is bugfixes and internal validation only.

**5. Visibility is explicit and immutable.** Default-deny. Grants table per record, not enum column. Visibility set at creation is immutable; changes happen via correction entries or tombstones, never in-place edit.

**6. Every sensitive read is audited.** Authorization event commits before retrieval. Delivery event commits after, joined by `request_id`. Denied reads produce the same authorization event shape as allowed reads. Audit rows are append-only. Admin access is break-glass only — mandatory justification, reviewed weekly, with a written per-event review artifact.

**7. Consent is purpose-scoped.** Consent is `(person, source, purpose, version, granted_at, revoked_at)`. Fireflies-transcription consent does not unlock Fireflies-coaching-analysis. Reads gate on the specific purpose.

**8. Retention and redaction are first-class.** Every personnel-related row carries indexed `subject_person_id`, `created_at`, `retention_class` (or `policy_id`), `redacted_at`, `redacted_by`. Append-only for normal history. Tombstones for legal/policy deletion preserve referential integrity. Retention is a queryable policy, not a process promise.

**9. Private means restricted, not undiscoverable.** Private human notes are protected from casual view, not exempt from subject access. Subjects can self-serve their timeline, pulse submissions, shared notes, and audit-visibility view. Private notes are disclosable via policy-reviewed subject access requests.

**10. Operational separation.** Sibling app — separate codebase, separate database, separate deployment from cs-wiki and webexec. Separate Postgres roles for migration, application, and audit. No raw application-DB access from analytics tools.

---

**Locked defaults (2026-05-11):**

- Interim policy owner: Ivan, with calendar review date.
- v0.5 lead-only; v1.0 contractor-visible. Sunset gate per principle 4.
- Identity: Google Workspace SSO primary, email magic-link fallback. No passwords.
- Implementation: Go backend, Postgres + RLS + pgAudit + pgcrypto.
- Cohort floor for aggregates: 5 with delta suppression.
- Note visibility mutation: immutable (per principle 5).
- Subject access split: self-serve (timeline, pulse, shared notes, audit view); policy-review (private notes).
- Break-glass reviewer: interim policy owner unless delegated in writing.

**Companion documents required before any migration or application code:** Doc 2 (threat model), Doc 3 (access-control fixture matrix).

---

**Locked hardening guarantees (M5.x PR B amendment, 2026-05-15):**

These do not introduce new product principles; they make existing guarantees (principles 6 + 10) enforceable as durable invariants rather than reviewer vigilance.

- Every `SECURITY DEFINER` function in user schemas MUST pin `search_path` AND that `search_path` MUST list `pg_temp` EXACTLY ONCE, as the FINAL token (canonical shape: `pg_catalog, public, pg_temp`). Three shapes are unsafe and rejected by the invariant: (1) no `search_path=` entry at all (implicit `pg_temp` is searched first); (2) `search_path=` set but `pg_temp` not listed (same implicit-first behavior); (3) `pg_temp` listed but not exclusively final — either at a non-final position, or as a duplicate with a trailing decoy. Postgres binds the FIRST occurrence of any schema in `search_path`, so a duplicate `pg_temp` at an earlier position preempts trusted schemas even when the trailing token is also `pg_temp`. Enforced by a runtime invariant test against `pg_proc` + `unnest(proconfig)` that surfaces each failure mode separately. Origin convention: `policy_helpers.is_authored_by_current_actor` (migration 007) — itself pinned only to `pg_catalog, public` and corrected by migration 040. Threat-model entry: search_path + temp-schema shadowing as an RLS-bypass surface against SECURITY DEFINER helpers invoked from RLS policies.
- The coaching-note encryption key (`HR_COACHING_NOTE_KEY`) MUST be bound to the executing transaction via `set_config('app.coaching_key', $1, true)` and referenced as `current_setting('app.coaching_key')` in SQL. The literal key value MUST NOT appear in any SQL statement string the database log layer can capture. Threat-model entry: parameter exposure via verbose query logging / `auto_explain.log_parameters`.
- Production boots refuse verbose Postgres query logging (`log_statement IN ('all','mod')`, `log_min_duration_statement = 0`, or `auto_explain.log_parameters = on` — probed directly via `SHOW`, so the check catches `shared_preload_libraries` / `session_preload_libraries` loads in addition to `CREATE EXTENSION`). The probe runs on every connection pool that binds `app.coaching_key`: the app pool AND the pulse-responder pool. Non-production environments emit a non-fatal advisory only.

**Locked hardening guarantees (M5.x PR C amendment, 2026-05-15):**

These extend the M5.x PR B set with HTTP / API surface guarantees. Same posture: no new product principle; existing guarantees made structurally enforceable.

- Every API JSON request decoder MUST go through the shared `api.decodeJSON` helper, which sets `DisallowUnknownFields` and wraps the request body in `http.MaxBytesReader` capped at 64 KiB by default. A request with unknown / extra fields is rejected with HTTP 400; a body that exceeds the cap fails fast at read time. The "best-effort" / optional-body call sites retain their permission to accept an empty body, but a body that IS present must be valid JSON matching the accepted schema. A grep-based invariant test fails the build if any production Go file under `internal/api/` still calls `json.NewDecoder(r.Body).Decode(...)` directly. Threat-model entry: JSON over-binding via unknown fields as a latent privilege-escalation vector.
- Every API response MUST carry `X-Content-Type-Options: nosniff`. The shared `api.writeJSON` helper sets the header on every JSON response (propagating to ~65 callsites via the existing `writeNotFound` / `writeInvalidInput` / `writeUnauthenticated` / `writeServerError` / `writeConflict` helpers). Non-JSON response surfaces — currently only the `GET /api/profile-photos/{personId}/{filename}` route — set the header explicitly alongside their content type. A response-header probe in CI asserts the presence of `nosniff` on representative endpoints. Threat-model entry: MIME-sniffing of HR-content responses as an HTML / script execution surface.
- The profile-photo GET handler's denial ordering MUST run the audited `ReadPersonProfileAudited` call BEFORE any structural shape check (filename regex, stored-URL match, file open). Every denial path that produced a 404 because the actor lacks visibility OR because the filename was malformed-but-the-personID-was-valid now takes the same code path, eliminating the timing-shape oracle that distinguished those classes pre-PR-C. A `personID` that fails to parse remains a fast 404 with no audit row, consistent with the PR A "audit captures intent against a specific resource" principle. Threat-model entry: photo-handler 404-shape oracle.
- `person_profiles.profile_photo_url` MUST be either NULL / empty / an https:// URL / OR a managed-path that begins with `/api/profile-photos/<that row's own person_id>/`. Migration 041 tightens the existing CHECK to bind the managed-path branch to the row's own `person_id`, so a row whose URL points at another person's path is rejected at INSERT / UPDATE time. The handler's pre-existing defense-in-depth check on the stored URL remains in place; the DB constraint is the structural floor that no caller can bypass. Threat-model entry: plant-a-row attack via SQL injection / admin mistake.

**Locked decisions (2026-06 deep-audit follow-up, 2026-06-29):**

Decisions surfaced by the 2026-06 deep audit (`AUDIT/07-qa-reconciliation.md`), made durable rather than left to reviewer vigilance.

- **Personnel-table isolation is application-layer, by design (NEW-002).** The `people`, `relationships`, `consents`, and `purposes` tables carry `USING (true)` SELECT policies for the `hr_dashboard_app` role (migration 005). Row-level isolation for them is enforced in the service layer — actor-bound queries through the audited read path plus visibility_grants + consent checks — NOT at the DB row layer. This is an accepted v0.5 posture (principle 4: no contractor-facing personnel surface exists yet), not an oversight; the substantive constraint is visibility + consent, and personnel metadata is not treated as the secret. **Accepted risk:** a future application query that omits its actor predicate would leak the org graph cross-subject with no DB backstop. **Made durable:** a runtime invariant test pins the exact policy set — the four personnel SELECT policies for `hr_dashboard_app` MUST each be `USING (true)`, so any drift (a silent tightening that breaks reads, or an unreviewed widening) fails the build; changing the posture requires amending this entry. The internet-facing `hr_dashboard_pulse_responder` role is explicitly NOT covered by this permissive posture — its `people` policy is scoped to the bound service principal (migration 042, NEW-003).

- **Every network wait is bounded (REL-001 / REL-003, 2026-07-02).** The HTTP server sets explicit `ReadHeaderTimeout` 5s / `ReadTimeout` 60s / `WriteTimeout` 300s / `IdleTimeout` 120s, pinned by `TestNewHTTPServerTimeouts`. `WriteTimeout` MUST stay ≥ the synchronous lead-prep LLM budget (~240s) and ≤ Cloud Run's 300s request ceiling — lowering it below the LLM budget kills lead-prep generation mid-request. The SMTP transport bounds the entire post-dial conversation with one absolute 60s deadline (an earlier context deadline wins, and a bare context cancel pulls the deadline to now), so a provider that stalls after the greeting fails the delivery instead of pinning the sender. This matters doubly because bulk invite/pulse sends are sequential on the single replica: without the deadline one stalled provider halts the whole batch. The queued `email_deliveries` row is committed before the send, so a deadline expiry lands as an ordinary failed delivery with the existing retry path intact.

- **One active event assignment per (event, contractor), DB-enforced (DATA-002).** `event_assignments` keeps its `(event_id, contractor_id, assigned_at)` PK so the intended assign → end → reassign history still works, but migration 043 adds a PARTIAL UNIQUE index over `(event_id, contractor_id) WHERE ended_at IS NULL` so at most one ACTIVE assignment can exist for a pair. Reassignment requires ending the old row first. `AssignContractor` is idempotent: a repeat call returns the existing active assignment unchanged (role_label not overwritten), with a concurrent double-submit caught by an `ON CONFLICT … WHERE ended_at IS NULL` backstop. Rationale: the "duplicate active rows" state was reachable by retry/double-submit and guarded only client-side; the DB is now the wall. Preflight confirmed zero pre-existing active duplicates before the index was introduced.
