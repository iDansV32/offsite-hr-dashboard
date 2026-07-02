# HR/Coaching Dashboard — Threat Model

*v1.4 — 2026-05-15 (M5.x PR C — HTTP / API surface hardening: strict JSON decode, MIME-sniffing defense, photo-handler 404 ordering, row-bound photo URL).
Interim policy owner: Ivan. Review date: 2026-06-11 or before Milestone 1 launch,
whichever comes first.*

> **Provenance.** Copied verbatim from the Phase 0 design conversation
> at [`offsite-cs-wiki-mvp/docs/hr-dashboard-threat-model.md`](../../offsite-cs-wiki-mvp/docs/hr-dashboard-threat-model.md)
> on M2.5 (2026-05-11). The Phase 0 file is preserved as the historical
> original. This in-repo copy is the canonical version going forward.
> Amendments land here first; the Phase 0 file is not edited.
>
> **Changes from v1.0 → v1.1** (M3.2a): adds the contractor as a
> first-class actor for the unauthenticated tokenized `/pulse/{token}`
> surface, adds pulse-specific abuse paths, and adds a residual risk
> covering the dual-role aggregation problem (a lead acting as both
> coach and survey reader).
>
> **Changes from v1.1 → v1.2** (M5.1): adds the
> account-invite lifecycle (create / claim / revoke / retry), the
> generic `internal/email` package + `SMTPMailer`, the
> `email_deliveries` audit log, the `invite_manager` capability,
> and the team-page bulk pulse send + authenticated
> `/pulse/{token}` landing variants. Abuse paths cover raw token
> leakage on the new invite path, the inactive-invitee link risk
> (A1 binding), email-delivery failure recovery (A2 binding), the
> Madison capability-vs-role confusion shape, the production
> SMTP-vs-ConsoleMailer posture gate, the wrong-account pulse
> landing, and the standing prohibition on auto-create in the
> OAuth callback (Principle 5 unchanged).
>
> **Changes from v1.2 → v1.3** (M5.x PR B — DB execution context
> hardening): adds two abuse paths and two residual risks
> covering Postgres execution context. (1) `SECURITY DEFINER`
> helper functions invoked from RLS policies (`m4_*_visible_to_*`,
> `m5_actor_*`, `invites_lookup_*`, `person_profiles_write_history`)
> drifted from the migration-007 convention of pinning
> `search_path`; an attacker with `CREATE` on a schema earlier in
> the search path could shadow `public.people` etc. and forge
> authorization decisions. (2) The coaching-note encryption key
> was bound to `pgp_sym_*` calls as a SQL parameter, exposing it
> to verbose query logging / `auto_explain.log_parameters`. PR B
> pins `search_path` on every existing definer function, adds a
> `pg_proc` invariant test as the durable lint, moves the key
> binding to a transaction-scoped `set_config()` / `current_setting()`
> pair, and adds a prod-only startup tripwire that refuses to
> boot under verbose query logging. No new product principle;
> no new decision codes.
>
> **Changes from v1.3 → v1.4** (M5.x PR C — HTTP / API surface
> hardening): adds four abuse paths covering the JSON request
> path, the response-header layer, the profile-photo read
> handler's deny ordering, and the photo URL column's row-binding.
> (1) `json.NewDecoder(r.Body).Decode(&req)` was used everywhere
> without `DisallowUnknownFields`, so a future struct field
> addition could be silently set by an unrelated old client and
> over-bind privilege. (2) `writeJSON` and the served-photo
> response set `Content-Type` only; absent `X-Content-Type-Options:
> nosniff`, a browser is free to MIME-sniff an HR-content
> response and treat it as HTML / script. (3) The profile-photo
> handler ran a filename regex check (instant 404) BEFORE the
> audited `ReadPersonProfileAudited` (DB-roundtrip 404),
> producing a timing oracle that distinguishes "junk filename"
> from "person exists but you can't see it." (4) The
> `person_profiles.profile_photo_url` CHECK constraint accepted
> any `/api/profile-photos/%` path regardless of which row the
> URL referred to, so a SQL-injection or admin-mistake write
> could plant a row pointing at another person's file path. PR C
> introduces a shared `decodeJSON` helper (`DisallowUnknownFields`
> + `http.MaxBytesReader` capped at 64 KiB by default), bakes
> `X-Content-Type-Options: nosniff` into `writeJSON` and the
> photo response, reorders the photo handler so the audited
> check fires before any structural check, and tightens the
> photo URL CHECK to require the URL match the row's own
> `person_id`. No new product principle; no new decision codes.
>
> **Changes from v1.4 → v1.5** (2026-06 deep-audit follow-up — DATA-002):
> adds one integrity abuse path. `event_assignments` allowed DUPLICATE
> ACTIVE rows for the same (event, contractor): the PK includes
> `assigned_at`, so a retry, a double-submitted form, or two concurrent
> `AssignContractor` calls each inserted a distinct active row. The lead
> UI hid already-assigned contractors, but that was client-side only —
> the server/DB had no guard, so event detail (the assignments list)
> could render the same contractor twice. Invoice / projected-total math
> is derived from the offer's `estimated_headcount` plus ledger entries,
> NOT from assignments, so money is unaffected today; the concrete impact
> is a confusing duplicated view and the latent risk that any future
> assignment-count logic (headcount-by-assignees) would over-count.
> Mitigation (migration 043 + idempotent service): a
> partial unique index over `(event_id, contractor_id) WHERE ended_at IS
> NULL` makes the duplicate-active state unrepresentable at the DB layer;
> `AssignContractor` reads the active row first and an `ON CONFLICT …
> WHERE ended_at IS NULL` backstop resolves the concurrency race to a
> single row. Reassignment (end then re-assign) is unaffected. No new
> decision/response codes (a repeat POST still returns 201).
>
> **Changes from v1.5 → v1.6** (2026-06 deep-audit follow-up — REL-004):
> adds one resource-exhaustion abuse path. The profile-photo upload
> (`POST /api/me/profile/photo`, authenticated) capped the request BYTE
> size (MaxBytesReader at the handler + io.LimitReader in StoreUpload) but
> then called `image.Decode`, which allocates the FULL pixel buffer sized
> from the image's DECLARED header dimensions — up to 8 bytes/pixel (Go's
> PNG decoder produces 8-byte pixels for 16-bit-depth images), which a raw
> pixel count under-counts by 2x. A small, highly-compressed file (or one
> with a crafted IHDR) declaring e.g. 20000×20000 drives a multi-GB
> allocation — a decompression bomb that can OOM the single replica.
> Auth-gated (any signed-in user), so lower reach than an unauthenticated
> vector, but still a one-request availability hazard. Mitigation:
> StoreUpload now reads the header with `image.DecodeConfig` (which does
> NOT allocate pixel buffers) and rejects — as `ErrImageTooLarge` → HTTP
> 400 — BEFORE image.Decode runs, using a per-side dimension cap
> (MaxImageDimension = 10000) AND an estimated-decoded-bytes budget
> (MaxDecodedImageBytes ≈ 48 MiB, computed as pixels × bytes-per-pixel from
> the color model, so 16-bit is counted at 8 bpp). This bounds the SOURCE
> decode to ~48 MiB (an 8-bit ~12 MP phone photo still passes); the
> subsequent center-crop always allocates an RGBA buffer, so a single
> request's PEAK can reach low-hundreds-of-MB for large or low-bpp
> sources — still bounded, no longer multi-GB. Bounding that peak to tens
> of MB would reject legitimate ~12 MP uploads, so it is deliberately not
> tightened further here; protecting against a single large request AND
> many CONCURRENT uploads is the job of a Cloud Run memory limit in the
> deploy manifest (currently unset — tracked with the deploy work), which
> remains complementary defense-in-depth.
> Unsupported/corrupt formats are rejected at the same point. No new
> decision/response codes; no DB/migration.

