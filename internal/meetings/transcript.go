package meetings

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TranscriptResult is the M3.4.1 Stage 3 return shape. Sentences
// live in process memory for the duration of one request; callers
// MUST NOT persist them. The bytesFetched count is recorded in
// audit.transcript_fetches; content is not.
type TranscriptResult struct {
	Sentences    []FirefliesSentence
	BytesFetched int
}

// LoadTranscript fetches transcript sentences for one meeting,
// scoped to the actor's RLS visibility under purpose=meeting_view.
// Lands one audit.transcript_fetches row per attempt — never the
// sentence content. Returns in-memory result.
//
// Contract (binding from docs/M3.4.1-meeting-detail-page-design.md §9 Stage 3):
//
//   - Verify the actor can see the meeting under meeting_view (RLS).
//     A deny collapses to ErrUniformNotFound (no audit row written;
//     the actor never reached the fetch path).
//   - Refuse if availability_status='unavailable': the M3.6
//     tombstone makes the row visible to leads (migration 021), but
//     fetching a Fireflies transcript for a meeting Fireflies has
//     stopped returning is pointless. Returns ErrUniformNotFound,
//     no audit row.
//   - The cid==subject_person_id route assertion is the CALLER's
//     responsibility (M3.4.1 §6a). LoadTranscript trusts its
//     meetingID input was already scope-asserted at the route.
//   - Call client.GetTranscriptSentences. Always write an
//     audit.transcript_fetches row recording the actor, meeting,
//     bytes, and outcome ('delivered' on success, 'failed' on
//     non-timeout errors, 'timeout' if the error matches a
//     context-deadline pattern).
//   - Return the in-memory sentences. The CALLER must not persist.
//
// Posture-runtime gating (configured via env, see api.gateStatus) is
// the CALLER's responsibility too — this function trusts the route
// layer to refuse when the Fireflies posture isn't configured.
func LoadTranscript(
	ctx context.Context,
	pool *pgxpool.Pool,
	client FirefliesClient,
	actorID, meetingID, requestID uuid.UUID,
) (TranscriptResult, error) {
	if actorID == uuid.Nil {
		return TranscriptResult{}, errors.New("meetings: LoadTranscript requires actorID")
	}
	if meetingID == uuid.Nil {
		return TranscriptResult{}, errors.New("meetings: LoadTranscript requires meetingID")
	}
	if requestID == uuid.Nil {
		return TranscriptResult{}, errors.New("meetings: LoadTranscript requires requestID")
	}
	if client == nil {
		return TranscriptResult{}, errors.New("meetings: LoadTranscript requires client")
	}

	// Phase 1: RLS-gated metadata lookup. We need the
	// fireflies_meeting_id to call Fireflies, and the
	// availability_status to refuse on tombstones. Both come
	// from the meeting_records row; the SELECT runs under
	// meeting_view so the lead's RLS policy (M3.4 v1.1 +
	// migration 021) decides visibility.
	var (
		firefliesID         string
		availability        string
	)
	loadErr := runTx(ctx, pool, actorID, "meeting_view", requestID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT fireflies_meeting_id, availability_status::text
			FROM meeting_records
			WHERE id = $1`, meetingID,
		).Scan(&firefliesID, &availability)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUniformNotFound
		}
		return err
	})
	if loadErr != nil {
		if errors.Is(loadErr, ErrUniformNotFound) {
			return TranscriptResult{}, ErrUniformNotFound
		}
		return TranscriptResult{}, fmt.Errorf("meetings: load meeting for transcript: %w", loadErr)
	}
	if availability == string(AvailabilityUnavailable) {
		// M3.6 tombstone — the meeting metadata is preserved
		// for the lead to see, but Fireflies no longer holds
		// the transcript. Refuse the fetch attempt; no audit
		// row (we never reached out to Fireflies).
		return TranscriptResult{}, ErrUniformNotFound
	}

	// Phase 2: live fetch. Whatever the outcome, an audit row
	// lands recording the attempt. We compute the outcome label
	// from the error shape: nil → 'delivered', a context-cancel
	// or deadline-exceeded → 'timeout', anything else → 'failed'.
	sentences, bytesFetched, fetchErr := client.GetTranscriptSentences(ctx, firefliesID)
	outcome := classifyFetchOutcome(fetchErr)

	// Phase 3: write the audit row. Done under the same
	// purpose=meeting_view tx-binding so the actor_id check on
	// audit.transcript_fetches' INSERT policy passes. The
	// request_id matches what was passed in so a future
	// correlation across http_request log + audit row works.
	auditErr := runTx(ctx, pool, actorID, "meeting_view", uuid.New(), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO audit.transcript_fetches (
				request_id, actor_id, fireflies_meeting_id,
				meeting_record_id, bytes_fetched, fetch_outcome, fetch_kind
			) VALUES ($1, $2, $3, $4, $5, $6, 'transcript')`,
			requestID, actorID, firefliesID, meetingID, bytesFetched, outcome,
		)
		return err
	})
	if auditErr != nil {
		// If we can't persist the audit row, refuse the read —
		// the trust artifact is the audit, not the response.
		// Same shape as the existing audit-write failures in
		// audit.ReadRecord.
		return TranscriptResult{}, fmt.Errorf("meetings: write transcript_fetches audit: %w", auditErr)
	}

	if fetchErr != nil {
		// Audit row recorded the failure; surface it to the
		// caller. The route handler maps this to a uniform 404
		// (same shape as the M3.1a unauthorized-read path).
		return TranscriptResult{}, fetchErr
	}

	return TranscriptResult{
		Sentences:    sentences,
		BytesFetched: bytesFetched,
	}, nil
}

// classifyFetchOutcome maps a Fireflies-fetch error into the
// audit table's fetch_outcome enum ('delivered'|'failed'|'timeout').
// nil → 'delivered'. Context-deadline errors → 'timeout'.
// Anything else → 'failed'. The enum's CHECK constraint
// (migration 022) rejects unknown values, so this function MUST
// return one of the three literals.
func classifyFetchOutcome(err error) string {
	if err == nil {
		return "delivered"
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "timeout"
	}
	return "failed"
}
