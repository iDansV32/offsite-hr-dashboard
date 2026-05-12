---
# DRAFT — NOT YET APPROVED.
#
# This file is a starting point for the Fireflies provider posture
# review (M3.1b + M3.4). It deliberately fails the M3.0a CI gate
# (`make m3-posture-check`) so a deploy cannot accidentally ship
# while the review is in progress. Two fields below are set to
# values the gate refuses on purpose:
#
#   * `zero_retention_or_no_training: false`
#       The reviewer must confirm with Fireflies that prompts /
#       transcripts are not retained for model training (see the
#       checklist in the body of this file), then flip this to
#       `true`.
#
#   * `approved_by: ""`
#       The reviewer fills in their human-readable name. The gate
#       refuses anonymous approvals.
#
# When BOTH of those are filled in correctly AND the approval
# dates (approved_at, expires_at) are real, run:
#
#   M3_AI_ENABLED=true \
#   M3_REQUIRED_POSTURES=fireflies \
#   M3_POSTURE_FIREFLIES_PATH=providers/fireflies/posture.md \
#   M3_POSTURE_FIREFLIES_MODEL_ID=fireflies-transcript-api \
#   make m3-posture-check
#
# The gate prints "[fireflies] OK ..." when the draft has become
# a real approval. The gate is the trust artifact — not this
# comment block.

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

# REVIEWER MUST FLIP THIS TO `true` after confirming Fireflies'
# retention / no-training posture. Today this is the default-false
# state and the gate refuses on it. The vendor's signed data-
# processing agreement (DPA) is the contract; this file is the
# evidence that the reviewer has read + accepted the DPA. Do not
# flip without that read.
zero_retention_or_no_training: false

# REVIEWER FILLS IN — human-readable name. The gate refuses
# empty / "anonymous" / "tbd". Use the interim policy owner
# (Ivan, per docs/hr-dashboard-threat-model.md residual risks)
# unless / until a delegated reviewer exists.
approved_by: ""

# Date the approval was given. ISO-8601 (YYYY-MM-DD). The
# placeholder below is in the past — the reviewer overwrites it
# with the real signoff date once the approval lands.
approved_at: 1970-01-01

# Calendar expiry. ISO-8601. The gate refuses on or after this
# date. The placeholder below is in the past so the draft fails
# closed; the reviewer overwrites with a real future date matching
# the agreed review cadence (typically 3 months from approval per
# docs/m3-posture-check.md guidance).
expires_at: 1970-04-01

# Free-form notes for human reviewers. The gate ignores this
# field — it's audit context. Replace these placeholders with
# real references when finalising.
notes: |
  DRAFT — pre-signoff checklist for the reviewer:
    1. Locate + read the Fireflies signed DPA / order form.
       Reference it here by document name + date.
    2. Confirm the DPA covers BOTH:
       (a) Fireflies will not retain our prompts / transcript
           fetches beyond the documented retention window.
       (b) Fireflies will not use our content for model
           training. (M3.1b + M3.4 depend on this.)
    3. Confirm the data classes we send to Fireflies are the
       intended set:
         * M3.1a meeting metadata (read-only; no content).
         * M3.4 transcript-sentence retrieval on demand (read-
           only; content never persists in our DB; see
           docs/M3.4-call-review-design.md §1).
         * M3.1b AI summary / action-item ingest (encrypted at
           rest in our DB; gated by THIS posture).
    4. Identify any compensating controls we apply at the
       application layer (today: none beyond the verified-
       email attendee match in internal/meetings/classify.go).
    5. Cite the threat-model delta this approval depends on
       (docs/hr-dashboard-threat-model.md — the M3.4 delta is
       drafted in docs/M3.4-call-review-design.md §"Threat-
       model delta" and lands in the canonical file when M3.4
       is implementation-accepted).
    6. Set approved_by + approved_at + expires_at, flip
       zero_retention_or_no_training to true, and re-run
       `make m3-posture-check` to confirm the gate passes.
---

# Provider posture: Fireflies (DRAFT)

> **This is a draft.** The CI gate refuses it. The body below is
> the reviewer-facing context for the approval decision. Do not
> mark this file approved until every section is filled in.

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

## Retention / no-training posture (REVIEWER TO COMPLETE)

> Cite the DPA / agreement, not a marketing page. Include the
> agreement reference and the date it was executed.

- Retention policy: _TBD_.
- No-training commitment: _TBD_.
- Sub-processor list reference: _TBD_.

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

## Approval calendar (REVIEWER TO COMPLETE)

- Approver: _TBD_ (frontmatter `approved_by`).
- Approval date: _TBD_ (frontmatter `approved_at`).
- Expiry: _TBD_ (frontmatter `expires_at`; review cadence per
  the operability follow-ups in `docs/M1-status.md`).
- Review cadence: _TBD_ (typically 3 months per
  `docs/m3-posture-check.md`).

## Signoff record

> Reviewer: replace this section with the signoff event itself
> when the approval lands. Include date + name + reference to
> the DPA + version of this file.

_Awaiting signoff._