This threat model covers Milestone 1 and foreseeable v1 surfaces. Mitigations marked **M1** must exist before milestone 1 launch. Mitigations marked **Later** are blocked until their feature ships.

## Actors

| Actor | Risk |
|---|---|
| Contractor | Sees records they should not see, or cannot exercise subject rights. |
| Lead | Reads unassigned contractor data, misuses private notes, over-collects sensitive data. |
| Admin | Casual browsing or break-glass misuse. |
| Departed contractor | Auth revoked but subject rights mishandled. |
| Compromised lead account | Legitimate permissions used for illegitimate access. |
| Attacker with DB read | Reads raw HR data or backups. |
| Well-meaning operator | Uses analytics/debug tools that bypass visibility rules. |
| Service/job worker | Compiles or exports data outside viewer-specific authorization. |

## Assets

| Asset | Sensitivity |
|---|---|
| Coaching notes | High, especially private note bodies. |
| Pulse responses | High, especially free-text responses. |
| Visibility grants | High; disclose org relationships and access boundaries. |
| Consent records | High; govern lawful use by purpose. |
| Audit log | High; reveals access patterns and investigations. |
| Draft artifacts | High; transient, must not become hidden personnel files. |
| Compiled packets | High; derived data can leak invisible source records. |
| Analytics aggregates | Medium/high; re-identification risk in small cohorts. |

## Abuse Paths

