// Package testharness provides a real-Postgres test harness that exercises RLS
// policies under the actual hr_dashboard_app role, not a mock or a superuser.
//
// The design follows the access-control fixture matrix test contract: RLS
// behavior is asserted by connecting as the real Postgres role, setting
// transaction-scoped context vars (app.actor_id, app.purpose, app.request_id),
// and running queries. Any test that bypasses the harness — e.g. by querying
// as the migration role or by skipping context setup — is not testing what we
// actually deploy.
//
// Two connection pools are exposed:
//   - Migration: hr_dashboard_migration, used for DDL setup/teardown of
//     fixtures. Tests should never use this pool to exercise RLS, since the
//     migration role does not represent the running application's permissions.
//   - App: hr_dashboard_app, the role the application uses at runtime.
//     Configured with NOBYPASSRLS in 001_roles.sql. Use AsActor to run a query
//     with explicit actor/purpose/request context.
package testharness

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Harness holds the role-scoped connection pools used by RLS tests.
// PulseResponder is optional: it's non-nil only when
// PULSE_RESPONDER_DATABASE_URL is set in the environment. Tests that
// don't exercise the pulse_responder role can leave it nil.
type Harness struct {
	Migration      *pgxpool.Pool
	App            *pgxpool.Pool
	PulseResponder *pgxpool.Pool
}

// ActorContext is the per-request context bound into transaction-local
// settings before any RLS-gated query runs. Mirrors the production read_record
// path: every read declares who is reading and why.
type ActorContext struct {
	ActorID   string
	Purpose   string
	RequestID string
}

// New connects to Postgres using DATABASE_URL (migration role) and
// APP_DATABASE_URL (app role). Skips the test if either is unset, since the
// whole point of the harness is to assert behavior against real roles.
func New(t *testing.T) *Harness {
	t.Helper()
	migURL := os.Getenv("DATABASE_URL")
	appURL := os.Getenv("APP_DATABASE_URL")
	if migURL == "" || appURL == "" {
		t.Skip("DATABASE_URL and APP_DATABASE_URL must be set for harness tests")
	}

	ctx := context.Background()

	migPool, err := pgxpool.New(ctx, migURL)
	if err != nil {
		t.Fatalf("connect migration pool: %v", err)
	}

	appPool, err := pgxpool.New(ctx, appURL)
	if err != nil {
		migPool.Close()
		t.Fatalf("connect app pool: %v", err)
	}

	// Sanity check: confirm we connected as the expected roles. Catches the
	// mistake of pointing both URLs at the same role.
	if err := assertRole(ctx, migPool, "hr_dashboard_migration"); err != nil {
		migPool.Close()
		appPool.Close()
		t.Fatalf("migration pool role check: %v", err)
	}
	if err := assertRole(ctx, appPool, "hr_dashboard_app"); err != nil {
		migPool.Close()
		appPool.Close()
		t.Fatalf("app pool role check: %v", err)
	}

	h := &Harness{Migration: migPool, App: appPool}

	// Optional pulse-responder pool. Tests that don't need it (i.e.
	// every test except the M3.2a pulse suite) get a nil pool.
	if responderURL := os.Getenv("PULSE_RESPONDER_DATABASE_URL"); responderURL != "" {
		responderPool, err := pgxpool.New(ctx, responderURL)
		if err != nil {
			migPool.Close()
			appPool.Close()
			t.Fatalf("connect pulse responder pool: %v", err)
		}
		if err := assertRole(ctx, responderPool, "hr_dashboard_pulse_responder"); err != nil {
			migPool.Close()
			appPool.Close()
			responderPool.Close()
			t.Fatalf("pulse responder pool role check: %v", err)
		}
		h.PulseResponder = responderPool
	}

	t.Cleanup(func() {
		h.Migration.Close()
		h.App.Close()
		if h.PulseResponder != nil {
			h.PulseResponder.Close()
		}
	})
	return h
}

// AsActor opens a transaction on the app pool, binds the actor context as
// transaction-scoped settings, and invokes fn. The transaction is always
// rolled back at the end; tests should not rely on persisted writes from
// within AsActor. Use the Migration pool for setup/teardown that must persist.
//
// Using set_config(name, value, true) is equivalent to SET LOCAL but accepts
// parameter binding, which avoids string concatenation of actor identifiers
// into SQL.
func (h *Harness) AsActor(t *testing.T, actor ActorContext, fn func(ctx context.Context, tx pgx.Tx)) {
	t.Helper()
	ctx := context.Background()

	conn, err := h.App.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire app conn: %v", err)
	}
	defer conn.Release()

	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	for _, set := range []struct {
		name, value string
	}{
		{"app.actor_id", actor.ActorID},
		{"app.purpose", actor.Purpose},
		{"app.request_id", actor.RequestID},
	} {
		if _, err := tx.Exec(ctx,
			"SELECT set_config($1, $2, true)",
			set.name, set.value,
		); err != nil {
			t.Fatalf("set %s=%q: %v", set.name, set.value, err)
		}
	}

	fn(ctx, tx)
}

func assertRole(ctx context.Context, pool *pgxpool.Pool, expected string) error {
	var actual string
	if err := pool.QueryRow(ctx, "SELECT current_user").Scan(&actual); err != nil {
		return fmt.Errorf("query current_user: %w", err)
	}
	if actual != expected {
		return fmt.Errorf("connected as %q, expected %q", actual, expected)
	}
	return nil
}
