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
