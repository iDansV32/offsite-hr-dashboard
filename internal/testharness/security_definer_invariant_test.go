package testharness_test

import (
	"context"
	"strings"
	"testing"

	"offsite.com/hr-dashboard/internal/testharness"
)

// security_definer_invariant_test.go — M5.x PR B.
//
// Doc 2 (threat model) v1.3 "(M5.x PR B) Postgres SECURITY DEFINER
// helper function without pinned search_path" abuse path and
// Doc 1 (design principles) v1.0 "Locked hardening guarantees"
// pin the invariant enforced here.
//
// Every prosecdef=true function in a user schema MUST carry a
// search_path= entry in proconfig AND that entry MUST explicitly
// list pg_temp (recommended trailing position). The pin defends
// SECURITY DEFINER helpers against schema-shadowing attacks where
// a role with CREATE on a schema earlier in the search path
// inserts a same-named table (people / person_capabilities /
// etc.) and the helper consults the shadow.
//
// The pg_temp half is essential: Postgres docs are explicit that
// "If pg_temp is not listed in the path, it is implicitly
// searched ahead of search_path's schemas." Any role with TEMP
// privilege on the database (default for every role unless
// revoked) can CREATE TEMP TABLE people and shadow public.people
// when pg_temp is not on the path. So `search_path = pg_catalog,
// public` is INCOMPLETE; the corrected shape is
// `pg_catalog, public, pg_temp`.
//
// The first SECURITY DEFINER helper in the schema (migration
// 007) was pinned to the incomplete `pg_catalog, public` shape.
// Migration 039 carried that same incomplete shape forward.
// Migration 040 (PR B review revision) re-pinned every helper
// (9 total) to `pg_catalog, public, pg_temp`. THIS test
// enforces the corrected shape — both halves — and is what
// prevents the next regression.
//
// Pattern matches TestContainment_NoBypassRLSRolesExist in
// internal/coaching/containment_test.go: a single schema-level
// assertion executed via the migration role, asserting an
// invariant declared in Doc 2 / Doc 1.

// TestSecurityDefinerFunctionsPinSearchPath asserts that every
// SECURITY DEFINER function in a non-system schema has a
// search_path= entry in its proconfig AND that the entry
// explicitly lists pg_temp. Functions in pg_catalog and
// information_schema are excluded — those are managed by
// Postgres itself and outside the application's invariant scope.
//
// Two failure modes are surfaced separately so the remediation
// is obvious:
//
//   - Unpinned: no search_path= entry at all (or proconfig=NULL).
//     Fix: add `SET search_path = pg_catalog, public, pg_temp`
//     to the function's declaration, or `ALTER FUNCTION ... SET
//     search_path = pg_catalog, public, pg_temp` in a follow-up
//     migration.
//
//   - Missing pg_temp: search_path is set but does NOT mention
//     pg_temp explicitly. This is the migration-007 / 039
//     drift. Same fix: append `, pg_temp` to the existing
//     path (or issue ALTER FUNCTION).
func TestSecurityDefinerFunctionsPinSearchPath(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	// One query returns every prosecdef=true function in user
	// schemas with its full search_path entry (or NULL if
	// unpinned). The Go-side check then classifies each into
	// the two failure modes.
	rows, err := h.Migration.Query(ctx, `
		SELECT n.nspname || '.' || p.proname AS qualified_name,
		       (
		         SELECT c
		         FROM unnest(coalesce(p.proconfig, ARRAY[]::text[])) AS c
		         WHERE c LIKE 'search_path=%'
		         LIMIT 1
		       ) AS search_path_entry
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE p.prosecdef = true
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
		ORDER BY n.nspname, p.proname`)
	if err != nil {
		t.Fatalf("query pg_proc: %v", err)
	}
	defer rows.Close()

	var (
		unpinned      []string
		missingPgTemp []string
	)
	for rows.Next() {
		var (
			name  string
			entry *string
		)
		if err := rows.Scan(&name, &entry); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if entry == nil {
			unpinned = append(unpinned, name)
			continue
		}
		// Strip the "search_path=" prefix to read just the path.
		path := strings.TrimPrefix(*entry, "search_path=")
		if !containsToken(path, "pg_temp") {
			missingPgTemp = append(missingPgTemp, name+" → "+*entry)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate: %v", err)
	}

	if len(unpinned) > 0 {
		t.Errorf("SECURITY DEFINER functions without ANY pinned search_path (Doc 2 v1.3 / Doc 1 hardening guarantees violated):\n  %v\n\nFix by adding `SET search_path = pg_catalog, public, pg_temp` to the function's declaration in its source migration, OR `ALTER FUNCTION <name>(<args>) SET search_path = pg_catalog, public, pg_temp` in a follow-up migration. Reference migration: 040_security_definer_search_path_pg_temp.sql.",
			unpinned)
	}
	if len(missingPgTemp) > 0 {
		t.Errorf("SECURITY DEFINER functions whose search_path does NOT list pg_temp explicitly (Doc 2 v1.3 review-revision invariant violated — without pg_temp explicit, Postgres searches the caller's temp schema FIRST, ahead of every listed entry, enabling shadow attacks by any role with TEMP privilege):\n  %v\n\nFix by appending `, pg_temp` to the existing path. Reference migration: 040_security_definer_search_path_pg_temp.sql.",
			missingPgTemp)
	}
}

// containsToken reports whether path contains schemaName as a
// distinct entry in a comma-separated search_path value. Uses
// trimmed exact match per entry so substring matches like
// "pg_temporary" wouldn't pass for "pg_temp".
func containsToken(path, schemaName string) bool {
	for _, part := range strings.Split(path, ",") {
		if strings.TrimSpace(part) == schemaName {
			return true
		}
	}
	return false
}
