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

-- hr_dashboard_function_owner exists solely to own SECURITY DEFINER functions
-- that need to bypass RLS for narrow, audited reasons (e.g., verifying
-- authorship inside a visibility_grants INSERT policy without granting the
-- app role an alternate SELECT path on timeline_entries).
--
-- NOLOGIN: nothing connects as this role directly. Its only privilege use
-- is via SECURITY DEFINER functions whose owner is this role.
-- BYPASSRLS: required so the functions can read FORCE-RLS'd tables.
-- Membership is granted to the migration role so it can manage (CREATE,
-- DROP, ALTER) functions owned by this role.
CREATE ROLE hr_dashboard_function_owner NOLOGIN BYPASSRLS;
GRANT hr_dashboard_function_owner TO hr_dashboard_migration;
