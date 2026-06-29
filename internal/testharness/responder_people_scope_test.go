package testharness_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/testharness"
)

// TestResponderPeopleScope_OnlyServicePrincipal verifies the NEW-003
// remediation (migration 042): the internet-facing pulse-responder role
// may read only the single `people` row matching its bound actor (the
// seeded pulse-token-verifier service principal), not the whole identity
// table. Migration 020 had granted it `USING (true)`, so before
// migration 042 this test fails — `nSelf` is the full table count and
// `nOther` is 1 — which is exactly the standing leak NEW-003 closes.
//
// Requires the responder pool (PULSE_RESPONDER_DATABASE_URL) and
// migration 042 applied. Skips when the responder pool is absent.
func TestResponderPeopleScope_OnlyServicePrincipal(t *testing.T) {
	h := testharness.New(t)
	if h.PulseResponder == nil {
		t.Skip("PULSE_RESPONDER_DATABASE_URL not set; responder-scope test needs the responder pool")
	}
	ctx := context.Background()

	// The seeded pulse-token-verifier service principal (migration 020).
	var spID string
	if err := h.Migration.QueryRow(ctx,
		`SELECT id::text FROM people WHERE display_name = 'Pulse Token Verifier'`,
	).Scan(&spID); err != nil {
		t.Fatalf("look up service principal: %v", err)
	}
	// A throwaway HUMAN person (role != 'service'). The scoped policy must
	// hide this row from the responder even when the responder binds
	// app.actor_id to this human's id — the property a plain
	// `id = app.actor_id` predicate would NOT provide (it would return the
	// row, which is the leak NEW-003 closes).
	humanID := uuid.NewString()
	if _, err := h.Migration.Exec(ctx,
		`INSERT INTO people (id, role, display_name, identity_source)
		 VALUES ($1, 'lead', 'NEW-003 scope test human', 'magic_link')`, humanID,
	); err != nil {
		t.Fatalf("insert human person: %v", err)
	}
	t.Cleanup(func() {
		_, _ = h.Migration.Exec(context.Background(),
			`DELETE FROM people WHERE id::text = $1`, humanID)
	})

	// countAs runs a COUNT query on the responder pool with app.actor_id
	// bound to actorID (the trusted server code always binds the service
	// principal here; user input never reaches this GUC).
	countAs := func(actorID, query string, args ...any) int {
		conn, err := h.PulseResponder.Acquire(ctx)
		if err != nil {
			t.Fatalf("acquire responder conn: %v", err)
		}
		defer conn.Release()
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatalf("begin responder tx: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, "SELECT set_config('app.actor_id', $1, true)", actorID); err != nil {
			t.Fatalf("set app.actor_id: %v", err)
		}
		var n int
		if err := tx.QueryRow(ctx, query, args...).Scan(&n); err != nil {
			t.Fatalf("query as responder: %v", err)
		}
		return n
	}

	// Bound as the service principal, the responder sees exactly its own
	// row — not the full identity table.
	if n := countAs(spID, "SELECT COUNT(*) FROM people"); n != 1 {
		t.Errorf("responder bound as service principal saw %d people rows, want 1 (own row only); a count > 1 means the USING(true) leak is still present", n)
	}
	// Bound as a HUMAN id, the responder sees NO rows. This is the
	// load-bearing assertion: the `role = 'service'` clause is what makes
	// it true. Under a plain `id = app.actor_id` policy this would be 1
	// (the responder could read any human row by id) — the gap Codex's
	// review (AUDIT/09) caught in the first draft.
	if n := countAs(humanID, "SELECT COUNT(*) FROM people"); n != 0 {
		t.Errorf("responder bound as a human actor saw %d people rows, want 0 (role!='service' must yield nothing)", n)
	}
	// And bound as the service principal it cannot reach the human row.
	if n := countAs(spID, "SELECT COUNT(*) FROM people WHERE id::text = $1", humanID); n != 0 {
		t.Errorf("responder saw a human person row (%d), want 0", n)
	}
}
