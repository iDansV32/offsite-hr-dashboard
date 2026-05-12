---
# SIGNED — Template C (owner/operator risk-accepted).
#
# Approval basis: the operator owns the Moonshot AI account
# used by this dashboard. The dashboard calls Moonshot's
# Kimi K-series chat completions API (OpenAI-compatible) to
# generate the lead-prep review (M3.4.1 Stage 4). No separate
# DPA was reviewed. The operator accepts the residual risk
# explicitly and binds the application-layer safety controls
# documented in the `notes:` field below.
#
# See docs/m3-posture-check.md "Approval-basis options" for
# Template definitions. The notes: field below documents
# what this signoff specifically rests on (and what it does
# NOT rest on) so a future reviewer or auditor can read the
# basis without ambiguity.

# Vendor identifier — Moonshot AI is the company that ships
# the Kimi K-series models. "kimi" is the product line; the
# vendor is the right level for the posture file's identity.
provider: moonshot

# The exact model id the deployment will be wired to use.
# Must match the M3_POSTURE_LLM_MODEL_ID env var at deploy.
# The gate refuses on a mismatch — this is the lever that
# prevents silent model-drift across deploys (a future
# upgrade to e.g. "kimi-k3" requires re-signing the posture).
model_id: kimi-k2.5

# Template C signoff: the boolean is `true` because the
# operator has accepted the risk basis explicitly in the
# notes: field below. The OR-shaped field name does NOT by
# itself permit indefinite retention; the operator policy
# in docs/m3-posture-check.md "Approval-basis options" is
# the binding interpretation. A rename to a clearer field
# name is logged as M3.0a.1 in docs/M1-status.md.
zero_retention_or_no_training: true

# The signing operator. Per docs/hr-dashboard-threat-model.md
# residual risks, Ivan is the interim policy owner.
approved_by: "Ivan"

# Sign-off date. Operator accepted owner/operator risk on
# this date.
approved_at: 2026-05-12

# Calendar expiry, ~3 months per docs/m3-posture-check.md.
# Re-verification at this date should check that the basis
# below is still true: still owns the Moonshot account, scope
# unchanged, application-layer controls still binding. If
# any of those drift, this signoff must be re-stated or
# re-templated.
expires_at: 2026-08-12

notes: |
  Approval basis: Template C — owner/operator risk-accepted.
  See docs/m3-posture-check.md "Approval-basis options".

  What this signoff rests on (operator declarations):
    1. No separate DPA reviewed. This is NOT a Template A
       (true zero retention) or Template B (bounded retention
       + no-training) signoff. We did not negotiate or read
       a signed data-processing agreement with Moonshot AI.
       Whatever retention / training stance Moonshot's
       standard published terms describe is the contractual
       baseline.
    2. Owner/operator accepts Moonshot account terms. The
       operator (Ivan) owns the Moonshot account in use; the
       account operates under Moonshot's standard published
       terms.
    3. The API is called only for lead-prep generation. M3.4.1
       Stage 4 is the single surface that sends content to
       this vendor. No metadata sync, no transcript display,
       no Fireflies summary surface touches Moonshot — those
       are Fireflies-native paths gated by the Fireflies
       posture (providers/fireflies/posture.md).
    4. Generation is lead-triggered only. Per M3.4 v1.2 §2,
       no background polling, no auto-generation on page
       load. A Moonshot API call happens ONLY when a lead
       clicks "Generate lead prep" on a specific meeting.
    5. Data classes sent per generation (M3.4 design §3):
         * Transcript sentences for a SINGLE Fireflies meeting
           that the lead has already audit-loaded.
         * Speaker labels (verbatim from Fireflies; NOT joined
           to people.id — M3.4.1 §12 binding).
         * Meeting metadata sufficient for the model to
           reason about the meeting (title, duration, date,
           organiser).
         * NO contractor profile, NO prior coaching notes,
           NO HR record content. Rule Zero binding.

  Application-layer safety controls (binding for any code
  that runs under this signoff):
    - Single-meeting scope: never multi-meeting batches.
    - Verified-email attendance match upstream (M3.4 v1.1
      hard constraint).
    - Lead-triggered generation only (M3.4 v1.2 §2).
    - Structured review artifact with exactly six locked
      labels (M3.4.1 §5d.i): Client signals · Wins to
      reinforce · Follow-up questions · Possible friction ·
      Unanswered items · Next 1:1 prompts.
    - Banned vocabulary scan (M3.4.1 §5d.ii): no sentiment,
      score, risk, ranking, performance, evaluation labels
      in the model's output OR the surfaced UI.
    - Evidence discipline (M3.4.1 §5d.iii): every claim
      carries a timestamp + ≤200-char verbatim quote.
      No evidence → item rejected at generation time.
    - 7-day TTL on the persisted artifact (M3.4 v1.2 §1).
    - Encrypted at rest in our DB (same key as M1 coaching
      note bodies, per M3.0 design v1.1).
    - Model visibility on every panel ("Generated by
      moonshot · kimi-k2.5 · expires in N days"; M3.4 v1.2
      §3).
    - Nudge copy on "Use in note" staging: "Review and
      rewrite in your own words before saving." Saved
      coaching notes are lead-authored — no AI-authored
      flag, no provenance column (M3.4.1 scope binding).
    - Audit per generation (M3.4 v1.2 §5): one
      audit.write_attempts row per Generate; one
      audit.transcript_fetches row per upstream Fireflies
      fetch that fed the generation; one audit.ReadRecord
      pair per lead-read of the artifact.

  Threat-model context: this signoff inherits the abuse
  paths documented in docs/M3.4.1-meeting-detail-page-design.md
  §8 (discoverability hub, copy-paste laundering,
  URL-tampering) AND the M3.4 v1.2 threat-model delta in
  docs/M3.4-call-review-design.md §"Threat-model delta".
  Accepts the "AI draft becomes hidden judgment" residual
  risk named in docs/hr-dashboard-threat-model.md.

  Re-verification at expiry (2026-08-12): confirm that the
  five operator declarations above are still true. If
  Moonshot relationship, account ownership, or scope drift,
  this signoff must be re-stated or re-templated.

  Signed: Ivan, 2026-05-12.
