# offsite-hr-dashboard

Internal coaching cockpit for CS contractor management. Sibling app to
`offsite-cs-wiki-mvp` and `Offsite/webexec` — separate codebase, separate
database, separate deployment.

## Status

Milestone 1 in progress. Step 1: repo + Postgres role separation + migration
tooling skeleton. No application code, no people/timeline schema yet.

## Local development

Requires Docker and Go 1.22+.

```bash
cp .env.example .env
make db-up      # Postgres 16 on 127.0.0.1:5435; init creates the migration role
make migrate    # build the migrate binary and apply pending migrations
```

`make db-reset` drops the volume and starts clean.

## Role model

Three separated Postgres roles, established before any feature schema lands:

- `hr_dashboard_migration` — owns tables, runs DDL, has `CREATEROLE`. Bootstrapped
  by `init/01_create_migration_role.sql` when the database first initializes.
  Subsequent role and schema changes happen via versioned migrations executed by
  this role.
- `hr_dashboard_app` — application connections. `NOBYPASSRLS`. Does not own
  tables. Granted privileges by later migrations on a per-table basis.
- `hr_dashboard_audit` — owns audit tables (added in a later migration).
  `NOLOGIN`. Nothing connects as this role directly; it exists so the app role
  can be granted INSERT-only on audit tables without ever owning them.

The app role can never create roles, never own tables, never bypass RLS. Role
management is a migration-role concern only.

## References

Founding documents currently live in `offsite-cs-wiki-mvp/docs/`. They will be
copied into this repo as a separate task.

- [Design principles](../offsite-cs-wiki-mvp/docs/hr-dashboard-design-principles.md)
- [Threat model](../offsite-cs-wiki-mvp/docs/hr-dashboard-threat-model.md)
- [Access-control fixture matrix](../offsite-cs-wiki-mvp/docs/hr-dashboard-access-control-fixture-matrix.md)
