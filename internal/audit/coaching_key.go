package audit

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// BindCoachingKey binds the coaching-note encryption key to the
// executing transaction via set_config('app.coaching_key', $1, true).
// SQL statements that need the key MUST reference it as
// current_setting('app.coaching_key') instead of taking it as a SQL
// bind parameter — passing the key as $N exposes the literal value
// to verbose query logging / auto_explain.log_parameters / EXPLAIN
// ANALYZE on the runtime query.
//
// Caller contract: invoke this inside the same transaction that will
// run the pgp_sym_encrypt / pgp_sym_decrypt SQL. The set_config
// scoping (third arg = true) makes the binding tx-local: settings
// die on commit/rollback so pooled connections cannot leak the key
// to the next caller. The transaction must already have actor
// context bound (app.actor_id / app.purpose / app.request_id) — this
// helper does NOT set those; it is composed alongside the existing
// per-package bindActorContext helpers.
//
// Doc 2 (threat model) v1.3 "(M5.x PR B) Coaching-note encryption
// key bound as a SQL parameter" pins the rationale. Doc 1 (design
// principles) "Locked hardening guarantees (M5.x PR B)" pins the
// invariant: the literal key value MUST NOT appear in any SQL
// statement string.
//
// Empty key: a no-op. Some legitimate call paths don't end up
// invoking pgp_sym_* (e.g., a redaction-request with no
// justification text, an attached source of kind=link, a
// pulse response with no free-text answers). Those callers
// still invoke BindCoachingKey so that this helper remains the
// single source of truth for "the key the next pgp_sym_* call
// will see", but with no key to bind, the GUC stays unset.
//
// If a SQL statement in the same transaction then references
// current_setting('app.coaching_key') with the empty / NULL
// value, pgp_sym_encrypt / pgp_sym_decrypt will fail at the
// pgcrypto layer. That is the correct failure mode — the path
// that actually needs the key surfaces the missing-key error
// where it matters, while paths that don't need it proceed
// unaffected.
func BindCoachingKey(ctx context.Context, tx pgx.Tx, key string) error {
	if key == "" {
		return nil
	}
	if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", "app.coaching_key", key); err != nil {
		return fmt.Errorf("audit: bind app.coaching_key: %w", err)
	}
	return nil
}
