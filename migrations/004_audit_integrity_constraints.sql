-- 004_audit_integrity_constraints.sql
-- Tightens audit invariants identified during the step-4 review:
--
--   1. Each request has exactly one authorization decision. The
--      pre-existing non-unique index on authz.request_id is replaced by
--      a UNIQUE constraint. Retries should mint a new request_id; the
--      database now enforces that policy at write time.
--
--   2. Every delivery row references an existing authorization row by
--      request_id. The FK is NOT DEFERRABLE by design — the whole point
--      is to prevent delivery-before-authorization at write time, not at
--      commit time. A deferrable variant would allow a transaction to
--      INSERT a delivery row first and check at commit, which is exactly
--      the failure mode we want to forbid.
--
-- Documented invariants this migration locks in:
--
--   * Deny = authorization only, no delivery row. This is the intended
--     shape: deny decisions describe access attempts that never reached
--     retrieval, so there is nothing to deliver. The monitoring rule
--     "allow_* decision with no delivery older than N seconds" relies on
--     this distinction; if denies had delivery rows too, the alert would
--     be much weaker.
--
--   * Audit-reviewer hardening (future). Migration role currently SELECTs
--     audit rows by inheriting from hr_dashboard_audit (granted in 003).
--     This is acceptable for M1 because migration role credentials are
--     deployment-only and short-lived. A production hardening step should
--     introduce a separate hr_dashboard_audit_reviewer role with explicit
--     grants, so audit reads do not piggyback on schema-management
--     credentials.

DROP INDEX IF EXISTS audit.read_authz_request_id;

ALTER TABLE audit.read_authorization_decisions
    ADD CONSTRAINT read_authz_request_id_unique
    UNIQUE (request_id);

ALTER TABLE audit.read_delivery_results
    ADD CONSTRAINT read_delivery_request_fk
    FOREIGN KEY (request_id)
    REFERENCES audit.read_authorization_decisions (request_id)
    NOT DEFERRABLE;
