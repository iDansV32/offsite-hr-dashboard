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
