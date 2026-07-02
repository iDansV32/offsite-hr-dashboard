# offsite-hr-dashboard

Internal coaching cockpit for CS contractor management. Sibling app to
`offsite-cs-wiki-mvp` and `Offsite/webexec` — separate codebase, separate
database, separate deployment.

## Status

Milestone 1, v0.5 prototype. The lead-only surface works end-to-end: a
lead views their assigned contractors, reads the audited timeline, writes
notes (and corrections), and submits redaction requests. Redactions are
resolved by a policy_owner role. The HTTP server supports both real
Google Workspace SSO (see below) and a local-only dev-auth header so
the prototype is exercisable without a Google client. The server
refuses to start with dev auth in a production-tagged env.

## Local development

Requires Docker and Go 1.22+.

### One-shot setup

```bash
cp .env.example .env
make db-up        # Postgres 16 on 127.0.0.1:5435; init creates migration role
make migrate      # apply all versioned migrations
make seed         # insert deterministic local-dev fixtures
make serve        # start the HTTP server on 127.0.0.1:8090
```

Then open `http://127.0.0.1:8090`. The actor selector modal opens; paste:

```
5eed1ead-0000-0000-0000-000000000001
```

That's the seeded lead **Madison Crane**.

### What `make seed` creates

The seed is idempotent (detects an existing seeded lead by deterministic
UUID and exits without changes) and refuses to run when `HR_ENV` is
`production` or `prod`. It inserts:

| Role | Name | UUID | Notes |
|---|---|---|---|
| lead | Madison Crane | `5eed1ead-...-01` | The actor you sign in as. |
| contractor (active) | Aurora Sato | `5eedc011-...-aa` | Main demo subject. Six notes covering every v0.5 state: 2 shared, 1 restricted, 1 correction, 1 redacted tombstone, 1 pending redaction. |
| contractor (active) | Tomás Albright | `5eedc011-...-bb` | Has a seeded note in the DB, but revoked `manual_coaching_note` consent. The lead's timeline returns zero visible notes for him and the composer renders the paused state. |
| contractor (past) | Renata Pell | `5eedc011-...-cc` | Past-stewardship relationship (ended 30 days ago). Sidebar shows her under collapsed "Past stewardship". |
| policy_owner | Policy Review | `5eed0900-...-01` | Used by the seed to resolve the redaction request that produces the tombstone. |

The `5eed` prefix makes seed data trivially identifiable in `psql`.

### Two reset modes

**Clean demo state** — wipes everything (volume + any local writes), then
applies migrations + seed. Use this before sharing the prototype:

```bash
make db-reset && make migrate && make seed
```

**Preserved local state** — keep whatever's in the running Postgres and
just (re)apply migrations + seed. The seed is idempotent — if the
seeded lead already exists, it exits without changes, so any notes you
wrote in the UI since the last `db-reset` survive. Use this if you're
mid-flow and want to top up without losing context:

```bash
make migrate && make seed
```

`db-reset` drops the Docker volume; `seed` never deletes anything.

## Authentication

The server supports two auth paths:

**Google Workspace SSO** — production-shaped, server-side OAuth 2.0.
The browser only ever holds an opaque session cookie carrying a
256-bit random token; only `sha256(token)` lives in the database. State
and nonce for the OAuth flow live in their own short-TTL table
(`oauth_states`) and are single-use. Identity linking never
auto-creates people: a successful Google login resolves via `(provider,
sub)` against `person_identities`, falling back exactly once to
link-by-verified-email against an existing `people` row that has no
existing Google identity. Otherwise the login is denied with a neutral
message. Sessions slide on 12h of inactivity and absolutely expire at
30 days.

| Env var | Purpose |
|---|---|
| `GOOGLE_OAUTH_CLIENT_ID` | OAuth client ID (also used as the ID-token audience). |
| `GOOGLE_OAUTH_CLIENT_SECRET` | OAuth client secret. |
| `GOOGLE_OAUTH_REDIRECT_URL` | Must match the redirect URI registered with the Google client. |
| `GOOGLE_OAUTH_HOSTED_DOMAIN` | Optional. When set, the ID token's `hd` claim must match. |
| `HR_SESSION_IDLE_TTL` | Optional override (Go duration). Default `12h`. |
| `HR_SESSION_ABSOLUTE_TTL` | Optional override (Go duration). Default `720h` (30d). |

