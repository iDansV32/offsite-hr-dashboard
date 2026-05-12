---
# SIGNED — Template C (owner/operator risk-accepted).
#
# Approval basis: the operator owns the Fireflies account; the
# meetings displayed by this dashboard are already recorded in
# Fireflies under Fireflies' standard account terms; the
# dashboard is a viewer over Fireflies-held content shown to
# the assigned lead only. No separate DPA was reviewed. The
# operator accepts the residual risk explicitly.
#
# See docs/m3-posture-check.md "Approval-basis options" for
# Template definitions. The notes: field below documents what
# this signoff specifically rests on (and what it does NOT rest
# on) so a future reviewer or auditor can read the basis without
# ambiguity.

# Vendor identity. Fireflies is the SaaS transcript provider the
# dashboard already integrates with for M3.1a meeting metadata
# (read-only). M3.1b and M3.4 extend that integration to AI-
# derived content + transcript-sentence retrieval respectively.
# The vendor name is settled; the posture is what's under review.
provider: fireflies

# The Fireflies endpoint the analytical surfaces depend on. M3.4
# fetches transcript sentences via the documented GraphQL
# transcripts query (see docs/M3.0-fireflies-design.md v1.1).
# M3.1b (when it ships) consumes Fireflies' own AI summary fields
# from the same endpoint. The string below must match the value
# the deployment is wired to via M3_POSTURE_FIREFLIES_MODEL_ID
# (or M3_MODEL_ID in single-posture mode).
model_id: fireflies-transcript-api

# Template C signoff: the boolean is `true` because the operator
# has accepted the risk basis explicitly in the notes: field
# below. Read the OR in the name as the design's binary gate;
# the actual policy interpretation (Template A/B/C) lives in
# docs/m3-posture-check.md "Approval-basis options" and in the
# notes: field below. A rename to a clearer field name is logged
# as M3.0a.1 in docs/M1-status.md.
zero_retention_or_no_training: true

# The signing operator. Per docs/hr-dashboard-threat-model.md
# residual risks, Ivan is the interim policy owner.
approved_by: "Ivan"

# Sign-off date. The operator accepted owner/operator risk on
# this date.
approved_at: 2026-05-12

# Calendar expiry, ~3 months per docs/m3-posture-check.md.
# Re-verification at this date should check that nothing about
# the operational basis has changed: still owns the Fireflies
# account, meetings still in Fireflies, dashboard scope
# unchanged. If any of those drift, this signoff must be
# re-stated or re-templated (e.g., move to Template A/B if a
# DPA review later happens).
expires_at: 2026-08-12

# Free-form notes for human reviewers. The gate ignores this
# field — it's audit context. Replace these placeholders with
# real references when finalising.
notes: |
  Approval basis: Template C — owner/operator risk-accepted.
  See docs/m3-posture-check.md "Approval-basis options".

  What this signoff rests on (operator declarations):
    1. No separate DPA reviewed. This is not a Template A
       (true zero retention) or Template B (bounded retention
       + no-training) signoff. We did not negotiate or read a
       signed data-processing agreement with Fireflies.
    2. Owner/operator accepts Fireflies account terms. The
       operator (Ivan) owns the Fireflies account in use; the
       account operates under Fireflies' standard published
       terms.
    3. Meetings are already recorded and available in
       Fireflies. The dashboard does not cause new content to
       enter Fireflies; it reads what is already there.
    4. Dashboard is displaying Fireflies-held content to the
       assigned lead only. RLS scopes visibility to leads with
       an active relationship to the contractor; the M3.4 v1.1
       hard constraint (verified-email attendance matching
       only) bounds which meetings appear at all.
    5. No transcript persistence in our DB for M3.4.1 Stage 3.
       Transcript bodies are fetched on demand, held in
       process memory for one render, and never persisted.
       Audit rows record bytes-fetched + outcome only.

  Application-layer safety controls (binding for any code that
  runs under this signoff):
    - Verified-email matched meetings only (M3.4 v1.1).
    - Assigned lead only (RLS on meeting_records joins through
      active relationships).
    - Audited fetches: each transcript pull lands an
      audit.transcript_fetches row (no body, only bytes +
      outcome).
    - Fetched on demand: no background polling or bulk pull.
    - No transcript body stored in our DB.
    - No sentiment / performance / risk / score / ranking /
      evaluation surfacing (banned by M3.4.1 §5d.ii product-
      copy tripwire and Rule Zero).
    - No contractor-facing surface (M1 invariant; reiterated
      by M3.4.1 §12 out-of-scope list).

  Threat-model context: this signoff inherits the abuse paths
  documented in docs/M3.4.1-meeting-detail-page-design.md §8
  (discoverability hub, copy-paste laundering, URL-tampering
  cross-tenant view) and accepts the residual risks named in
  docs/hr-dashboard-threat-model.md.

  Re-verification at expiry (2026-08-12): confirm that all
  five operator declarations above are still true. If any have
  drifted (Fireflies relationship changes, account ownership
  changes, scope expands), this signoff must be re-stated or
  re-templated.

  Signed: Ivan, 2026-05-12.
