# HR/Coaching Dashboard — Threat Model

*v1.1 — 2026-05-12 (M3.2a pulse delta). Interim policy owner: Ivan. Review date: 2026-06-11 or before Milestone 1 launch, whichever comes first.*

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

## Residual Risks

- **Policy owner conflict (owner: interim policy owner).** Ivan is interim policy owner and may also operate the system. Mitigation: weekly written review artifacts until delegated; review on 2026-06-11 to assess whether delegation is needed.
- **Private notes remain legally discoverable and culturally sensitive (owner: policy owner).** Mitigation: product copy and lead training must say "write as if eventually disclosed."
- **Encryption does not protect metadata (owner: system operator).** Mitigation: metadata remains queryable but access-controlled and audited; metadata-only inference risk accepted.
- **Contractor-visible v1 is not in M1 (owner: policy owner).** Mitigation: v0.5 cannot add new features until contractor UI, consent UX, and subject audit view are approved (per Doc 1 principle 4).
- **Single-owner break-glass review (owner: interim policy owner).** Self-review of own break-glass events is structurally weak. Mitigation: written artifact per event, calendar enforcement, delegate review path as soon as a second trusted reviewer exists.
- **(M3.2a) Dual-role aggregation by the lead (owner: policy owner).** A single human acts as both the coach (writes notes) and the survey reader (reads pulse free-text). The product surfaces are visually distinct and audited separately, but nothing in the dashboard prevents the human in the loop from informally compiling a "what did Aurora say in her pulses?" mental file. Mitigation: (1) Amendment 1 forbids any UI affordance that aggregates / summarises / "themes" free text — the lead reads verbatim entries one at a time, each behind an audited fetch; (2) the audit log makes the aggregation visible after the fact (frequent same-contractor `pulse_view_content` reads are a signal); (3) lead training + product copy reinforce that pulse data is a check-in loop, not a performance instrument. Structural mitigation requires a second-reader / consent-mediated path, which is out of scope for v0.5.
- **(M3.2a) Pulse contractor-facing surface is the FIRST unauthenticated POST in the system (owner: policy owner).** The `/pulse/{token}` route accepts an unauthenticated form submission. Mitigations: per-IP rate limit on the route; per-prefix request-log redaction; conservative response headers (`Cache-Control: no-store`, `Referrer-Policy: no-referrer`, `X-Frame-Options: DENY`, restrictive CSP); single-use single-purpose tokens; the dedicated `hr_dashboard_pulse_responder` Postgres role has SELECT/UPDATE on `pulse_invitations` and INSERT on `pulse_responses` and nothing else. A future hardening pass should consider proof-of-work or rate-limit-by-token to bound abuse beyond per-IP.
