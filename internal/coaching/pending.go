package coaching

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PendingRedactionRequest describes a redaction request that has not yet
// been resolved. The justification ciphertext is deliberately NOT exposed
// — the v0.5 lead UI shows only the reason category on the tombstone.
type PendingRedactionRequest struct {
	RequestID       uuid.UUID
	TimelineEntryID uuid.UUID
	RequestedBy     uuid.UUID
	RequestedAt     time.Time
	ReasonCategory  string
}

// ListPendingRedactionRequests returns the pending requests visible to
// the given actor for the supplied set of timeline entry IDs. The lead
// UI calls this alongside its timeline fetch to render pending banners
// without making the read path itself heavier.
//
// "Visible" is enforced by RLS on redaction_requests: in v0.5 the
// requesting lead is the only one who can SELECT their own requests,
// which matches the M1 lead-only product surface exactly.
//
// Note: this function does NOT go through audit.ReadRecord. The
// per-record audit is the underlying coaching-note read; layering a
// per-pending-status audit on top would double-count without telling
// us anything useful. If a future product surface (subject audit
// view, policy-owner queue) needs per-pending-status audit, it will
// add its own audited path rather than retrofitting this helper.
func ListPendingRedactionRequests(
	ctx context.Context,
	pool *pgxpool.Pool,
	actorID uuid.UUID,
	recordIDs []uuid.UUID,
) (map[uuid.UUID]PendingRedactionRequest, error) {
	if actorID == uuid.Nil {
		return nil, errors.New("coaching: ListPendingRedactionRequests requires actorID")
	}
	if len(recordIDs) == 0 {
		return map[uuid.UUID]PendingRedactionRequest{}, nil
	}

	out := make(map[uuid.UUID]PendingRedactionRequest, len(recordIDs))

	// Purpose is timeline_view: pending status is part of the lead's
	// timeline experience, not a redaction-submission act. The SELECT
	// policy on redaction_requests doesn't gate on purpose, so this
	// choice is purely semantic.
	err := runTx(ctx, pool, actorID, "timeline_view", uuid.New(), func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT rr.id, rr.timeline_entry_id, rr.requested_by, rr.requested_at, rr.reason_category::text
			FROM redaction_requests rr
			LEFT JOIN redaction_request_resolutions rrr ON rrr.request_id = rr.id
			WHERE rr.timeline_entry_id = ANY($1)
			  AND rr.redacted_at IS NULL
			  AND rrr.id IS NULL`,
			recordIDs,
		)
		if err != nil {
			return fmt.Errorf("query pending: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var p PendingRedactionRequest
			if err := rows.Scan(&p.RequestID, &p.TimelineEntryID, &p.RequestedBy, &p.RequestedAt, &p.ReasonCategory); err != nil {
				return fmt.Errorf("scan: %w", err)
			}
			out[p.TimelineEntryID] = p
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
