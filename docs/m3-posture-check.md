# M3.0 provider-posture CI gate

## What this is

A CI gate that refuses the M3.0 AI shadow-mode build unless every
configured provider posture file exists, parses, is signed off,
has not expired, and matches the configured deployment model id.

It is a thin file-validator. There is no AI runtime, no model
client, no schema, and no UI behind it. The gate exists so the
*paper* commitments around AI use (which provider, which model,
what retention/no-training posture, who approved it, when does
the approval lapse) cannot drift away from the *code* without
breaking CI.

The gate is intended to land **before** any M3 code that talks
to a model. When `M3_AI_ENABLED` is unset, the gate is a no-op
and CI does not block.

## Two modes

The gate supports two configurations. They are mutually
exclusive — the CLI picks one based on whether
`M3_REQUIRED_POSTURES` is set.

### Single-posture mode (original)

Used by M3.1b. Validates exactly one posture file. Activated
when `M3_REQUIRED_POSTURES` is unset (or empty).

| var | meaning |
|---|---|
| `M3_AI_ENABLED` | Must be `true` to require a posture. |
| `M3_PROVIDER_POSTURE_PATH` | Path to the markdown posture file (e.g. `providers/openai/posture.md`). Required when the gate is active. |
| `M3_MODEL_ID` | The model id the deployment is wired to use. The posture file's `model_id` must equal this exactly. Required when the gate is active. |

### Multi-posture mode (M3.4.0a)

Used by slices that depend on more than one external content
vendor at once (M3.4: Fireflies transcript content + an
analytical model vendor). Activated when
`M3_REQUIRED_POSTURES` is a non-empty comma-separated list of
names; for each name `N` the CLI reads `M3_POSTURE_<N>_PATH`
and `M3_POSTURE_<N>_MODEL_ID`.

Names are user-supplied labels used in error-line prefixes
(e.g. `[fireflies]`, `[llm]`) so a CI failure across several
postures stays readable. Characters outside `[A-Za-z0-9_]` in
a name are replaced with `_` when computing the env-var name.

| var | meaning |
|---|---|
| `M3_AI_ENABLED` | Must be `true` to require any postures (same gate as single-posture mode). |
| `M3_REQUIRED_POSTURES` | Comma-separated names, e.g. `fireflies,llm`. When set, multi-posture mode is active and the single-posture env vars are ignored. |
| `M3_POSTURE_<N>_PATH` | Path to posture file for the name `N`. Required for every name listed. |
| `M3_POSTURE_<N>_MODEL_ID` | The model id the deployment will use for vendor `N`. Required for every name listed. |

Example for M3.4 (when both posture files exist and are
signed off):

```bash
export M3_AI_ENABLED=true
export M3_REQUIRED_POSTURES=fireflies,llm
export M3_POSTURE_FIREFLIES_PATH=providers/fireflies/posture.md
export M3_POSTURE_FIREFLIES_MODEL_ID=fireflies-transcript-api
export M3_POSTURE_LLM_PATH=providers/anthropic/posture.md
export M3_POSTURE_LLM_MODEL_ID=claude-3-test
make m3-posture-check
```

Every posture is validated; failures are joined into a single
error so CI shows the whole picture at once instead of
one-per-rerun. Each error line is prefixed with `[<name>] ` so
you can tell which posture produced which failure.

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
| 0 | gate skipped (`M3_AI_ENABLED` not `true`), OR every posture file is valid |
| 1 | at least one posture file failed validation (missing file, bad frontmatter, expired, model_id mismatch, retention flag false, missing required field) |
| 2 | misconfiguration: `M3_AI_ENABLED=true` but in single-posture mode `M3_PROVIDER_POSTURE_PATH` or `M3_MODEL_ID` is unset; in multi-posture mode any required name is missing its path or model id |

Exit code 2 is reserved for "the CI config is wrong"; exit code
1 is reserved for "the postures themselves don't pass." CI
dashboards can distinguish the two without parsing stderr.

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

## Approval-basis options (operator policy, 2026-05-12)

The frontmatter boolean `zero_retention_or_no_training` is binary;
the `notes:` field is the substance. A signed posture file's
notes MUST declare which of the three acceptable approval bases
the signoff rests on. Reading the boolean in isolation is not
enough — the OR in the name does not by itself permit indefinite
retention.

| Template | Basis | When acceptable |
|---|---|---|
| **A — true zero retention** | Fireflies (or analogous vendor) does not retain content after processing AND does not train on content. Both verified by signed DPA. | Preferred. Lowest residual risk. |
| **B — bounded retention + no-training** | Vendor retains for a documented finite period with documented deletion trigger AND does not train on content. Both verified by signed DPA. Indefinite retention is NOT acceptable under this template. | Acceptable when Template A is not available but the DPA explicitly bounds retention. |
| **C — owner/operator risk-accepted** | No separate DPA reviewed. The operator owns the vendor account, the data is already held by the vendor under the vendor's standard terms, and the dashboard is displaying vendor-held content to authorised internal viewers only. Operator accepts the residual risk explicitly. | Acceptable when the dashboard is a viewer over vendor-held data the operator already controls. Notes MUST state this basis verbatim and name what we are NOT relying on (e.g. "no separate DPA reviewed"). |

The `notes:` field's required shape varies by template:

- **Template A or B**: cite the DPA document name + date, the
  retention clause reference, the no-training clause reference,
  the sub-processor list reference, and the reviewer's name.
- **Template C**: state explicitly (a) no separate DPA reviewed,
  (b) operator owns the vendor account, (c) data is vendor-held
  already, (d) dashboard displays vendor-held content to
  authorised viewers only, (e) any in-app safety controls that
  bound the risk (e.g. verified-email-matched meetings only,
  audited fetch, no transcript persistence), and (f) the
  reviewer's name.

The boolean's literal OR-shape (`zero_retention_or_no_training`)
is currently a doc-bug logged for a rename slice (M3.0a.1, see
`docs/M1-status.md` Open follow-ups). Until the rename lands, the
operator policy above governs interpretation.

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