---

# Provider posture: Fireflies (SIGNED — Template C)

> **Signed 2026-05-12 by Ivan, Template C (owner/operator
> risk-accepted).** See the frontmatter `notes:` for the
> binding declarations + safety controls this signoff rests
> on. The CI gate (`make m3-posture-check`) now passes.

## Vendor identity + product

- Vendor: **Fireflies.ai** (transcript SaaS).
- Surfaces we depend on:
  - GraphQL `transcripts` query (meeting metadata for M3.1a;
    transcript sentences on demand for M3.4).
  - GraphQL `transcripts[].summary` / `action_items` fields for
    M3.1b (currently blocked behind this same posture).
- Existing integration today: M3.1a metadata ingest (see
  `internal/meetings/`). Verified-email attendee matching is
  the gating join (see the M3.4 v1.1 hard constraint).

## Retention / no-training posture (Template C — owner-risk-accepted)

> **No separate DPA was reviewed.** Template C signoff. The
> operator owns the Fireflies account and accepts the
> residual risk that Fireflies' standard published terms
> govern retention and training. If/when a real DPA review
> happens, this section gets restated under Template A or B
> and `expires_at` re-anchored to the DPA execution date.

- Retention policy: **operator-accepted under Fireflies'
  standard terms.** Not contractually bounded by us.
- No-training commitment: **operator-accepted under
  Fireflies' standard terms.** Not contractually bounded
  by us.
- Sub-processor list reference: Fireflies' published trust
  documentation (not reviewed line-by-line for this signoff).

## Data classes sent to vendor (REVIEWER TO COMPLETE)

> Be specific. The CI gate refuses without this section filled
> in — but the body fields don't move the gate; the frontmatter
> does. The body's purpose is the audit trail.

- M3.1a (metadata only — read-only against `transcripts` query):
  meeting id, title, dateString, duration, organizer_email,
  meeting_attendees[].email + displayName, transcript_url,
  meeting_link, is_live.
- M3.4 (on demand): transcript sentences for the SINGLE meeting
  the lead requested, identified by `fireflies_meeting_id`. No
  cross-meeting sweeps; no bulk transcript ingest.
- M3.1b (when it ships): `summary.overview`,
  `summary.action_items`, `summary.keywords`, `summary.outline`.
  Encrypted at rest in our DB; same posture gate as this one.

## Compensating controls

- **Verified-email attendee matching** is the only join used to
  attribute a Fireflies meeting to a contractor's profile (see
  `docs/M3.4-call-review-design.md` §"Hard constraint" and the
  M3.1a tripwire tests `TestListForContractor_TitleMatchAloneIsInsufficient`
  + `TestClassify_DoesNotInferSubjectFromTitle`). Title / name /
  email-string-in-title coincidence is structurally rejected.
- **No transcript-body storage** (M3.4 design §1, §3): the
  analytical model is fed transcript sentences in process memory
  for one generation request; only the structured review
  persists, encrypted, 7-day TTL.
- **Audit per fetch** (M3.4 design §5): every transcript fetch
  produces an `audit.transcript_fetches` row recording bytes
  fetched + outcome — never content. (Schema lands when M3.4.2
  ships.)

## Threat-model delta references

- Existing threat model: [`docs/hr-dashboard-threat-model.md`](../../docs/hr-dashboard-threat-model.md).
- M3.4 delta (drafted; not yet merged into the canonical file):
  see [`docs/M3.4-call-review-design.md`](../../docs/M3.4-call-review-design.md)
  §"Threat-model delta (proposed; lands when M3.4 is approved)."
  When the M3.4 implementation slice merges, the delta lands in
  the canonical threat-model file.

## Approval calendar

- Approver: **Ivan** (frontmatter `approved_by`).
- Approval date: **2026-05-12** (frontmatter `approved_at`).
- Expiry: **2026-08-12** (frontmatter `expires_at`; ~3 months
  per `docs/m3-posture-check.md` convention).
- Review cadence: at expiry, re-verify the five Template C
  declarations in the frontmatter `notes:` field. If any have
  drifted, re-state or re-template.

## Signoff record

**Signed 2026-05-12 by Ivan under Template C
(owner/operator risk-accepted).**

Basis (see frontmatter `notes:` for the full declaration):
- No separate DPA reviewed.
- Operator owns the Fireflies account.
- Meetings are already recorded and available in Fireflies.
- Dashboard displays Fireflies-held content to the assigned
  lead only.
- No transcript persistence in our DB.

Application-layer safety controls bind regardless of the
template (verified-email matching, audited fetches, on-demand
only, no contractor-facing surface, no scoring/sentiment).

This signoff unblocks M3.1b (Fireflies summary ingest),
M3.4.1 Stage 2 (Fireflies-AI panel), and M3.4.1 Stage 3
(transcript-sentences panel). Stage 4 (LLM-driven lead-prep)
remains gated on a separate posture file
(`providers/_llm_vendor_/posture.md`, currently fail-closed).
