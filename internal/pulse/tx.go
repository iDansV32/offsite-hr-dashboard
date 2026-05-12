package pulse

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// runTx is the pulse-package transaction helper. Same shape as the
// meetings + coaching helpers: acquire a connection, open a tx, bind
// (app.actor_id, app.purpose, app.request_id) as tx-scoped settings
// via SELECT set_config(..., true), invoke fn, commit. Tx-scoped
// settings die at commit / rollback so a pooled connection cannot
// leak one operation's context to the next.
//
// Duplicated rather than imported from internal/meetings or
// internal/coaching because cross-package imports for a six-line
// helper would couple domains; the helper itself is intent.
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
