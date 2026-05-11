-- Bootstrap: runs once on database initialization.
-- Mounted to /docker-entrypoint-initdb.d and executed by the Postgres superuser.
-- Creates the migration role that all subsequent versioned migrations run as.
-- NOT part of the versioned migrations in migrations/ — that directory belongs to
-- the migration role itself and cannot create it.
--
-- Local dev password only. Production bootstraps this role through a separate
-- privileged process (e.g., infrastructure provisioning) with a rotated credential.

CREATE ROLE hr_dashboard_migration LOGIN CREATEROLE PASSWORD 'migration_dev_password';
GRANT ALL PRIVILEGES ON DATABASE hr_dashboard TO hr_dashboard_migration;
ALTER DATABASE hr_dashboard OWNER TO hr_dashboard_migration;

-- Step 5.6 note: an earlier revision created an hr_dashboard_function_owner
-- role with BYPASSRLS, intended to own the SECURITY DEFINER policy helper
-- function. That created an escalation vector — the migration role was
-- granted membership and could SET ROLE into the BYPASSRLS owner. The role
-- has been removed; no BYPASSRLS roles exist in this database. The policy
-- helper function works via the migration role's existing
-- timeline_entries_migration_select policy, which allows it to read the
-- table without BYPASSRLS. Defense-in-depth via an explicit BYPASSRLS
-- owner is deferred until a post-migration bootstrap pattern exists to
-- create such functions without granting impersonation rights.