**Dev auth (local only)** — the server reads the actor UUID from the
`X-Dev-Actor-Id` request header. The header path is **only honoured
when `DEV_AUTH_ENABLED=true`**, and the server **refuses to start** if
`HR_ENV` is `production`/`prod` while dev auth is on. The UI persists
the actor UUID in `localStorage`; the fetch wrapper attaches it on
every API call.

In local development with dev auth enabled, the header takes
precedence over any session cookie — so a developer can switch actors
without re-OAuthing. In production-tagged envs that branch is
unreachable.

**No API endpoint ever accepts `actor_id` in a request body.** The
authenticated actor is always read from request context (set by
`auth.RequireSession`), which is the same contract for both paths.

### CSRF & rate limiting (M2.0b)

State-changing requests authenticated by a session cookie require a
per-session synchronizer token (`X-CSRF-Token`). The token is
generated alongside the session row, surfaced to the front-end via
`/api/me` (`csrfToken` field), and compared by the
`RequireCSRFForWrites` middleware. GETs / HEAD / OPTIONS bypass the
check.

Dev-auth requests (`X-Dev-Actor-Id`) bypass CSRF entirely. Cross-site
HTML forms can't set custom headers, and any cross-site fetch that
could is gated by CORS preflight (we never opt in to permissive CORS).

In-memory token-bucket rate limiting protects the auth flow and write
endpoints:

| Route | Bucket key | Rate / burst |
|---|---|---|
| `GET /auth/login` | per IP | 20/min, burst 20 |
| `GET /auth/callback` | per IP | 20/min, burst 20 |
| `POST /auth/logout` | per actor | 10/min, burst 5 |
| `POST /api/*` writes | per actor | 60/min, burst 30 |

GET reads are not rate-limited at this layer. The limiter is
single-process, in-memory — adequate for a one-replica prototype, not
a multi-replica production. Replacing it with a shared backing store
is on the post-M2.0 list.

### Logging & health (M2.0c)

Every HTTP request emits a single structured `http_request` log line
with these fields:

| field | meaning |
|---|---|
| `method` | request method |
| `path` | request URL path |
| `status` | response status (recovered panics show 500) |
| `duration_ms` | total handler duration |
| `request_id` | per-request UUID, also returned as `X-Request-Id` header |
| `actor_id` | authenticated actor's `person_id`, empty for anonymous |
| `auth_mode` | `session` / `dev` / `anonymous` |
| `rate_limited` | `true` when the rate limiter denied the request |

The log middleware is body-blind: request bodies, response bodies,
cookies, `X-CSRF-Token`, `X-Dev-Actor-Id`, and `Authorization` headers
never appear in log output. The operational `request_id` here is
distinct from the audit-layer request IDs that coaching reads/writes
generate; they can be correlated later but are kept separate so
operational logs and the immutable audit trail evolve independently.

Format: text (logfmt-style) in local dev, JSON in `HR_ENV=staging`
/ `production` / `prod`. The handler is set in `cmd/hr_dashboard_server`
before any request is served.

Panics are caught by `recoveryMiddleware`. The client gets a generic
500. The operator gets a `panic in handler` log line with
`request_id`, `path`, `method`, and the panic value. The panic value
is logged because operators need it to debug; it is never returned
in the response body.

Health probes:

| route | check | failure mode |
|---|---|---|
| `GET /healthz` | process is alive | n/a (no checks) |
| `GET /readyz` | `SELECT 1` against `APP_DATABASE_URL` (2s timeout) | 503 |

Both are public, outside auth / CSRF / rate-limit. Neither returns
configuration in its body.

### Redaction review queue (M2.1)

The first `policy_owner`-facing surface. When a lead submits a
redaction request, the request sits pending until a policy owner
resolves it. Routes:

