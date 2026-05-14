package invites

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// runTx mirrors the team / clientsledger / profiles helper. Binds
// (app.actor_id, app.purpose, app.request_id) as tx-local settings
// via set_config, runs fn, commits on nil return. Tx-local
// settings die with the tx so a pooled connection can't leak one
// invite operation's context into the next.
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
			return fmt.Errorf("invites: set %s: %w", kv.name, err)
		}
	}

	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
