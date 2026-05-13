package profiles

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// runTx is the profiles-package transaction helper. Same
// shape as clientsledger.runTx and meetings.runTx: acquire
// a connection, open a tx, bind (app.actor_id, app.purpose,
// app.request_id) as tx-scoped settings via set_config(...,
// true), run fn, commit. Tx-scoped settings die at
// commit / rollback so a pooled connection cannot leak one
// operation's context into the next.
//
// Duplicated rather than imported from a neighbouring package
// because cross-package importing for a six-line helper would
// couple two domains.
func runTx(
	ctx context.Context,
	pool *pgxpool.Pool,
	actor uuid.UUID,
	purpose string,
	request uuid.UUID,
	fn func(tx pgx.Tx) error,
) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()

	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, kv := range []struct{ name, value string }{
		{"app.actor_id", actor.String()},
		{"app.purpose", purpose},
		{"app.request_id", request.String()},
	} {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", kv.name, kv.value); err != nil {
			return fmt.Errorf("set %s: %w", kv.name, err)
		}
	}

	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