| route | who | what |
|---|---|---|
| `GET /api/redaction-queue` | policy_owner | List pending requests. Metadata only — no note body, no justification. |
| `GET /api/redaction-queue/resolved` | policy_owner | History of approved + rejected requests, most-recent first. Metadata only — body and justification are absent here too. |
| `GET /api/redaction-queue/{requestId}` | policy_owner | Audited detail read: decrypted note body + decrypted justification + envelope. One `audit.read_*` pair per call. |
| `POST /api/redaction-queue/{requestId}/approve` | policy_owner | Routes through `coaching.RedactCoachingNote` with the request id; tombstones the note AND writes the resolution row atomically. |
| `POST /api/redaction-queue/{requestId}/reject` | policy_owner | Inserts a `rejected` resolution. Note is unchanged. |

**Reviewer separation (M2.2a):** a policy_owner cannot approve or
reject a request they themselves submitted. The service-layer decider
returns the uniform deny (`audit.deny_policy_review_required`) and
the DB-level `WITH CHECK` on `redaction_request_resolutions` is the
defence-in-depth wall — if either layer fails the other still
prevents the resolution from landing. The role enum disallows
multi-role actors today, so the check is latent until a future
multi-role model is introduced; better to have it now than to
remember to add it later.

**Resolution categories (M2.2c):** both approve and reject require a
`resolutionCategory` from the policy_owner. Valid values:
`record_inaccurate`, `inappropriate_content`, `insufficient_basis`,
`duplicate_request`, `policy_not_met`, `other`. The category lands on
both the `redaction_request_resolutions` row and the audit detail, so
the Resolved tab and the audit trail agree on the policy_owner's
classification. Optional `notes` are encrypted at rest with the same
M1 key as note bodies and never surface in the resolved list — they
are policy-internal text, not part of the lead-facing trail.

Authorization is enforced in two layers: the application-level role
check returns the **uniform 404** that lead/contractor probes get,
and the DB-level RLS policies on `redaction_requests` /
`timeline_entries` / `coaching_notes` gate everything by
`role='policy_owner' AND purpose='note_redact'`. Either layer alone
would block; both running together is defence-in-depth.

The list view is deliberately body-blind. Decrypted note bodies and
justifications surface only via the detail endpoint, which is an
explicit audited read — not a free join in the queue query.

UI: when `/api/me` reports `role='policy_owner'`, the lead dashboard
is hidden and the queue view is shown instead. Lead users never see
the queue chrome.

### Sources (M2.3)

Coaching notes can be grounded in evidence via "sources." Three
kinds in v0.5:

| kind | shape | encryption |
|---|---|---|
| `link` | external URL | cleartext (URL is the audit target) |
| `excerpt` | quoted text from another system | encrypted at rest |
| `observation` | human-authored observation | encrypted at rest |

| route | who | what |
|---|---|---|
| `POST /api/coaching-notes/{id}/sources` | note author | Attach a source. Body: `{ kind, label?, url?, body? }`. Validated server-side; encrypted as needed. |
| `GET /api/sources/{id}` | anyone with parent-note visibility | Audited (`purpose=source_view`). Returns metadata + decrypted body for excerpt/observation, metadata only for link. **The URL for a link source is NEVER on this endpoint.** |
| `GET /api/sources/{id}/open` | anyone with parent-note visibility | Audited, then renders an **HTML interstitial** showing the destination + an audit notice + a Continue anchor with `rel="noreferrer noopener"`. Only valid for `kind=link` with an `http(s)` URL. Non-link, redacted, non-http(s), and unauthorised actors all get a uniform `404` — no interstitial body, no destination leak. Headers: `Cache-Control: no-store` + `Referrer-Policy: no-referrer` + `X-Frame-Options: DENY`. (M2.6) |

Timeline lists include a **metadata-only** `sources` field per note
(id, kind, label, authorName, createdAt, redacted). Body and URL
never appear there — every content surface is audited.

Visibility: a source is readable iff its parent timeline entry is
readable. The DB-level SELECT policy defers to `timeline_entries`'
RLS via an `EXISTS` subquery, so adding sources didn't introduce a
new visibility surface — it inherits the coaching note's.

Independent redaction (M2.4): `POST /api/sources/{id}/redact` is
the unilateral policy_owner surface. Same defence-in-depth as note
redaction — role check + auth-active + already-redacted guard in
the service decider, plus the DB-level UPDATE policy. A redacted
source renders as a dashed tombstone chip on the lead timeline;
the parent note is unchanged.

