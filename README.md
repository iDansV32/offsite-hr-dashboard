# offsite-hr-dashboard

Internal coaching cockpit for CS contractor management. Sibling app to
`offsite-cs-wiki-mvp` and `Offsite/webexec` — separate codebase, separate
database, separate deployment.

## Status

Milestone 1, v0.5 prototype. The lead-only surface works end-to-end: a
lead views their assigned contractors, reads the audited timeline, writes
notes (and corrections), and submits redaction requests. Redactions are
resolved by a policy_owner role. The HTTP server runs behind a dev-auth
shim (described below) that refuses to start in production-tagged envs.
Real auth (Google Workspace SSO) is the next milestone.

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

That's the seeded lead **Lola Reyes**.

### What `make seed` creates

The seed is idempotent (detects an existing seeded lead by deterministic
UUID and exits without changes) and refuses to run when `HR_ENV` is
`production` or `prod`. It inserts:

| Role | Name | UUID | Notes |
|---|---|---|---|
| lead | Lola Reyes | `5eed1ead-...-01` | The actor you sign in as. |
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

## Dev auth (prototype only)

The server **refuses to start** unless `DEV_AUTH_ENABLED=true`. It also
**refuses to start** if `HR_ENV` is `production` or `prod`, even with
`DEV_AUTH_ENABLED` set. Both safeguards live in `api.NewServer`'s
startup validation.

The dev-auth shim reads the actor UUID from the `X-Dev-Actor-Id` request
header. The UI persists the UUID in `localStorage`; the fetch wrapper
attaches it on every API call. **No API endpoint ever accepts `actor_id`
in a request body** — the actor comes from request context only, which
is the same contract real auth will plug into.

Real auth (Google Workspace SSO + ID-token verification) replaces
`devAuthMiddleware` in a later step; the rest of the server doesn't
change.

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

Founding documents currently live in `offsite-cs-wiki-mvp/docs/`. They
will be copied into this repo as a separate task.

- [Design principles](../offsite-cs-wiki-mvp/docs/hr-dashboard-design-principles.md)
- [Threat model](../offsite-cs-wiki-mvp/docs/hr-dashboard-threat-model.md)
- [Access-control fixture matrix](../offsite-cs-wiki-mvp/docs/hr-dashboard-access-control-fixture-matrix.md)
