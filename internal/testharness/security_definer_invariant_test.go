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
// search_path= entry in proconfig AND that entry MUST end with
// pg_temp as its FINAL token. The pin defends SECURITY DEFINER
// helpers against schema-shadowing attacks where a role with
// CREATE on a schema earlier in the search path inserts a
// same-named table (people / person_capabilities / etc.) and
// the helper consults the shadow.
//
// Why pg_temp must be LAST, not just present somewhere:
//
// Postgres docs are explicit that "If pg_temp is not listed in
// the path, it is implicitly searched ahead of search_path's
// schemas." Listing pg_temp anywhere fixes the implicit-first
// problem, but listing it anywhere OTHER than last makes the
// temp schema searched at that position — which can still
// preempt the trusted schemas that come after it in the path.
// Example: `search_path = pg_catalog, pg_temp, public` would
// search pg_temp BEFORE public, so a temp-table `public`-named
// shadow still wins for any function referencing public.people.
// Only `..., pg_temp` (trailing) ensures pg_temp is searched
// strictly after every trusted schema in the path.
//
// The first SECURITY DEFINER helper in the schema (migration
// 007) was pinned to `pg_catalog, public` — incomplete: no
// pg_temp at all. Migration 039 carried that same incomplete
// shape forward across eight more helpers. Migration 040 (PR B
// review revision) re-pinned every helper (9 total) to
// `pg_catalog, public, pg_temp`. THIS test enforces the
// corrected shape — pg_temp must be the FINAL token — and is
// what prevents the next regression.
//
// Pattern matches TestContainment_NoBypassRLSRolesExist in
// internal/coaching/containment_test.go: a single schema-level
// assertion executed via the migration role, asserting an
// invariant declared in Doc 2 / Doc 1.

// TestSecurityDefinerFunctionsPinSearchPath asserts that every
// SECURITY DEFINER function in a non-system schema has a
// search_path= entry in its proconfig AND that the entry ends
// with pg_temp as its final token. Functions in pg_catalog and
// information_schema are excluded — those are managed by
// Postgres itself and outside the application's invariant scope.
//
// Three failure modes are surfaced separately so the
// remediation is obvious:
//
//   - Unpinned: no search_path= entry at all (or proconfig=NULL).
//     Fix: add `SET search_path = pg_catalog, public, pg_temp`
//     to the function's declaration, or `ALTER FUNCTION ... SET
//     search_path = pg_catalog, public, pg_temp` in a follow-up
//     migration.
//
//   - Missing pg_temp: search_path is set but does NOT mention
//     pg_temp anywhere. Same fix: append `, pg_temp`.
//
//   - pg_temp not exclusively final: search_path lists pg_temp
//     but in a way that leaves it searched before some trusted
//     schema. Two equivalent shapes are surfaced here:
//
//   - single pg_temp at a non-final position (e.g.
//     `pg_temp, pg_catalog, public` or
//     `pg_catalog, pg_temp, public`).
//
//   - duplicate pg_temp at an earlier position (e.g.
//     `pg_temp, public, pg_temp`). Postgres binds the
//     FIRST occurrence of any schema; the trailing
//     duplicate is decoration. The earlier pg_temp still
//     preempts public.
//     Fix: ensure pg_temp appears exactly once, as the trailing
//     entry. Reference shape: `pg_catalog, public, pg_temp`.
func TestSecurityDefinerFunctionsPinSearchPath(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	// One query returns every prosecdef=true function in user
	// schemas with its full search_path entry (or NULL if
	// unpinned). The Go-side check then classifies each into
	// the three failure modes.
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
		pgTempNotLast []string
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
		path := strings.TrimPrefix(*entry, "search_path=")
		tokens := searchPathTokens(path)
		switch pgTempPosition(tokens) {
		case pgTempAbsent:
			missingPgTemp = append(missingPgTemp, name+" → "+*entry)
		case pgTempNotFinal:
			pgTempNotLast = append(pgTempNotLast, name+" → "+*entry)
		case pgTempFinal:
			// pass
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
		t.Errorf("SECURITY DEFINER functions whose search_path does NOT list pg_temp (Doc 2 v1.3 review-revision invariant violated — without pg_temp listed, Postgres searches the caller's temp schema FIRST, ahead of every listed entry, enabling shadow attacks by any role with TEMP privilege):\n  %v\n\nFix by appending `, pg_temp` to the existing path. Reference migration: 040_security_definer_search_path_pg_temp.sql.",
			missingPgTemp)
	}
	if len(pgTempNotLast) > 0 {
		t.Errorf("SECURITY DEFINER functions whose search_path lists pg_temp but NOT exclusively as the final token (Doc 2 v1.3 review-revision invariant violated). Two equivalent shapes trigger this: (1) pg_temp at a non-final position (e.g. `pg_catalog, pg_temp, public` — pg_temp preempts public); (2) a duplicate pg_temp at an earlier position (e.g. `pg_temp, public, pg_temp` — Postgres binds the FIRST occurrence, so the earlier pg_temp still preempts public; the trailing duplicate is decoration). Either shape resolves a temp-table `public` shadow before public.people:\n  %v\n\nFix by ensuring pg_temp appears EXACTLY once, as the LAST entry. Canonical shape: `pg_catalog, public, pg_temp`. Reference migration: 040_security_definer_search_path_pg_temp.sql.",
			pgTempNotLast)
	}
}

