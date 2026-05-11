package testharness_test

import (
	"context"
	"sort"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/testharness"
)

// TestHarnessRLSSmoke verifies the test harness mechanics against a throwaway
// table. Once real schemas land in step 3 the harness exercises them directly;
// this test exists to prove the plumbing in isolation:
//
//   - The app pool connects as hr_dashboard_app (a NOBYPASSRLS role).
//   - set_config('app.actor_id', X, true) propagates into RLS USING clauses
//     via current_setting('app.actor_id', true).
//   - Different actor contexts on the same connection see different rows.
//   - Missing actor context yields zero rows — default-deny works.
//   - FORCE ROW LEVEL SECURITY is honored even when the migration role queries
//     (RLS applies to table owners too).
func TestHarnessRLSSmoke(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	setup(ctx, t, h.Migration)
	t.Cleanup(func() {
		_, _ = h.Migration.Exec(ctx, "DROP TABLE IF EXISTS _harness_demo CASCADE")
	})

	cases := []struct {
		name    string
		actor   testharness.ActorContext
		wantIDs []string
	}{
		{
			name:    "actor alice sees only their row",
			actor:   testharness.ActorContext{ActorID: "alice", Purpose: "test", RequestID: "req-1"},
			wantIDs: []string{"r1"},
		},
		{
			name:    "actor bob sees only their row",
			actor:   testharness.ActorContext{ActorID: "bob", Purpose: "test", RequestID: "req-2"},
			wantIDs: []string{"r2"},
		},
		{
			name:    "empty actor context sees zero rows (default-deny)",
			actor:   testharness.ActorContext{ActorID: "", Purpose: "test", RequestID: "req-3"},
			wantIDs: nil,
		},
		{
			name:    "unknown actor sees zero rows",
			actor:   testharness.ActorContext{ActorID: "mallory", Purpose: "test", RequestID: "req-4"},
			wantIDs: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h.AsActor(t, tc.actor, func(ctx context.Context, tx pgx.Tx) {
				got := selectIDs(ctx, t, tx)
				if !equalSorted(got, tc.wantIDs) {
					t.Errorf("actor=%q: got %v, want %v", tc.actor.ActorID, got, tc.wantIDs)
				}
			})
		})
	}

	t.Run("FORCE RLS applies to migration role too", func(t *testing.T) {
		// The migration role owns _harness_demo. Without FORCE ROW LEVEL
		// SECURITY, owners bypass RLS. With FORCE, even the owner is subject
		// to the policy — and the migration role has no app.actor_id context,
		// so it should see zero rows.
		var n int
		if err := h.Migration.QueryRow(ctx, "SELECT count(*) FROM _harness_demo").Scan(&n); err != nil {
			t.Fatalf("count as migration role: %v", err)
		}
		if n != 0 {
			t.Errorf("migration role saw %d rows; want 0 (FORCE RLS should bind owner)", n)
		}
	})
}

func setup(ctx context.Context, t *testing.T, mig *pgxpool.Pool) {
	t.Helper()
	stmts := []string{
		`DROP TABLE IF EXISTS _harness_demo CASCADE`,
		`CREATE TABLE _harness_demo (id TEXT PRIMARY KEY, owner_id TEXT NOT NULL)`,
		`ALTER TABLE _harness_demo ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE _harness_demo FORCE ROW LEVEL SECURITY`,
		`CREATE POLICY _harness_demo_owner_select ON _harness_demo
			FOR SELECT
			USING (owner_id = current_setting('app.actor_id', true))`,
		// Setup-only INSERT policy scoped to the migration role. Production
		// app schemas will NOT have analogous policies: real writes flow
		// through the app role's audited paths, never the migration role.
		// This exists purely to seed fixture rows under FORCE RLS.
		`CREATE POLICY _harness_demo_migration_insert ON _harness_demo
			FOR INSERT
			TO hr_dashboard_migration
			WITH CHECK (true)`,
		`GRANT SELECT ON _harness_demo TO hr_dashboard_app`,
		`INSERT INTO _harness_demo (id, owner_id) VALUES
			('r1', 'alice'),
			('r2', 'bob')`,
	}
	for _, s := range stmts {
		if _, err := mig.Exec(ctx, s); err != nil {
			t.Fatalf("setup stmt %q: %v", s, err)
		}
	}
}

func selectIDs(ctx context.Context, t *testing.T, tx pgx.Tx) []string {
	t.Helper()
	rows, err := tx.Query(ctx, "SELECT id FROM _harness_demo ORDER BY id")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return ids
}

func equalSorted(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x := append([]string(nil), a...)
	y := append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}
