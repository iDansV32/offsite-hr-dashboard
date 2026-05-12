---
# DRAFT — NOT YET APPROVED, AND VENDOR NOT YET CHOSEN.
#
# This file is a starting point for the analytical-model
# ("LLM") provider posture review (M3.4). Unlike the Fireflies
# draft alongside it, this one has a second layer of "draft-
# ness": the *vendor itself* has not been chosen yet. The
# directory name `_llm_vendor_` is a deliberate placeholder.
# When the reviewer selects a vendor (e.g. Anthropic, OpenAI,
# a self-hosted model), the FIRST action is to move this file:
#
#   git mv providers/_llm_vendor_/posture.md \
#          providers/<chosen-vendor>/posture.md
#
# …and update M3_POSTURE_LLM_PATH (or whatever the operator
# names the slot in M3_REQUIRED_POSTURES) accordingly.
#
# This file deliberately fails the M3.0a CI gate
# (`make m3-posture-check`) so a deploy cannot accidentally
# ship while the review is in progress. FOUR fields are set
# to values the gate refuses on purpose:
#
#   * `provider: "TBD"`
#       Reviewer replaces with the chosen vendor identifier.
#
#   * `model_id: "TBD"`
#       Reviewer replaces with the exact model id the
#       deployment will use, AND ensures that string matches
#       M3_POSTURE_LLM_MODEL_ID (or M3_MODEL_ID in single-
#       posture mode). The gate refuses a mismatch.
#
#   * `zero_retention_or_no_training: false`
#       Reviewer must confirm with the chosen vendor that
#       prompts / completions are not retained for model
#       training, then flip this to `true`. Defaults to false
#       so the gate fails closed.
#
#   * `approved_by: ""`
#       Reviewer fills in their human-readable name. The gate
#       refuses anonymous approvals.
#
# When ALL of those are filled in correctly AND the approval
# dates (approved_at, expires_at) are real future dates, run:
#
#   M3_AI_ENABLED=true \
#   M3_REQUIRED_POSTURES=fireflies,llm \
#   M3_POSTURE_FIREFLIES_PATH=providers/fireflies/posture.md \
#   M3_POSTURE_FIREFLIES_MODEL_ID=fireflies-transcript-api \
#   M3_POSTURE_LLM_PATH=providers/<chosen-vendor>/posture.md \
#   M3_POSTURE_LLM_MODEL_ID=<exact-model-id> \
#   make m3-posture-check
#
# The gate prints "[llm] OK ..." when the draft has become a
# real approval. The gate is the trust artifact — not this
# comment block.

# REVIEWER FILLS IN — vendor identifier. Use the short canonical
# name (e.g. "anthropic", "openai", "self-hosted-llama-3"). The
# gate refuses an empty value.
provider: TBD

# REVIEWER FILLS IN — the exact model id the deployment will be
# wired to. Must match M3_POSTURE_LLM_MODEL_ID (or M3_MODEL_ID
# in single-posture mode). The gate refuses a mismatch.
model_id: TBD

# REVIEWER MUST FLIP THIS TO `true` after confirming the vendor's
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
    0. RENAME THIS FILE FIRST. The directory `_llm_vendor_` is a
       placeholder. Once the analytical-model vendor is chosen:
         git mv providers/_llm_vendor_/posture.md \
                providers/<chosen-vendor>/posture.md
       …and update the operator's M3_POSTURE_LLM_PATH (or the
       relevant name) in CI + .env.example.
    1. Locate + read the chosen vendor's signed DPA / enterprise
       agreement. Reference it here by document name + date.
    2. Confirm the DPA covers BOTH:
       (a) The vendor will not retain our prompts (transcript
           sentences + meeting metadata, per M3.4 design §3)
           beyond the documented retention window — ideally a
           zero-retention enterprise tier.
       (b) The vendor will not use our content for model
           training. M3.4 sends quoted human speech from
           contractor calls to this vendor; training on that
           content is unacceptable.
    3. Pin the EXACT model id (e.g. "claude-opus-4-1-20250805")
       in the `model_id` frontmatter field AND in
       M3_POSTURE_LLM_MODEL_ID. The gate fails closed on a
       mismatch — this is the lever that prevents silent
       model-drift across deploys (see m3-posture-check.md).
    4. Confirm the data classes we send to this vendor are the
       intended set (M3.4 design §3):
         * Transcript sentences for a SINGLE meeting per
           generation request. Never multi-meeting batches.
         * Meeting metadata sufficient to attribute quotes to
           speakers (verified-email join already enforced
           upstream in M3.1a; this vendor sees no other PII).
         * NO contractor profile, NO prior coaching notes, NO
           HR record content — Rule Zero (design-principles §
           "AI output is not an HR record").
    5. Identify any compensating controls we apply at the
       application layer:
         * Output is a structured review (TTL 7 days per M3.4
           v1.2 §1) that a human lead must explicitly promote
           before it becomes an HR record.
         * Provider + model id are shown in the review UI so
           the reviewer knows which model produced the draft
           (M3.4 v1.2 §3 — model visibility).
         * Quote cap (≤200 chars per M3.4 v1.2 §6) bounds
           verbatim transcript egress.
    6. Cite the threat-model delta this approval depends on
       (docs/hr-dashboard-threat-model.md — the M3.4 delta is
       drafted in docs/M3.4-call-review-design.md §"Threat-
       model delta" and lands in the canonical file when M3.4
       is implementation-accepted). Pay particular attention
       to the "AI draft becomes hidden judgment" abuse path.
    7. Set provider + model_id + approved_by + approved_at +
       expires_at, flip zero_retention_or_no_training to true,
       rename the file path (step 0), and re-run
       `make m3-posture-check` to confirm the gate passes for
       BOTH postures (this one AND fireflies).