---

# Provider posture: Moonshot AI / Kimi K-series (SIGNED — Template C)

> **Signed 2026-05-12 by Ivan under Template C
> (owner/operator risk-accepted).** See the frontmatter
> `notes:` for the binding declarations + application-layer
> safety controls this signoff rests on. The CI gate
> (`make m3-posture-check`) now passes in multi-posture
> mode (`M3_REQUIRED_POSTURES=fireflies,llm`) alongside
> the Fireflies posture signed in c88f0a0.

## Vendor identity + product

- Vendor: **Moonshot AI** (Kimi K-series chat models).
- Product / API: Moonshot's OpenAI-compatible chat
  completions endpoint at `https://api.moonshot.ai/v1`.
- Model: **kimi-k2.5**. Pinned via frontmatter `model_id`
  + `M3_POSTURE_LLM_MODEL_ID` env var (gate refuses
  mismatch).
- Surfaces we depend on:
  - Single chat completion per lead-triggered review
    (M3.4 v1.2 §2 — generation is lead-triggered only,
    never auto / background).
- Existing integration today: the operator already runs
  Moonshot in a separate project at
  `/Users/ivandans/offsite/webexec/`. The HR dashboard
  reuses the env-var convention from that project
  (KIMI_API_KEY, KIMI_API_BASE, KIMI_MODEL,
  KIMI_TIMEOUT_S) so one secret + one mental model
  governs both consumers.

## Retention / no-training posture (Template C — owner-risk-accepted)

> **No separate DPA was reviewed.** Template C signoff.
> The operator owns the Moonshot account and accepts the
> residual risk that Moonshot's standard published terms
> govern retention and training. If/when a real DPA review
> happens, this section gets restated under Template A or B
> and `expires_at` re-anchored to the DPA execution date.

- Retention policy: **operator-accepted under Moonshot's
  standard terms.** Not contractually bounded by us.
- No-training commitment: **operator-accepted under
  Moonshot's standard terms.** Not contractually bounded
  by us.
- Sub-processor list reference: Moonshot's published
  documentation (not reviewed line-by-line for this
  signoff).

## Data classes sent to vendor (per generation)

> Be specific. Every byte that crosses to Moonshot is
> documented here so a future auditor can reconcile the
> code's actual egress against the declared set.

- **Transcript sentences** for a SINGLE Fireflies meeting
  the lead requested via "Generate lead prep". Capped at
  ≤200 chars per quoted span (M3.4 v1.2 §6). No multi-
  meeting batches.
- **Speaker labels** for those sentences (verbatim from
  Fireflies; NOT joined to our people.id).
