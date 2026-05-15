package testharness_test

import (
	"context"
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
// Every prosecdef=true function in a user schema (i.e. not
// pg_catalog / information_schema) MUST carry a search_path=
// entry in proconfig. The pin defends SECURITY DEFINER helpers
// against schema-shadowing attacks where a role with CREATE on
// a schema earlier in the search_path inserts a same-named table
// (people / person_capabilities / etc.) and the helper consults
// the shadow.
//
// The first SECURITY DEFINER helper in the schema (migration
// 007's policy_helpers.is_authored_by_current_actor) already
// pinned search_path. Migrations 026 / 029 / 034 / 036 drifted.
// Migration 039 caught the eight existing functions up via
// ALTER FUNCTION ... SET search_path = pg_catalog, public; THIS
// test is what prevents the next regression.
//
// Pattern matches TestContainment_NoBypassRLSRolesExist in
// internal/coaching/containment_test.go: a single schema-level
// assertion executed via the migration role, asserting an
// invariant declared in Doc 2 / Doc 1.

// TestSecurityDefinerFunctionsPinSearchPath asserts that every
// SECURITY DEFINER function in a non-system schema has a
// search_path= entry in its proconfig. Functions in pg_catalog
// and information_schema are excluded — those are managed by
// Postgres itself and outside the application's invariant scope.
//
// Failure mode: the test names every offending function so the
// remediation is obvious (add `SET search_path = pg_catalog,
// public` to the function's declaration, or issue an
// `ALTER FUNCTION ... SET search_path = ...` in a follow-up
// migration).
func TestSecurityDefinerFunctionsPinSearchPath(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	// The unnest(coalesce(...)) form handles the proconfig=NULL
	// case (no configuration options set at all). A function
	// with proconfig=NULL has no search_path entry by definition
	// and surfaces as a violation.
	rows, err := h.Migration.Query(ctx, `
		SELECT n.nspname || '.' || p.proname AS qualified_name
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE p.prosecdef = true
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
		  AND NOT EXISTS (
		    SELECT 1
		    FROM unnest(coalesce(p.proconfig, ARRAY[]::text[])) AS c
		    WHERE c LIKE 'search_path=%'
		  )
		ORDER BY n.nspname, p.proname`)
	if err != nil {
		t.Fatalf("query pg_proc: %v", err)
	}
	defer rows.Close()

	var unpinned []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		unpinned = append(unpinned, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate: %v", err)
	}

	if len(unpinned) > 0 {
		t.Errorf("SECURITY DEFINER functions without pinned search_path (Doc 2 v1.3 / Doc 1 hardening guarantees violated):\n  %v\n\nFix by adding `SET search_path = pg_catalog, public` to the function's declaration in its source migration, OR issue `ALTER FUNCTION <name>(<args>) SET search_path = pg_catalog, public` in a follow-up migration. The reference migration is 039_security_definer_search_path.sql.",
			unpinned)
	}
}