| Path | Likely Leak | Mitigation |
|---|---|---|
| Lead queries unassigned contractor | Cross-personnel data exposure | **M1:** RLS, visibility grants, real-role fixture tests, uniform no-access/not-found response. |
| Admin uses break-glass casually | Sensitive record browsing | **M1:** mandatory justification, audit events, weekly written review artifact by interim policy owner. |
| App reads without audit | Undetectable sensitive access | **M1:** audited `read_record` retrieval path; authorization event before retrieval, terminal delivery event after. |
| Outer request rollback drops audit | Access disappears from history | **M1:** audit authorization commits in its own transaction before retrieval. |
| RLS context leaks across pooled connections | Actor sees previous actor's permissions | **M1:** transaction-scoped `SET LOCAL`, pooler smoke tests. |
| DB snapshot leaks | Raw sensitive text exposure | **M1:** pgcrypto for coaching note bodies; KMS/envelope encryption pattern. |
| pgAudit or OTel leak payloads | Sensitive content in DB logs or traces | **M1:** pgAudit configured `pgaudit.log_parameter = off`; OTel spans carry IDs and timings only. |
| Analytics tool connects to app DB | Raw HR data exposed through BI | **M1:** no analytics credential to app DB. **Later:** anonymous `hr_analytics` schema only, cohort floor 5 + delta suppression. |
| AI draft becomes hidden judgment | Secret personnel file | **Later:** draft schema isolated under separate role, TTL, no timeline FK, human promotion only. |
| Packet compiled globally then filtered | Derived leak of hidden records | **Later:** compile as viewer, per-source audit, provenance manifest, bidirectional manifest check. |
| Subject access skips private-note review | Over-disclosure or under-disclosure | **Later:** subject access workflow split: self-serve vs policy-review. |
| Departed contractor loses rights | Legal/privacy violation | **M1:** separate `auth_active` and `subject_rights_active`; SAR path independent of app login. |
| Compromised lead account bulk reads | Legitimate permission abused to scrape assigned contractor data | **M1:** denied-read monitoring, allowed-read volume anomaly review/rate limits, short session TTL. **Later:** behavioral private-match/search alerts. |
| Response shape differential | Existence leak via no-access vs not-found | **M1:** uniform 404-style response for both; audit records true reason. |
| Note kind/visibility mutates after creation | Conditional encryption gap, audit gap | **M1:** visibility immutable post-creation; changes via correction entries only; all coaching note bodies encrypted regardless of kind. |
| **(M3.2a)** Pulse token written to structured request logs / panic logs | Token replay; anyone with log read access could impersonate the contractor for the open invitation | **M3.2a.5:** `auth.RedactSensitivePath` scrubs `/pulse/{token}` to `/pulse/[redacted]` BEFORE logging. Applied in both the request-log middleware and the API panic-recovery handler. Registry-driven (`sensitivePathPrefixes`) so a new bearer-token URL surface only needs one entry. Tripwire tests assert the scrubber's behaviour AND that a real round-trip through the live middleware never leaks. |
| **(M3.2a)** Pulse token leaked via email forwarding / inbox compromise | Third party submits the contractor's pulse | **M3.2a:** tokens are **single-use** (Amendment 2); submit flips `responded_at` + `status='responded'` in the same transaction as response inserts, then the responder SELECT predicate at the service layer rejects any re-resolve. Tokens are **short-lived** (7d weekly, 14d monthly, 30d event by default); expired tokens never resolve. Tokens are **per-invitation** — there is no contractor-wide "pulse account," so theft is bounded to one open invitation. Tokens are **256-bit URL-safe random** stored as `sha256(raw)` BYTEA at rest; the raw never reappears in the DB. Mitigation accepts that mass email forwarding is impractical to fully prevent — the design constrains the blast radius. |
| **(M3.2a)** Token enumeration / brute force | Attacker guesses a live token | **M3.2a:** 256 bits of entropy is well beyond brute force; lookups are `bytea = bytea` via the responder Postgres role (constant-time at the storage layer); per-IP rate limit on `/pulse/{token}` (30/min, burst 10) further bounds attempts; failed resolves render the same uniform copy as a consumed/expired token (no oracle). |
| **(M3.2a)** Cross-lead pulse send via the dashboard | Lead with no relationship probes who else exists by creating pulses | **M3.2a:** RLS WITH CHECK on `pulse_invitations` requires an active relationship between actor and `person_id` AND `lead_id::text = current_setting('app.actor_id')`. Service maps the RLS violation to `ErrNotAssignedContractor` → uniform 404; the caller cannot distinguish "no such contractor" from "not in your roster." |
| **(M3.2a)** ConsoleMailer dev preview URL returned in production | Contractor-facing tokens land in the lead's UI / browser history in a prod deployment | **M3.2a:** `Server.pulsePreviewURLAllowed()` is double-gated. `HR_ENV` must not be `production`/`prod`, AND the wired Mailer must satisfy `AllowsPreviewURL()`. ConsoleMailer reports true (dev-only); the future SMTPMailer (M3.2b) returns false. Production deploys omit `previewUrl` from API responses under all configurations. Boot-time check refuses to start a production server with the .env.example DB passwords or with `DEV_AUTH_ENABLED=true`, AND now also refuses to start without `HR_DASHBOARD_PUBLIC_URL` set to an https:// URL. |
| **(M3.2a)** Free-text body decrypted on the wire in transit | DB snapshot leak exposes pulse free-text bodies | **M3.2a:** `pulse_responses.value_encrypted` is `pgp_sym_encrypt(:plaintext, :key)` BYTEA at rest, same `HR_COACHING_NOTE_KEY` as note bodies. Decryption happens only inside `pulse.ReadFreeText`, which goes through `audit.ReadRecord` (one row pair per body) under `purpose=pulse_view_content`. Per-purpose subkeys remain on the post-M2 hardening list. |
| **(M3.2a)** Lead aggregates pulse free-text across responses into a private "performance file" | Backdoor performance evaluation built outside the audit trail | **M3.2a (product):** every body read is audited via the `pulse_view_content` two-event pair; spikes in reads by one lead against one contractor are observable in the audit log. The UI presents free text as verbatim entries only — no rollup, no theme extraction, no "key findings" summarisation (Amendment 1). **Residual:** can't structurally prevent a lead from copy-pasting bodies into their own notes; product copy + lead training make the disclosure norm explicit. |
| **(M3.2a)** "Non-response" used as a performance / risk signal | Lead treats `ResponseRate` as a behavioural metric | **M3.2a (product):** `responseRate` surfaces as raw `X/Y` (never a percentage with colour banding, never a "trending down" arrow). Contractor-facing email copy states explicitly: "You can ignore this email if you don't want to respond. Nothing in our system flags non-response." Binding on the product: no future feature may flag non-response as risk. |
| **(M3.2a)** Pulse Mailer logs the raw URL in egress logs | A log aggregator with broad read access sees the raw token | **M3.2a:** ConsoleMailer's structured log line uses `response_url_redacted` (final path segment swapped for `[redacted]`); the raw URL only appears inside the dev-mode bracketed email-body block written to stdout. Production runs (M3.2b SMTPMailer) will not write the body to stdout at all — the URL goes to the contractor via the provider only. |
| **(M3.2a) future ingest audit gap.** Pulse send (`pulse_invitations` INSERT) currently has no `audit.write_attempts` row; the canonical record is the request log + the structured `pulse_invitation_email_rendered` line. Per-invitation audit is a logged hardening item.
| **(M5.1)** Raw `/invite/{token}` URL leaks into structured logs / panic logs | Token replay; any reader of a server log could claim the invite for a different (attacker) Google account | **M5.1:** `auth.RedactSensitivePath` extended with `/invite` alongside `/pulse`. The request-log middleware AND the recovery handler both scrub the trailing segment to `[redacted]`. Tripwire tests assert the redacted form is present and the raw token is NOT in the captured log buffer (`TestRedactSensitivePath_InviteToken` + `TestInviteAPI_RawTokenRedacted_InRequestLog`). The handler itself never logs `r.PathValue("token")` directly; only the redacted-URL summary lines via the email Mailer are emitted. Tokens are 256-bit URL-safe random; only `sha256(raw)` lives in `account_invites.token_hash`. |
| **(M5.1 A1)** Auth callback's pending-invite branch could be broadened to link any inactive `people` row | Anyone who controls an `auth_active=false` email could be linked to a stranger's Google identity if the gate were over-broad | **M5.1 A1 binding:** the third resolution branch (`PendingInviteClaim`) is DISTINCT from the existing `LinkByEmail`. The original branch still requires `auth_active=true`. The claim branch matches ONLY when a `pending` row in `account_invites` exists for the resolved `people.id` AND `invite_email` matches the verified Google `claims.Email` case-insensitively AND `expires_at > NOW()`. The `auth_active` flip happens INSIDE the claim tx (purpose `account_invite_claim`) BEFORE session creation. Tests pin both halves: `TestResolveIdentity_LinkByEmail_FiresWhenSubjectMisses` (no broadening regression) + `TestResolveIdentity_PendingInviteClaim_FiresAsBranchThree` (only the third branch can link inactive rows) + `TestInvites_ClaimPending_NoMatch_Refused` (no pending → neutral deny). |
| **(M5.1 A2)** Email send fails after the invite tx commits; the invite "disappears" from the inviter's UI | Inviter creates the same row twice, hits the `people_email_unique` index, can't recover | **M5.1 A2 binding:** the create tx COMMITS before `Mailer.Send`. A send failure surfaces `delivery.status='failed'` on the 201 response and leaves the invite persistent. `POST /api/invites/{id}/email-retry` is **mandatory in v1** — it mints a fresh token, INSERTs a replacement invite, and revokes the prior with `revoked_reason='superseded_by_resend'` in ONE tx. Raw tokens are never persisted (sha256 only); retry-as-replace is the only correct shape. The UI surfaces the failed delivery row alongside the invite list and offers a "Retry email" button. Tests: `TestInvites_MailerFailure_KeepsInvitePersistent` + `TestInvites_EmailRetry_ReplacesPriorAndRevokes`. |
| **(M5.1)** Cross-team bulk pulse send | Lead L1 fans out a pulse to L2's contractors (recipient enumeration via the bulk endpoint) | **M5.1:** the bulk handler refuses BEFORE recipient resolution when `actor.PersonID != teamID` (uniform 404). For `scope=selected`, the membership probe runs in the resolver and refuses any id that isn't an active contractor under the actor's lead row (400 invalid_input — the lead already knows the team boundary). For `scope=one`, the non-member case collapses to uniform 404 (the lead might probe a specific id; we don't confirm existence). `scope=all` is server-derived. Tests: `TestBulkPulse_NonLeadActor_404` + `TestBulkPulse_ContractorActor_404` + `TestBulkPulse_SelectedNonMember_400` + `TestBulkPulse_OneNonMember_404` + `TestBulkPulse_PerRecipientFailureDoesNotAbortOthers` (ended-relationship case). |
| **(M5.1)** `invite_manager` capability conflated with `admin` role — privilege creep | An `invite_manager` lead is mistaken for `admin` elsewhere in the codebase; granting one accidentally widens admin scope | **M5.1:** `person_capabilities` is a SEPARATE table from `person_role`. The capability is checked via the SECURITY DEFINER helper `m5_actor_has_active_capability(actor, 'invite_manager')` — admin checks use a separate helper `m5_actor_is_active_admin(actor)`. No code path treats `invite_manager` as equivalent to `admin` outside the explicit account-invite policies. The `pc_known_capability` CHECK is closed: only `invite_manager` is permitted in v1; any new capability requires a written amendment + migration. The `pc_grantor_distinct` CHECK refuses self-grant of `invite_manager`. A future hardening item: surface active capabilities in the actor banner so the operator sees which broker permissions a session carries. |
| **(M5.1)** Production deploy accidentally wired with `email.ConsoleMailer` | Account-invite emails are written to the server's stdout instead of leaving the building; the contractor never gets the link | **M5.1:** `email.StartupCheck` is invoked by `cmd/hr_dashboard_server` BEFORE the API server constructs its router. When `HR_ENV=production` AND the configured mailer reports `Name()=="console"` OR `AllowsPreviewURL()=true`, the boot path returns a refusal error and `os.Exit(1)`. The boot ALSO falls back to ConsoleMailer ONLY when `SMTP_HOST` / `SMTP_PORT` / `SMTP_USERNAME` / `SMTP_PASSWORD` / `SMTP_FROM_ADDR` are unset — production deploys must set them. The `SMTPMailer` constructor refuses any config where `RequireTLS=false`. The transport layer additionally refuses to dial a server that doesn't advertise `STARTTLS` during EHLO (`smtp_dialer` + `smtpStdlibTransport`). Tests: `TestStartupCheck_RefusesConsoleInProduction` + `TestSMTPConfig_RefusesPlaintext`. |
| **(M5.1)** Wrong-actor signed in at the `/pulse/{token}` landing | An attacker who shoulder-surfs a contractor's invite link, then has their own session, could submit on behalf of the contractor | **M5.1:** the `/pulse/{token}` route is token-authoritative; the responder Postgres pool (`hr_dashboard_pulse_responder`) NEVER reads the session cookie. The authenticated landing GET checks the session and renders one of three modes — `invitee` (form + "Posting as <name>" banner), `wrong-account` (neutral page with sign-out, NO invitee name leaked), or `anonymous` (existing public form). Submit goes through the same `pulseRespond` service in every mode; the wrong-actor case can't structurally submit on behalf of the invitee because the responder pool doesn't honor session state. Tests: `TestPulseLanding_AuthenticatedAsDifferentActorShowsNeutral` (no name leak; no form render) + `TestPulseLanding_WrongActorPOSTRejectsOnInvalidToken`. |
| **(M5.1)** OAuth callback's pending-invite branch silently auto-creates `people` rows | Principle 5 broken; identity provisioning becomes attacker-controlled | **M5.1:** the claim branch NEVER creates `people` rows. The invitee row is pre-created by the inviter via `account_invite_create`; the claim branch only flips `auth_active=true` on an EXISTING row whose `invite_email` matches the claimed Google email. The `invites_lookup_pending_by_email` SECURITY DEFINER helper returns `(invitee_person_id, invite_id)` — neither row is created in that path. The static tripwire `TestInviteAPI_StaticHTML_TripwireHooks` scans for `auto_create` / `auto_provision` literals in the served HTML; the broader static-grep tripwire (slice F) covers the same vocabulary in the Go source. |
| **(M5.x PR B)** `SECURITY DEFINER` helper function without correctly pinned `search_path` (including `pg_temp`) | Two distinct shadow vectors. (a) Any role with `CREATE` on a schema earlier in the search path could shadow `public.people` / `public.person_capabilities` / etc. with a same-named table. (b) Any role with `TEMPORARY` privilege on the database (default for every role unless explicitly revoked) can `CREATE TEMP TABLE people` etc. — when `pg_temp` is NOT listed on the path, Postgres searches the caller's temp schema FIRST, ahead of every listed entry; when `pg_temp` is listed but at a non-final position (or as a duplicate with a trailing decoy), it still preempts every trusted schema that comes after its first occurrence. Helpers called from RLS policies (`m4_client_org_visible_to_contractor`, `m4_event_visible_to_contractor`, `m5_actor_is_active_admin`, `m5_actor_has_active_capability`, `invites_lookup_by_token_digest`, `invites_lookup_pending_by_email`, `invites_mark_seen`, `person_profiles_write_history`, plus the migration-007 `policy_helpers.is_authored_by_current_actor`) would then consult attacker-controlled tables and either bypass RLS gates or forge authorization decisions. | **M5.x PR B:** migration 039 pinned eight helpers to `pg_catalog, public`. Post-review migration 040 re-pinned every helper (the eight from 039 plus the migration-007 helper) to `pg_catalog, public, pg_temp` — `pg_temp` explicit at the END so it is searched LAST, not implicit-first. The durable mitigation is the tightened invariant test `TestSecurityDefinerFunctionsPinSearchPath`: queries `pg_proc` + `unnest(proconfig)`, fails the build unless every `prosecdef=true` function in a non-system schema has a `search_path=` entry that lists `pg_temp` EXACTLY ONCE, as the FINAL token. Three failure modes are surfaced separately: (a) no `search_path=` entry at all; (b) `search_path=` set but `pg_temp` not mentioned; (c) `pg_temp` not exclusively final (single non-final position OR duplicate with trailing decoy — Postgres binds the first occurrence, so the trailing duplicate is a no-op). The migrations are the one-shot catch-up; the lint prevents the next regression. |
| **(M5.x PR B)** Coaching-note encryption key (`HR_COACHING_NOTE_KEY`) bound as a SQL parameter to `pgp_sym_encrypt` / `pgp_sym_decrypt` | Verbose query logging (`log_statement IN ('all','mod')` / `log_min_duration_statement = 0`), `auto_explain.log_parameters=on`, or an `EXPLAIN ANALYZE` issued against a runtime query would expose the literal key value to any reader of Postgres logs, slow-query collectors, or downstream log aggregators. The key is also used by the responder Postgres pool (`hr_dashboard_pulse_responder`) when a contractor submits a free-text pulse answer — that pool can connect to a different Postgres or use different role-level GUCs. | **M5.x PR B:** the key is bound once per transaction via `SELECT set_config('app.coaching_key', $1, true)` (alongside the existing `app.actor_id` / `app.purpose` / `app.request_id` bindings) and referenced in SQL as `pgp_sym_encrypt(:plaintext, current_setting('app.coaching_key'))`. The literal key value never appears in a SQL statement string a query log would capture. A prod-only startup tripwire (`audit.StartupLoggingCheck`) refuses to boot in `HR_ENV=production`/`prod` when the connected Postgres reports `log_statement IN ('all','mod')` OR `log_min_duration_statement = 0` OR `auto_explain.log_parameters = on` (probed directly via `SHOW`; absent extension surfaces as Postgres error code `42704` and is correctly classified as "not loaded"). Post-review the check is run on BOTH the app pool AND the pulse-responder pool — either pool failing refuses boot. In non-prod the same probe emits a non-fatal advisory line. Ciphertext format is unchanged; pre-PR-B and post-PR-B rows decrypt identically. Per-purpose subkeys + KMS-rooted envelope encryption remain on the long-term hardening list. |
| **(M5.x PR C)** API JSON request decoder accepts unknown / extra fields, silently dropping them and binding only the recognised ones | Future struct additions become a privilege-escalation vector: an old client (or a malicious one) sends `{"is_admin": true}` or `{"actor_override_id": "..."}` against a request struct that later grows such a field. Today no struct carries privilege bits, but the pattern is the bug — adding one in the future would silently activate every old call site as an attack surface. The audit trail captures the resolved request, not the raw body, so the over-bind would not surface in logs. | **M5.x PR C:** every `json.NewDecoder(r.Body).Decode(...)` call site is migrated to a shared `api.decodeJSON` helper that (a) sets `DisallowUnknownFields` so unknown / extra JSON keys produce 400, and (b) wraps the body in `http.MaxBytesReader` with a 64 KiB default cap so a maliciously large body fails fast rather than exhausting memory. The "best-effort" call sites (`POST /api/redaction-queue/{requestId}/reject`, `POST /api/sources/{id}/redact`, `POST /api/invites/{id}/revoke` etc. — anywhere an empty body is intentionally allowed) get the same strictness when a body IS present; empty / no-body remains valid where the handler's design says so. A grep-based invariant test fails the build if any production Go file under `internal/api/` still calls `json.NewDecoder(...).Decode` directly. |
| **(M5.x PR C)** `Content-Type: application/json` (or `image/jpeg` for served photos) sent without `X-Content-Type-Options: nosniff` | A browser (especially older IE quirks-mode and certain CDN / proxy paths) is free to MIME-sniff the response and reinterpret HR-content bytes as HTML or script. A coaching-note body containing `<script>alert(1)</script>` returned as JSON would render as HTML if the browser elected to sniff. The photo handler returning attacker-uploaded bytes labelled `image/jpeg` is the same shape — without `nosniff` the browser can override the label. | **M5.x PR C:** the shared `writeJSON` helper at `internal/api/errors.go` sets `X-Content-Type-Options: nosniff` on every JSON response — this propagates to all ~65 callsites (every `write*` helper routes through it). The profile-photo GET handler explicitly sets `nosniff` alongside its `image/jpeg` content type. A response-header invariant test issues HEAD probes against representative JSON endpoints and the photo route, failing the build if any response surface lacks `nosniff`. |
| **(M5.x PR C)** Profile-photo `GET /api/profile-photos/{personId}/{filename}` deny ordering is a 404-timing oracle | The handler ran a filename regex check BEFORE the audited `ReadPersonProfileAudited` call. A junk-filename request 404'd instantly; a well-formed-filename / wrong-person request 404'd only after a DB roundtrip. An attacker iterating `(personID, plausible-filename)` tuples can distinguish "no such file" (instant) from "you can't see this person" (slower), inferring which contractors are in the lead's stewardship without ever seeing a successful response. The 404 body is uniform, but the timing isn't. | **M5.x PR C:** the handler is reordered to call `ReadPersonProfileAudited(personID)` IMMEDIATELY after parsing the UUID and BEFORE the filename regex check, the stored-URL match check, and the file-open step. Every denial path now goes through the same audited DB call, so the timing-shape is uniform regardless of which subsequent check would have rejected. The audited call is also the gate that produces the audit row — a request with a valid `personID` and any further problem (junk filename, mismatched URL, missing file) still writes an audit row scoped to that person, which is the correct posture: the actor's *intent to access this person's photo* is the audited event, regardless of whether the file ultimately served. A `personID` that fails to parse remains a fast 404 with no audit, consistent with the PR A principle that junk-shape paths are not "intent against a specific resource." |
| **(M5.x PR C)** `person_profiles.profile_photo_url` CHECK permits any `/api/profile-photos/%` path regardless of which row | A successful SQL injection elsewhere, a future admin-tool bug, or a faulty backfill could write a row where `person_profiles.person_id = X` but `profile_photo_url = '/api/profile-photos/Y/<filename>'`. The GET handler's defense-in-depth `expected = "/api/profile-photos/" + personID + "/" + filename` check would refuse to serve the file (so the data is not leaked), but the database row is in an internally inconsistent state — a future caller that trusts the column without re-validating could leak it. The constraint should structurally prevent the row from existing. | **M5.x PR C:** migration 041 drops `person_profiles_photo_url_shape` and re-adds it as `person_profiles_photo_url_row_bound` with the tightened check: `profile_photo_url IS NULL OR profile_photo_url = '' OR profile_photo_url LIKE 'https://%' OR profile_photo_url = '/api/profile-photos/' || person_id::text || '/%'` — the managed-path branch now requires the URL match the row's OWN `person_id`. The `LIKE` operator on a concatenated literal is supported by Postgres and the constraint is evaluated per-row, so the row is rejected at INSERT / UPDATE time. The service-layer photo-URL validator at `internal/profiles/photo_url.go` remains the tighter shape gate (it also pins the file name); the DB constraint is the floor that no caller can bypass. |

