# M2 checkpoint

_2026-05-11._

The hardening run that started after M1 acceptance has landed five
slices plus a follow-up log. This document is the trust-state snapshot
at that pause point. It exists so whichever direction comes next —
product work, more hardening, or governance documentation — is chosen
with the whole picture in view, not just the most recent commit.

This is a checkpoint, not a release. The prototype is **still not
production HR-ready**, and treating it as if it were just because the
browser flows are smooth is the failure mode this document is here to
prevent.

---

## Now complete enough

Hardening and governance work that has landed since M1 acceptance:

| Slice | Trust gain |
|---|---|
| M2.0a — production safety rails | `api.NewServer` refuses to boot in production-tagged envs unless every invariant holds (dev auth off, Google OAuth fully configured, hosted domain set, Secure cookies, strong encryption key, no `.env.example` DB URLs). |
| M2.0b — CSRF + rate limiting | Per-session synchronizer token on all writes; method-aware middleware; in-memory token-bucket limits on auth flow + write endpoints. |
| M2.0c — structured logs + health | Body-blind structured log line per request (`method / path / status / duration_ms / request_id / actor_id / auth_mode / rate_limited`). Panic recovery with request_id correlation. `/healthz` + `/readyz`. JSON logs in staging/prod. |
| M2.1 — policy-owner redaction queue | First policy_owner surface. Pending queue + audited detail read (decrypted body + justification) + approve/reject. Body and justification absent from list shape. |
| M2.1 follow-ups | Three concrete items logged at acceptance time. Two closed in M2.2a + M2.2b. |
| M2.2a — reviewer separation + history | Policy_owner cannot resolve a request they submitted (service-layer + DB-level `WITH CHECK`). Resolved history endpoint + UI tab. |
| M2.2b — audit target refinement | `audit.DeciderExtras` can now override `RecordID`; review audit rows point at the canonical `timeline_entry.id`. |
| M2.2c — resolution categories + notes | Approve and reject both require a category from a six-value enum. Optional internal notes encrypted at rest. Resolved tab surfaces classification. |

### The product loops that work end-to-end today

**Lead loop.** Google SSO (or local dev-auth) → assigned-contractor list → audited timeline → write notes (shared or restricted) → corrections (no rewriting of history) → submit redaction request with reason + optional justification → see pending state on the note → see tombstone after policy_owner acts → sign out.

**Policy_owner loop.** Sign in → Pending queue (metadata only) → click into audited detail (decrypted body + justification) → choose Reject + category, or Approve & redact + category + optional encrypted notes → item moves to Resolved tab → Resolved history shows outcome pill + lead's claimed reason + policy_owner's classification.

Every read of coaching content is audited. Every write commits its decision row in the same transaction as the data change. Encryption at rest is consistent across note bodies, redaction justifications, and resolution notes. Defence-in-depth is the pattern (service-layer + DB-level RLS) on every state change.

---

## Still not production HR-ready

Listed roughly in priority order if HR adoption were on the calendar.
None of these are blocking the current prototype loop; all of them
are blocking real HR data.

### Governance (paper, not code)
1. **Written policy on justification visibility.** Decrypted justification is currently visible to any policy_owner on the detail panel. Prototype-acceptable; production needs the rule documented + a role-tier (e.g. `policy_owner_senior`) if the org's policy requires it. Remaining M2.1 follow-up.
2. **Written retention policy.** `retention_class` is stored but not enforced.
3. **DPIA / data-protection assessment.** Formal sign-off for the categories of subjective coaching observations this stores.
4. **Subject-access procedure.** Who runs the export, what's included, how decryption works, what the export itself audits to.
5. **Right-to-erasure procedure.** Tombstone vs. true deletion vs. key-shred. The code supports tombstone today; the policy decision is pending.

### Workflow
6. **Second-reviewer flow.** A real workflow redesign — the state machine grows from `pending → redacted/rejected` to roughly `pending → recommended → finalized`. Worth its own design pass before schema. Not just "add a column."

### Security & ops
7. **Key management.** `HR_COACHING_NOTE_KEY` to KMS / secret manager with rotation; per-purpose subkeys so a body-key compromise doesn't expose justifications or resolution notes.
8. **Audit export.** Append-only sink outside the application DB so a DB compromise can't rewrite history.
9. **Backup + restore drill, including the encryption key.** A backup you can't decrypt is not a backup.
10. **Rate limiting at scale.** Current limiter is single-process / in-memory; multi-replica needs a shared backing store (Redis, etc.).
11. **Trusted-proxy story** for inbound `X-Request-Id` / source IP honouring.
12. **Accessibility audit.** Focus order, contrast, screen-reader labels.
13. **Deployment.** Container image, secrets injection, reverse-proxy config, TLS termination, migration runbook.

---

## What's currently strongest

The lead+policy_owner trust loop. The pieces fit:

- Every coaching content read produces paired authorization + delivery audit rows.
- Every state-changing write commits its audit row in the same transaction.
- Encryption-at-rest applies consistently to bodies, justifications, and resolution notes.
- The "uniform 404" pattern hides queue + detail surfaces from non-policy_owner actors, including from the lead who submitted the request.
- Defence-in-depth: every important rule is enforced in both the service-layer decider AND a DB-level policy / constraint. RLS + role + purpose + FORCE RLS on every sensitive table; CHECK constraints on outcomes; UNIQUE on resolution per request; WITH CHECK on self-review.
- HTTP surface gives clean machine signals (`X-Request-Id` correlation, JSON error envelope, 429 + `Retry-After`).

## What's weakest

Everything downstream of the data being captured. There is no contractor-facing view, no AI integration, no export path, no metrics, no real deployment story. These are deferred deliberately — adding them on top of unclear governance is the failure mode this checkpoint exists to flag.

---

## Recommended next move

**Source attachment / source-backed coaching.**

Fits the original trust model (coaching notes grounded in evidence rather than opinion), strengthens the lead-side without introducing model risk, and stays on the lead-side of the surface — no new policy chrome to lock down before shipping.

AI drafting (rule zero) and contractor-facing surfaces both add a class of risk the current loop doesn't yet have:

- AI: the human-promotion-only rule needs a UI surface, a draft-not-saved persistence model, and an audit story for the promote step itself.
- Contractor: needs the access-review and consent-revocation product flows that don't exist yet, and a written policy on what a subject can and can't see.

Both should follow source attachment, not precede it.

---

## What this document is not

A release sign-off. A safety claim. A list of every bug.

It is a deliberate pause at a coherent stopping point so the next slice is chosen from a clear ground state — not from "what's the most recent commit" momentum.