---

# Provider posture: analytical-model vendor (DRAFT — vendor TBD)

> **This is a draft.** The CI gate refuses it. Two things make
> this draft "extra unfinished" compared to the Fireflies one:
>
>   1. The **vendor has not been chosen yet** (frontmatter
>      `provider: TBD`).
>   2. The exact **model id has not been pinned** (frontmatter
>      `model_id: TBD`).
>
> Both must be settled before this file can be marked approved.
> See step 0 of the checklist above for the rename step.

## Vendor identity + product (REVIEWER TO COMPLETE)

- Vendor: _TBD_ (candidates considered: _list them here, with
  the chosen one bolded_).
- Product / API: _TBD_ (e.g. Anthropic Messages API, OpenAI
  Chat Completions, a self-hosted inference endpoint).
- Surfaces we depend on:
  - Single-shot text-generation endpoint, called once per
    lead-triggered review (M3.4 design §1, v1.2 §2 — generation
    is lead-triggered only, never auto).
- Existing integration today: **none.** M3.4 is the first AI
  surface in the dashboard. M1 + M2 + M3.1a + M3.2a + M3.3
  ship without any model-vendor dependency, which is why the
  `M3_AI_ENABLED` env defaults unset.

## Retention / no-training posture (REVIEWER TO COMPLETE)

> Cite the DPA / agreement, not a marketing page. Include the
> agreement reference and the date it was executed.

- Retention policy: _TBD_.
- No-training commitment: _TBD_.
- Enterprise tier / zero-retention add-on enabled?: _TBD_.
- Sub-processor list reference: _TBD_.

## Data classes sent to vendor (REVIEWER TO COMPLETE)

> Be specific. The CI gate refuses without this section filled
> in — but the body fields don't move the gate; the frontmatter
> does. The body's purpose is the audit trail.

- Per generation: transcript sentences for a SINGLE Fireflies
  meeting, the speaker labels for those sentences, and the
  contractor profile context strictly needed to disambiguate
  speaker → contractor. NO prior coaching notes; NO HR record
  content; NO multi-meeting batches.
- Cap: ≤200 chars per quoted span (M3.4 v1.2 §6).
- Egress trigger: lead pressing "Generate review" on a single
  meeting (M3.4 v1.2 §2). No background sweeps.

## Compensating controls

- **Rule Zero**: the generated draft is NOT an HR record. A
  human lead must explicitly promote a draft before it
  persists into the contractor's coaching history
  (`docs/hr-dashboard-design-principles.md` §Rule Zero).
- **TTL 7 days** (M3.4 v1.2 §1): unreviewed drafts expire and
  are deleted; the system cannot accumulate an unreviewed AI
  judgment backlog.
- **Model visibility** (M3.4 v1.2 §3): the provider name and
  model id (this frontmatter's `provider` and `model_id`) are
  rendered in the review UI so the reviewer knows which model
  produced the draft.
- **Nudge copy** (M3.4 v1.2 §4): "Review and rewrite in your
  own words before saving." discourages copy-paste promotion.
- **Quote cap** (M3.4 v1.2 §6): 200-char ceiling per verbatim
  quote bounds the transcript egress per request.
- **Verified-email attendance join** (M3.4 v1.1 hard
  constraint): upstream in M3.1a, no transcript reaches this
  vendor unless the requested contractor's verified email is
  in the Fireflies attendee list. Title / name coincidence is
  structurally rejected (see
  `TestListForContractor_TitleMatchAloneIsInsufficient`).

## Threat-model delta references

- Existing threat model: [`docs/hr-dashboard-threat-model.md`](../../docs/hr-dashboard-threat-model.md).
  Especially the "AI draft becomes hidden judgment" abuse path
  — this is the one this posture's signoff is responsible for.
- M3.4 delta (drafted; not yet merged into the canonical file):
  see [`docs/M3.4-call-review-design.md`](../../docs/M3.4-call-review-design.md)
  §"Threat-model delta (proposed; lands when M3.4 is approved)."
- Fireflies posture: this approval depends on the Fireflies
  posture also being signed off (both are in
  `M3_REQUIRED_POSTURES` for M3.4); see
  [`../fireflies/posture.md`](../fireflies/posture.md).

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
> the DPA + version of this file + chosen vendor + chosen
> model id.

_Awaiting vendor selection AND signoff._