## Residual Risks

- **Policy owner conflict (owner: interim policy owner).** Ivan is interim policy owner and may also operate the system. Mitigation: weekly written review artifacts until delegated; review on 2026-06-11 to assess whether delegation is needed.
- **Private notes remain legally discoverable and culturally sensitive (owner: policy owner).** Mitigation: product copy and lead training must say "write as if eventually disclosed."
- **Encryption does not protect metadata (owner: system operator).** Mitigation: metadata remains queryable but access-controlled and audited; metadata-only inference risk accepted.
- **Contractor-visible v1 is not in M1 (owner: policy owner).** Mitigation: v0.5 cannot add new features until contractor UI, consent UX, and subject audit view are approved (per Doc 1 principle 4).
- **Single-owner break-glass review (owner: interim policy owner).** Self-review of own break-glass events is structurally weak. Mitigation: written artifact per event, calendar enforcement, delegate review path as soon as a second trusted reviewer exists.
- **(M3.2a) Dual-role aggregation by the lead (owner: policy owner).** A single human acts as both the coach (writes notes) and the survey reader (reads pulse free-text). The product surfaces are visually distinct and audited separately, but nothing in the dashboard prevents the human in the loop from informally compiling a "what did Aurora say in her pulses?" mental file. Mitigation: (1) Amendment 1 forbids any UI affordance that aggregates / summarises / "themes" free text — the lead reads verbatim entries one at a time, each behind an audited fetch; (2) the audit log makes the aggregation visible after the fact (frequent same-contractor `pulse_view_content` reads are a signal); (3) lead training + product copy reinforce that pulse data is a check-in loop, not a performance instrument. Structural mitigation requires a second-reader / consent-mediated path, which is out of scope for v0.5.
- **(M3.2a) Pulse contractor-facing surface is the FIRST unauthenticated POST in the system (owner: policy owner).** The `/pulse/{token}` route accepts an unauthenticated form submission. Mitigations: per-IP rate limit on the route; per-prefix request-log redaction; conservative response headers (`Cache-Control: no-store`, `Referrer-Policy: no-referrer`, `X-Frame-Options: DENY`, restrictive CSP); single-use single-purpose tokens; the dedicated `hr_dashboard_pulse_responder` Postgres role has SELECT/UPDATE on `pulse_invitations`, INSERT on `pulse_responses`, SELECT on `pulse_templates` / `pulse_questions`, and a scoped SELECT on `people`. **(NEW-003, migration 042)** that `people` SELECT was originally `USING (true)` — a standing read over the entire identity table on the only internet-facing role; it is now `USING (id = app.actor_id AND role = 'service')`, so the role can read only a service-principal row matching its bound actor, never a human identity row. A compromise of this role therefore cannot dump personnel data. A future hardening pass should consider proof-of-work or rate-limit-by-token to bound abuse beyond per-IP.
- **(SEC-005, 2026-07-02) Recipient addresses are log-safe, not raw (owner: system operator).** Mail-delivery log lines (SMTP mailer, console mailers, pulse mailer) carry `LogSafeAddress(addr)` — the local part replaced by an 8-hex SHA-256 prefix, domain verbatim — never the full recipient address. The canonical address lives only in the `email_deliveries` row, where reads are access-controlled and audited. A tripwire test (`TestNoRawRecipientAddressInLogs`) fails the build if a production `slog` call receives a raw `ToEmail`/`ContractorEmail`. Residual: this is log hygiene, not anonymization — the domain stays visible and the 8-hex (32-bit) prefix is dictionary-matchable by anyone holding the org roster, so the guarantee is exactly "no raw recipient address in log lines", nothing stronger. The rendered message body written by dev-only console mailers still contains the address (production refuses ConsoleMailer at boot), and Postgres/HTTP-layer logs are governed by the existing logging tripwires, not by this helper.
- **(M5.1) Email-delivery bounce handling is deferred (owner: policy owner).** `email_deliveries.status='bounced'` is reserved in the enum, but no webhook handler exists in v1. A soft / hard bounce from the SMTP provider does NOT update the row; the operator sees the invite as `sent` even after the provider returned the email. Mitigations: every send writes `email_deliveries` BEFORE the SMTP DATA command so a synchronous failure is captured; the inviter sees the failed delivery row and can retry; the audit log carries the provider's short response. The bounce-webhook handler is in the open-follow-ups list (see M1-status).
- **(M5.1) Capability management is migration-role-only in v1 (owner: policy owner).** `invite_manager` is granted via direct INSERT on `person_capabilities` as the migration role. There is NO admin UI to grant or revoke a capability; in v1 the granter records their rationale in `granted_reason` (mandatory, 1..500 chars) when running the migration manually. Mitigation: the closed-set CHECK + `pc_grantor_distinct` invariant prevent self-grant; weekly written review (interim policy owner) verifies which capabilities exist in the live system. A future M5.2 slice would land the capability-management UI alongside its audit shape.
- **(M5.1) Bulk pulse `batchId` is observational, not durable (owner: policy owner).** The `batchId` returned by `POST /api/teams/{teamId}/pulses` is the audit request_id bound on each per-recipient tx — no DB column joins on it today (design §7.3). Querying "all invitations from this send" requires inspecting structured logs OR diffing `pulse_invitations.sent_at` against the batch window. Mitigation: per-recipient `pulse_invitations` rows + each row's own state machine remain canonical; a future slice MAY promote `batchId` to a `pulse_send_batches` row if SOC-2 evidence requires the durable mapping. The bulk-pulse static-files tripwire forbids any `pulse_send_batches` / `survey_runs` reference in the served HTML, blocking accidental drift toward the promotion.
- **(M5.x PR B) Startup logging tripwire is application-layer only (owner: system operator).** The check covers a closed list of Postgres GUCs (`log_statement`, `log_min_duration_statement`, `auto_explain.log_parameters`). It does NOT detect: a custom `log_line_prefix` interpolating `%S`/`%T`; an external connection pooler (PgBouncer / pgpool) logging statement text upstream of Postgres; a Postgres extension loaded after server boot that re-enables verbose logging; replication / WAL streaming targets running their own statement capture. Operators are responsible for the network-layer / extension-layer / pooler settings. The application-layer tripwire is a defense against the most common deploy mistakes, not a security boundary. A future hardening item is a deploy-time policy check (Terraform / pulumi assertion) that the running Postgres has none of the above enabled at provisioning time.
- **(M5.x PR B) Per-purpose key separation and KMS-rooted envelope encryption remain deferred (owner: policy owner).** `HR_COACHING_NOTE_KEY` is still a single static value covering coaching notes + pulse free-text + lead-prep bodies + redaction-request justifications. PR B closes the SQL-parameter exposure path; it does NOT split the key by purpose, rotate it on a schedule, or root it in a KMS-managed master. Compromise of the single key still decrypts every encrypted body. Mitigation: production deploys MUST set the key via a sealed secret (Kubernetes Secret with `apparmor`/sealed-secrets, GCP/AWS secret manager, etc.); the `EnvConfig` startup check refuses to boot in prod when the key is the `.env.example` default or shorter than 16 chars. The per-purpose split is on the long-term roadmap (see M2.0+ hardening notes); shipping it requires a ciphertext format that carries a key identifier, which is a non-trivial migration.