UI: the policy_owner's queue-detail panel now lists the source
chips attached to the note under review (metadata only). Clicking
any chip opens the source detail modal, which adds a "Redact
source" button for policy_owner actors. Confirm copy: "This
redacts only this source. The parent coaching note remains visible
unless separately redacted."

UI: each non-redacted note shows attached source chips + an
"Add source" affordance. Clicking a link chip opens the audited
`/open` route in a new tab (never a raw `href` — the URL stays
out of the DOM until the audit fires). Clicking an excerpt /
observation chip opens a small detail modal that hits the audited
detail endpoint. Redacted sources render as disabled tombstone
chips.

Startup invariants enforced by `api.NewServer` (M2.0a):

Universal:
1. `HR_COACHING_NOTE_KEY` must be set.
2. At least one auth path must be available — dev auth enabled, or
   Google OAuth fully configured (CLIENT_ID + SECRET + REDIRECT_URL).
3. If `DEV_AUTH_ENABLED=true`, `HR_ENV` must not be production-tagged.

Production-only (refuses to boot if any of these fail while
`HR_ENV=production`/`prod`):

4. `HR_COACHING_NOTE_KEY` must not be the `.env.example` default and
   must be at least 16 characters.
5. `HR_DASHBOARD_ADDR` must be explicitly set (no fallback to
   `127.0.0.1:8090`).
6. `DEV_AUTH_ENABLED` must be off.
7. Full Google OAuth must be configured.
8. `GOOGLE_OAUTH_HOSTED_DOMAIN` must be set (restricts sign-in to the
   organisation's Workspace).
9. Session cookies must be `Secure` (set automatically by `EnvConfig`
   when `HR_ENV` is not local).
10. `APP_DATABASE_URL` must be set, must not contain the `.env.example`
    default password (`app_dev_password`), and must not target
    `@127.0.0.1` / `@localhost`.
11. If `DATABASE_URL` is set, the same checks apply with the migration
    role's default password (`migration_dev_password`).

These are tripwires for the most common "forgot to swap env" mistakes,
not a security boundary. A determined operator can still deploy a
misconfigured server; the goal is to make the obvious accidents loud.

## Encryption key

Coaching note bodies and redaction-request justifications are encrypted
at rest via pgcrypto. The key is supplied to the server via
`HR_COACHING_NOTE_KEY`. **The default value in `.env.example`
(`local-dev-key-not-for-production`) is exactly that — for local
dev only.** Production rotation and per-purpose key separation are
deferred hardening items.

## Role model

Postgres role separation, established before any feature schema lands:

- `hr_dashboard_migration` — owns tables, runs DDL, has `CREATEROLE`.
  Bootstrapped by `init/01_create_migration_role.sql` when the database
  first initializes. Subsequent role and schema changes happen via
  versioned migrations executed by this role.
- `hr_dashboard_app` — application connections. `NOBYPASSRLS`. Does not
  own tables. Granted privileges by per-feature migrations.
- `hr_dashboard_audit` — owns audit tables. `NOLOGIN`. Nothing connects
  as this role directly; the app role gets `INSERT`-only on audit
  tables without ever owning them.

The app role can never create roles, never own tables, never bypass
RLS. Role management is a migration-role concern only. No role in the
database has `BYPASSRLS` (verified by
`TestContainment_NoBypassRLSRolesExist`).

## References

The HR repo now owns its own trust contract (M2.5). The three
founding documents live in `docs/`. The Phase 0 originals at
`../offsite-cs-wiki-mvp/docs/` are preserved as historical artifacts;
this repo's copies are the canonical source from M2.5 forward, and
implementation is tested against them.

- [Design principles](docs/hr-dashboard-design-principles.md) (v1.0; verbatim from Phase 0)
- [Threat model](docs/hr-dashboard-threat-model.md) (v1.0; verbatim from Phase 0)
- [Access-control fixture matrix](docs/hr-dashboard-access-control-fixture-matrix.md) (**v2.0**; refreshed in M2.5 with policy_owner queue / source lifecycle / new purposes and decisions, plus a Test Coverage column per row)
- [Status: M1](docs/M1-status.md) — accumulated slice log, open follow-ups
- [Status: M2 checkpoint](docs/M2-checkpoint.md) — trust-state snapshot
