# AGENTS.md

## What this system is
Internal coaching cockpit for CS contractor management. Sibling app to
`offsite-cs-wiki-mvp`. HR-adjacent data; treat with discipline.

## Hard rules
1. Rule Zero: AI output is not an HR record until a human explicitly promotes it.
2. No migrations or application code is added without the three-doc gate locked:
   design principles, threat model, access-control fixture matrix.
3. Every sensitive read goes through the audited `read_record` path. No bypass.
4. `hr_dashboard_app` role never has `BYPASSRLS`, never owns tables, never has
   `CREATEROLE`.
5. Role creation lives in versioned migrations executed by
   `hr_dashboard_migration`. The app role cannot create or alter roles.
6. Decision codes and external response codes in the fixture matrix are
   canonical. Adding codes requires a written amendment to Doc 3.
7. Audit rows are append-only. Never UPDATE or DELETE.
8. `uniform_not_found` responses must be byte-identical across deny reasons.
