---
# THIS IS A TEMPLATE. Do NOT use it as a real posture file.
#
# Copy this file to e.g. providers/openai/posture.md and fill in
# the real values. The CI gate (cmd/m3_posture_check) parses the
# frontmatter below and refuses to pass unless every required
# field is set + valid. See docs/m3-posture-check.md for the
# full contract.

# Vendor name. Any non-empty string. The CI gate doesn't pin a
# specific provider — the gate is sign-off, not vendor identity.
provider: TEMPLATE-FILL-IN

# Model identifier the deployment will use. Must equal the
# M3_MODEL_ID env var the deployment is wired to. Drift between
# this field and the deployment's configured model fails the
# gate immediately — the approval is for THIS model.
model_id: TEMPLATE-FILL-IN

# Hard requirement: the provider must guarantee zero retention OR
# no training on the prompts/responses the system sends. The gate
# refuses if this is anything other than `true`. The default is
# `false` for safety — you must set it explicitly.
zero_retention_or_no_training: false

# Approver name. "No anonymous approvals" — the gate refuses an
# empty string. Use the human-readable name of the person who
# accepted the posture (typically the interim policy owner;
# delegated reviewer once a second reviewer exists).
approved_by: TEMPLATE-FILL-IN

# Date the approval was given. ISO-8601 (YYYY-MM-DD).
approved_at: 2026-01-01

# Calendar expiry. The gate refuses on or after this date. Pick
# a date that matches your review cadence — typically 3 months
# from approved_at. This is what makes the posture file
# load-bearing: the approval is not "set and forget."
expires_at: 2026-04-01

# Optional free-form context. Captures what was on the
# approver's mind. Useful in a future audit, ignored by the gate.
notes: |
  Free-form notes. Example things to include:
    - Link to the vendor's data-processing agreement / order form
      where they commit to the retention/training posture.
    - The specific data classes you'll send (e.g. coaching note
      bodies, justifications, none of the above).
    - Any compensating controls (PII redaction, prompt-only with
      no completions, etc.).
    - Threat-model deltas this approval depends on (referrer
      back to docs/hr-dashboard-threat-model.md if you amend it).
---

# Provider posture: TEMPLATE — DO NOT USE

> Replace this file's body with real documentation. The body is
> for human reviewers, not the gate.

## What this file is

This file is the M3.0 provider posture record for a specific
AI model provider. It exists because the rest of the system
(see [design principles](hr-dashboard-design-principles.md)
and [threat model](hr-dashboard-threat-model.md)) is built on
the assumption that AI use is gated by an explicit, signed,
expiring approval — not a code commit.

Required sections for a real posture file:

1. **Vendor identity + product.** Which provider, which API,
   which model.
2. **Retention / no-training posture.** Cite the agreement,
   not just the marketing page. Include the agreement
   reference / order-form date.
3. **Data classes sent.** Be specific: coaching note bodies?
   Justifications? Just metadata?
4. **Compensating controls.** Anything done in the application
   layer that reduces vendor exposure (PII redaction, prompt
   sanitisation, rate-limiting).
5. **Threat-model delta.** What from the existing threat model
   does this provider change, and how.
6. **Approval calendar.** Reviewer, approval date, expiry date,
   review cadence.

## What this file is NOT

- A replacement for the vendor's signed data-processing
  agreement. The DPA is the contract. This file is the
  evidence that someone with authority has accepted it.
- A vehicle for ongoing AI configuration. The gate is binary —
  approved or not. Live config (rate limits, redaction rules)
  lives in code + env vars.
- Optional. While `M3_AI_ENABLED=true`, this file is a build
  blocker. Treat its review cadence the same way you'd treat a
  rotating credential.
