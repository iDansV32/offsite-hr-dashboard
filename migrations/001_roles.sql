-- 001_roles.sql
-- Creates the application and audit roles.
--
-- Run as hr_dashboard_migration. Bootstrapped via init/01_create_migration_role.sql.
-- See docs/hr-dashboard-design-principles.md principle 10 (operational separation)
-- and the access-control fixture matrix test contract.
--
-- Role separation:
--   hr_dashboard_migration  - owns tables, runs DDL, has CREATEROLE (created by init)
--   hr_dashboard_app        - application connections; NOBYPASSRLS; does not own tables
--   hr_dashboard_audit      - owns audit tables (created in later migration); NOLOGIN
--
-- Idempotent: safe to re-run.
-- Passwords are local-dev placeholders substituted from environment by the migrate
-- command. Production rotates these out of band.

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'hr_dashboard_app') THEN
        EXECUTE format('CREATE ROLE hr_dashboard_app LOGIN PASSWORD %L NOBYPASSRLS', '${HR_APP_PASSWORD}');
    END IF;
END
$$;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'hr_dashboard_audit') THEN
        CREATE ROLE hr_dashboard_audit NOLOGIN NOBYPASSRLS;
    END IF;
END
$$;

-- Note: ALTER ROLE ... NOBYPASSRLS is intentionally NOT issued here.
-- Toggling the BYPASSRLS attribute requires the toggling role to itself have
-- BYPASSRLS, which hr_dashboard_migration deliberately does not. This is the
-- right security property: only an explicit superuser action can grant BYPASSRLS.
-- The CREATE ROLE statements above set NOBYPASSRLS at creation; CI verifies
-- the attribute is correct.
