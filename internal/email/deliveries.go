package email

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// queryRowExecer is the minimal subset of pgx.Tx / *pgxpool.Pool /
// pgxpool.Conn that the deliveries writer needs. Accepting an
// interface keeps the writer usable from any of: a pool, a single
// connection, or an in-progress transaction. The mailers use a tx
// so their queued+commit and sent/failed-flip steps stay coherent.
//
// Only Exec is required because writeQueued mints the delivery id
// client-side rather than relying on `INSERT ... RETURNING id`. See
// the long-form rationale on writeQueued.
type queryRowExecer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// ErrEmptyRedactedURL is returned by writeQueued when the caller
// hasn't supplied a redacted URL. The audit posture (design §5.5)
// requires every row to carry one.
var ErrEmptyRedactedURL = errors.New("email: deliveries row requires RedactedURL")

// writeQueued inserts an email_deliveries row in status='queued'.
// The caller MUST have bound app.actor_id via set_config before the
// insert (any value is acceptable for the WITH CHECK; matching
// sent_by is what matters). The RLS policy email_deliveries_insert
// enforces sent_by::text = app.actor_id OR sent_by IS NULL.
//
// IMPORTANT: this function mints the row id client-side rather than
// relying on `INSERT ... RETURNING id`. Reason: the
// email_deliveries_select RLS policy (migration 035) requires
// either the email_deliveries_view purpose + admin/policy_owner
// role, OR sent_by::text = actor_id. A dev ConsoleMailer.Send with
// SentBy=uuid.Nil writes a row whose sent_by IS NULL — visible to
// neither branch of the SELECT policy. INSERT ... RETURNING would
// then fail with 42501 because PG runs the SELECT policy to read
// the RETURNING column. Generating the id in Go side-steps that
// path entirely (the INSERT succeeds under the WITH CHECK; no
// post-INSERT SELECT is required).
//
// Returns the minted email_deliveries.id; the caller passes that to
// markSent / markFailed to flip status after the transport finishes.
func writeQueued(ctx context.Context, db queryRowExecer, msg Message, mailerName string) (uuid.UUID, error) {
	if msg.RedactedURL == "" {
		return uuid.Nil, ErrEmptyRedactedURL
	}
	if msg.CorrelatedRecordType == "" {
		return uuid.Nil, errors.New("email: deliveries row requires CorrelatedRecordType")
	}
	if msg.CorrelatedRecordID == uuid.Nil {
		return uuid.Nil, errors.New("email: deliveries row requires CorrelatedRecordID")
	}
	if msg.Subject == "" {
		return uuid.Nil, errors.New("email: deliveries row requires Subject")
	}

	// token_digest is nullable in the table; pass nil when empty so
	// the ed_token_digest_size CHECK passes (it only fires on
	// non-NULL values).
	var digest any
	if len(msg.TokenDigest) > 0 {
		digest = msg.TokenDigest
	}

	// sent_by is nullable in the schema (dev seed via ConsoleMailer
	// can leave it NULL). When SentBy is zero we pass nil so the
	// RLS predicate's "OR sent_by IS NULL" branch matches.
	var sentBy any
	if msg.SentBy != uuid.Nil {
		sentBy = msg.SentBy
	}

	id := uuid.New()
	_, err := db.Exec(ctx, `
		INSERT INTO email_deliveries
		    (id, kind, to_person_id, to_email,
		     record_type, record_id,
		     token_digest, mailer_name, status,
		     subject_snapshot, redacted_url, sent_by)
		VALUES ($1, $2, $3, $4,
		        $5, $6,
		        $7, $8, 'queued',
		        $9, $10, $11)`,
		id, string(msg.Kind), msg.ToPersonID, msg.ToEmail,
		msg.CorrelatedRecordType, msg.CorrelatedRecordID,
		digest, mailerName,
		msg.Subject, msg.RedactedURL, sentBy,
	)
	if err != nil {
		return uuid.Nil, fmt.Errorf("email: insert email_deliveries queued row: %w", err)
	}
	return id, nil
}

// markSent flips a queued row to status='sent' + sent_at=NOW() and
// optionally stores the provider's message id. The UPDATE is gated
// by the RLS email_deliveries_update policy (same actor) +
// ed_status_consistency CHECK (sent requires sent_at IS NOT NULL).
func markSent(ctx context.Context, db queryRowExecer, deliveryID uuid.UUID, providerMessageID string) error {
	var pmid any
	if providerMessageID != "" {
		pmid = providerMessageID
	}
	tag, err := db.Exec(ctx, `
		UPDATE email_deliveries
		   SET status='sent', sent_at=NOW(), provider_message_id=$2
		 WHERE id=$1 AND status='queued'`,
		deliveryID, pmid)
	if err != nil {
		return fmt.Errorf("email: mark sent: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("email: mark sent: row %s not in queued state", deliveryID)
	}
	return nil
}

// markFailed flips a queued row to status='failed' + failed_at=NOW()
// and stores a short provider_response. The provider_response is
// truncated to 500 chars defensively — the column has no length cap
// but log indexers may be sensitive.
func markFailed(ctx context.Context, db queryRowExecer, deliveryID uuid.UUID, providerResponse string) error {
	if len(providerResponse) > 500 {
		providerResponse = providerResponse[:500]
	}
	var resp any
	if providerResponse != "" {
		resp = providerResponse
	}
	tag, err := db.Exec(ctx, `
		UPDATE email_deliveries
		   SET status='failed', failed_at=NOW(), provider_response=$2
		 WHERE id=$1 AND status='queued'`,
		deliveryID, resp)
	if err != nil {
		return fmt.Errorf("email: mark failed: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("email: mark failed: row %s not in queued state", deliveryID)
	}
	return nil
}