- **Meeting metadata** sufficient for the model to reason
  about context: title, duration, date, organiser email.
- **A structured prompt** describing the six locked output
  categories + the evidence-discipline contract. The
  prompt is content-equivalent to Rule Zero: instruct
  the model to NOT produce sentiment / score / risk /
  ranking / performance labels even if asked.

Not sent:
- Contractor profile (name beyond first name in the
  prompt is unnecessary; if needed, only the first name).
- Prior coaching notes.
- HR record content.
- Pulse responses.
- Any contractor-facing identifier (email, full name) that
  Moonshot doesn't need for reasoning.

## Compensating controls

- **Single-meeting scope** + **verified-email upstream
  match** (M3.4 v1.1 hard constraint) — Moonshot only sees
  meetings the dashboard's RLS already attributed to a
  contractor via verified email.
- **Lead-triggered generation only** (M3.4 v1.2 §2). No
  background polling.
- **Six locked output labels** (M3.4.1 §5d.i). The
  structured-output validator REJECTS any model response
  that uses a different category name OR any of the
  banned-vocabulary tokens.
- **Evidence discipline** (M3.4.1 §5d.iii). Every claim
  carries a timestamp + ≤200-char verbatim quote.
  "No evidence, no item" — rejected at generation time,
  not surfaced.
- **7-day TTL** on the persisted artifact (M3.4 v1.2 §1).
- **Encrypted at rest** with the same M1 pgcrypto key
  used for coaching note bodies.
- **Model visibility** in the UI: every panel header
  shows "Generated by moonshot · kimi-k2.5 · expires in
  N days" (M3.4 v1.2 §3).
- **Nudge copy** + **staging-only "Use in note"**: saved
  coaching notes are lead-authored. No AI-authored flag,
  no provenance column (M3.4.1 scope binding).
- **Audit per generation**: one `audit.write_attempts`
  row per Generate; one `audit.transcript_fetches` row
  per Fireflies fetch that fed the generation; one
  `audit.ReadRecord` pair per lead-read of the
  artifact.

## Threat-model delta references

- Existing threat model:
  [`docs/hr-dashboard-threat-model.md`](../../docs/hr-dashboard-threat-model.md).
  Especially the "AI draft becomes hidden judgment" abuse
  path — this is the one this signoff is responsible for.
- M3.4 v1.2 delta (drafted; lands in the canonical
  threat-model when Stage 4 is implementation-accepted):
  [`docs/M3.4-call-review-design.md`](../../docs/M3.4-call-review-design.md)
  §"Threat-model delta".
- M3.4.1 delta:
  [`docs/M3.4.1-meeting-detail-page-design.md`](../../docs/M3.4.1-meeting-detail-page-design.md)
  §8 (discoverability hub, copy-paste laundering,
  URL-tampering).
- Fireflies posture (paired with this one for Stage 4):
  [`../fireflies/posture.md`](../fireflies/posture.md).

## Approval calendar

- Approver: **Ivan** (frontmatter `approved_by`).
- Approval date: **2026-05-12** (frontmatter `approved_at`).
- Expiry: **2026-08-12** (frontmatter `expires_at`; ~3
  months per `docs/m3-posture-check.md` convention).
- Review cadence: at expiry, re-verify the five Template
  C declarations in the frontmatter `notes:` field. If
  any have drifted, re-state or re-template.

## Signoff record

**Signed 2026-05-12 by Ivan under Template C
(owner/operator risk-accepted).**

Basis (see frontmatter `notes:` for the full declaration):
- No separate DPA reviewed.
- Operator owns the Moonshot AI account.
- API called only for lead-prep generation (M3.4.1 Stage 4).
- Generation lead-triggered only.
- Data classes restricted to single-meeting transcript +
  metadata + structured prompt (no prior coaching notes,
  no HR record, no contractor profile beyond what's
  needed).

Application-layer safety controls bind regardless of the
template (six locked labels, banned vocabulary, evidence
discipline, 7-day TTL, encrypted at rest, model visibility,
staging-only "Use in note", audit per generation).

This signoff unblocks **M3.4.1 Stage 4** (lead-prep
assessment) in combination with the already-signed
Fireflies posture. The pair must both pass
`make m3-posture-check` in multi-posture mode
(`M3_REQUIRED_POSTURES=fireflies,llm`) for Stage 4 to be
deployable.
