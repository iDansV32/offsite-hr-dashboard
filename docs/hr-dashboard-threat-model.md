# HR/Coaching Dashboard — Threat Model

*v1.0 — 2026-05-11. Interim policy owner: Ivan. Review date: 2026-06-11 or before Milestone 1 launch, whichever comes first.*

> **Provenance.** Copied verbatim from the Phase 0 design conversation
> at [`offsite-cs-wiki-mvp/docs/hr-dashboard-threat-model.md`](../../offsite-cs-wiki-mvp/docs/hr-dashboard-threat-model.md)
> on M2.5 (2026-05-11). The Phase 0 file is preserved as the historical
> original. This in-repo copy is the canonical version going forward.
> Amendments land here first; the Phase 0 file is not edited.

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

## Residual Risks

- **Policy owner conflict (owner: interim policy owner).** Ivan is interim policy owner and may also operate the system. Mitigation: weekly written review artifacts until delegated; review on 2026-06-11 to assess whether delegation is needed.
- **Private notes remain legally discoverable and culturally sensitive (owner: policy owner).** Mitigation: product copy and lead training must say "write as if eventually disclosed."
- **Encryption does not protect metadata (owner: system operator).** Mitigation: metadata remains queryable but access-controlled and audited; metadata-only inference risk accepted.
- **Contractor-visible v1 is not in M1 (owner: policy owner).** Mitigation: v0.5 cannot add new features until contractor UI, consent UX, and subject audit view are approved (per Doc 1 principle 4).
- **Single-owner break-glass review (owner: interim policy owner).** Self-review of own break-glass events is structurally weak. Mitigation: written artifact per event, calendar enforcement, delegate review path as soon as a second trusted reviewer exists.
