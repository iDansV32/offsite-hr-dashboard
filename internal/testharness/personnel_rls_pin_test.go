package testharness_test

import (
	"context"
	"testing"

	"offsite.com/hr-dashboard/internal/testharness"
)

// TestPersonnelRLSPin pins the deliberate NEW-002 posture: the four
// personnel/identity tables are readable by hr_dashboard_app via
// USING(true) SELECT policies, with isolation enforced in the service
// layer rather than the DB row layer. See the "Locked decisions (2026-06
// deep-audit follow-up)" entry in docs/hr-dashboard-design-principles.md.
//
// The test fails on ANY drift: a silent tightening (which would break the
// actor-bound reads that rely on the permissive policy) OR an unreviewed
// widening. Changing the posture requires amending the migration AND the
// design-principles entry, then this test — so the decision can never
// drift unnoticed, which is the whole point of NEW-002's remediation.
func TestPersonnelRLSPin(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	// table -> expected app-role SELECT policy name (migration 005).
	want := map[string]string{
		"people":        "people_app_select",
		"relationships": "relationships_app_select",
		"consents":      "consents_app_select",
		"purposes":      "purposes_app_select",
	}

	for table, policy := range want {
		var qual *string
		var roles []string
		err := h.Migration.QueryRow(ctx,
			`SELECT qual, roles FROM pg_policies
			 WHERE schemaname = 'public' AND tablename = $1
			   AND policyname = $2 AND cmd = 'SELECT'`,
			table, policy,
		).Scan(&qual, &roles)
		if err != nil {
			t.Fatalf("%s: expected app-role SELECT policy %q (NEW-002 posture); query failed: %v",
				table, policy, err)
		}
		if qual == nil || *qual != "true" {
			t.Errorf("%s.%s: qual = %v, want \"true\" — personnel SELECT is intentionally USING(true) for the app role (NEW-002). A change must amend the design-principles entry before this test.",
				table, policy, qual)
		}
		hasApp := false
		for _, r := range roles {
			if r == "hr_dashboard_app" {
				hasApp = true
			}
		}
		if !hasApp {
			t.Errorf("%s.%s: roles = %v, want to include hr_dashboard_app", table, policy, roles)
		}

		// Airtight: the named policy must be the ONLY SELECT policy that
		// applies to the app role on this table. RLS OR-combines permissive
		// policies, so an added second app-role SELECT policy would widen
		// personnel read access without changing the pinned one — exactly
		// the silent drift this pin exists to catch.
		var appSelectPolicies int
		if err := h.Migration.QueryRow(ctx,
			`SELECT COUNT(*) FROM pg_policies
			 WHERE schemaname = 'public' AND tablename = $1 AND cmd = 'SELECT'
			   AND 'hr_dashboard_app' = ANY(roles)`,
			table,
		).Scan(&appSelectPolicies); err != nil {
			t.Fatalf("%s: count app-role SELECT policies: %v", table, err)
		}
		if appSelectPolicies != 1 {
			t.Errorf("%s: %d app-role SELECT policies, want exactly 1 (%s). An added permissive policy widens personnel reads — NEW-002 drift; amend the design-principles entry if intentional.",
				table, appSelectPolicies, policy)
		}
	}
}
