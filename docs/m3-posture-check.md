# M3.0 provider-posture CI gate

## What this is

A CI gate that refuses the M3.0 AI shadow-mode build unless a
provider posture file exists, parses, is signed off, has not
expired, and matches the configured deployment model.

It is a thin file-validator. There is no AI runtime, no model
client, no schema, and no UI behind it. The gate exists so the
*paper* commitments around AI use (which provider, which model,
what retention/no-training posture, who approved it, when does
the approval lapse) cannot drift away from the *code* without
breaking CI.

The gate is intended to land **before** any M3 code that talks
to a model. When `M3_AI_ENABLED` is unset, the gate is a no-op
and CI does not block.

## How it runs

Build the validator and invoke it:

```bash
make m3-posture-check
```

Or directly:

```bash
./bin/m3_posture_check
```

Exit codes:

| code | meaning |
|---|---|
| 0 | gate skipped (`M3_AI_ENABLED` not `true`), OR posture file is valid |
| 1 | posture file failed validation (missing file, bad frontmatter, expired, model_id mismatch, retention flag false, missing required field) |
| 2 | misconfiguration: `M3_AI_ENABLED=true` but `M3_PROVIDER_POSTURE_PATH` or `M3_MODEL_ID` not set |

## Env vars

| var | meaning |
|---|---|
| `M3_AI_ENABLED` | Must be `true` to require a posture. Any other value (including unset) skips the gate. |
| `M3_PROVIDER_POSTURE_PATH` | Path to the markdown posture file with YAML frontmatter, e.g. `providers/openai/posture.md`. Required when the gate is active. |
| `M3_MODEL_ID` | The model id the deployment is wired to use. The posture file's `model_id` field must equal this exactly. Required when the gate is active. |

## Posture-file contract

The posture file is a markdown file whose first non-empty content
is a YAML frontmatter block delimited by `---` lines. See
[`m3-provider-posture-template.md`](m3-provider-posture-template.md)
for a complete template.

Required frontmatter keys:

| key | type | constraint |
|---|---|---|
| `provider` | string | non-empty |
| `model_id` | string | non-empty; must equal `M3_MODEL_ID` |
| `zero_retention_or_no_training` | bool | must be `true` (default `false`) |
| `approved_by` | string | non-empty; "no anonymous approvals" |
| `approved_at` | date | ISO-8601, e.g. `2026-05-11` |
| `expires_at` | date | ISO-8601; the gate refuses if today is >= this date |
| `notes` | string (optional) | free-form context for a future audit |

## What the gate intentionally does NOT do

- It does not validate the *content* of the markdown body. The
  body is documentation for humans (data-processing terms, links
  to vendor agreements, threat-model deltas). The gate only
  checks the frontmatter.
- It does not pin to a specific provider. Any provider name is
  fine — sign-off is the gate, not vendor identity.
- It does not run any AI code. No model client. No prompt. No
  schema migration. If you find this binary doing anything other
  than reading a markdown file and exiting, that is a regression.
- It does not verify that the posture file is *true* — only that
  it has been *written down* and *signed off*. The signoff is
  the trust artifact; the gate is its enforcement.

## Why a posture file matters

M3.0 introduces AI into the trust loop the rest of the system
has spent M1 + M2 building. The risks (data retention, training,
prompt leakage, model drift) live primarily at the *contract*
layer with the provider, not at the code layer. A code-only gate
would miss the actual surface that matters.

Requiring an explicit signed posture file with a calendar expiry
makes those contract-level commitments load-bearing: the build
cannot pass unless the commitment exists, is current, and
matches the configured model. Approvers see a calendar reminder
when the file expires.

See:

- [Design principles](hr-dashboard-design-principles.md), Rule
  Zero: "AI output is not an HR record until a human explicitly
  promotes it."
- [Threat model](hr-dashboard-threat-model.md), the "AI draft
  becomes hidden judgment" abuse path.