// searchPathTokens parses the value half of a `search_path=...`
// proconfig entry into normalized comma-separated tokens.
// Whitespace around each entry is trimmed. Empty tokens (from
// a trailing comma or an all-empty value) are dropped. Exact
// match per token, so substring lookalikes like "pg_temporary"
// would not pass for "pg_temp".
func searchPathTokens(path string) []string {
	raw := strings.Split(path, ",")
	out := make([]string, 0, len(raw))
	for _, part := range raw {
		t := strings.TrimSpace(part)
		if t == "" {
			continue
		}
		out = append(out, t)
	}
	return out
}

// pgTempPosition classifies where pg_temp sits in a normalized
// token list:
//
//	pgTempAbsent   — no token equals "pg_temp"
//	pgTempNotFinal — pg_temp is present but NOT exclusively at the
//	                 final position. Covers two distinct shapes
//	                 the same way:
//	                   * single pg_temp at a non-final position
//	                     (e.g. `pg_catalog, pg_temp, public`)
//	                   * a duplicate pg_temp at an earlier position
//	                     even when the final token is also pg_temp
//	                     (e.g. `pg_temp, public, pg_temp` — the
//	                     first pg_temp still preempts public)
//	pgTempFinal    — pg_temp appears EXACTLY once and is the
//	                 trailing entry. The only passing shape.
//
// The "exactly once" requirement matters because Postgres
// respects the FIRST occurrence of any schema in search_path —
// later duplicates are no-ops. A path like
// `pg_temp, public, pg_temp` has pg_temp at position 0, which
// preempts public for unqualified references; the trailing
// duplicate is decoration that doesn't undo the bug.
//
// An empty token list (e.g., `search_path=`) classifies as
// pgTempAbsent, which is the correct outcome: the function has
// no usable trusted schemas AND no pg_temp pin.
func pgTempPosition(tokens []string) pgTempLoc {
	if len(tokens) == 0 {
		return pgTempAbsent
	}
	count := 0
	for _, t := range tokens {
		if t == "pg_temp" {
			count++
		}
	}
	if count == 0 {
		return pgTempAbsent
	}
	// Exactly one pg_temp, and it must be the final token.
	// Either condition failing (multiple pg_temps OR final
	// token is something other than pg_temp) classifies as
	// pgTempNotFinal — the path leaves pg_temp at a position
	// where Postgres would search it before some trusted
	// schema.
	if count != 1 || tokens[len(tokens)-1] != "pg_temp" {
		return pgTempNotFinal
	}
	return pgTempFinal
}

type pgTempLoc int

const (
	pgTempAbsent pgTempLoc = iota
	pgTempNotFinal
	pgTempFinal
)

// TestSearchPathClassifier covers the tokenizer + position
// helper without needing a live DB connection. Pins every
// classification case the live invariant test relies on, so a
// regression in the helper surfaces as a unit-level failure
// before the DB-backed test even runs.
func TestSearchPathClassifier(t *testing.T) {
	cases := []struct {
		name string
		// path is the value half of `search_path=...`.
		path string
		want pgTempLoc
	}{
		// ---- pgTempFinal (the only passing shape) ----
		{name: "canonical trailing pg_temp", path: "pg_catalog, public, pg_temp", want: pgTempFinal},
		{name: "pg_temp alone is trailing trivially", path: "pg_temp", want: pgTempFinal},
		{name: "trailing pg_temp with extra schemas", path: "pg_catalog, public, policy_helpers, pg_temp", want: pgTempFinal},
		{name: "trailing pg_temp with trailing comma is trimmed", path: "pg_catalog, public, pg_temp,", want: pgTempFinal},

		// ---- pgTempNotFinal (regression targets) ----
		{name: "pg_temp first preempts trusted schemas", path: "pg_temp, pg_catalog, public", want: pgTempNotFinal},
		{name: "pg_temp middle preempts public", path: "pg_catalog, pg_temp, public", want: pgTempNotFinal},
		// Duplicate pg_temp — Postgres binds the FIRST occurrence,
		// so an earlier pg_temp preempts trusted schemas even when
		// the final token is also pg_temp.
		{name: "duplicate pg_temp first and last", path: "pg_temp, public, pg_temp", want: pgTempNotFinal},
		{name: "duplicate pg_temp middle and last", path: "pg_catalog, pg_temp, public, pg_temp", want: pgTempNotFinal},
		{name: "three pg_temps with final pg_temp", path: "pg_temp, pg_temp, public, pg_temp", want: pgTempNotFinal},

		// ---- pgTempAbsent ----
		{name: "no pg_temp anywhere", path: "pg_catalog, public", want: pgTempAbsent},
		{name: "empty path", path: "", want: pgTempAbsent},
		{name: "only whitespace", path: "   ", want: pgTempAbsent},
		{name: "pg_temporary lookalike does not count", path: "pg_catalog, public, pg_temporary", want: pgTempAbsent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := pgTempPosition(searchPathTokens(tc.path))
			if got != tc.want {
				t.Errorf("path=%q: got %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}
