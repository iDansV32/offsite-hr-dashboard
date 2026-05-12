package meetings

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SummaryResult is the M3.4.1 Stage 2 return shape. The summary
// lives in process memory for one request; callers MUST NOT
// persist it. The bytesFetched count is recorded in
// audit.transcript_fetches (with fetch_kind='summary'); content
// is not.
type SummaryResult struct {
	Summary      FirefliesSummary
	BytesFetched int
}

// LoadSummary fetches Fireflies-native summary fields for one
// meeting, scoped to the actor's RLS visibility under
// purpose=meeting_view. Lands one audit.transcript_fetches row
// per attempt with fetch_kind='summary' — never the summary
// content. Returns the in-memory result.
//
// Contract mirrors LoadTranscript (M3.4.1 Stage 3):
//
//   - Verify the actor can see the meeting under meeting_view
//     (RLS). A deny collapses to ErrUniformNotFound with no
//     audit row written.
//   - Refuse if availability_status='unavailable': the meeting
//     row stays visible to leads (M3.6 tombstone via migration
//     021) so the metadata page renders, but fetching a
//     summary from Fireflies for a meeting Fireflies has
//     stopped returning is pointless. ErrUniformNotFound; no
//     audit row.
//   - The cid==subject_person_id route assertion is the
//     CALLER's responsibility (M3.4.1 §6a). LoadSummary trusts
//     its meetingID input was already scope-asserted at the
//     route.
//   - Call client.GetSummary. Always write an
//     audit.transcript_fetches row with fetch_kind='summary',
//     recording actor + meeting + bytes + outcome.
//   - Return the in-memory summary. The CALLER must not
//     persist.
//
// Posture-runtime gating (env var configured; client wired) is
// the CALLER's responsibility — this function trusts the route
// layer to refuse when the Fireflies posture isn't configured.
func LoadSummary(
	ctx context.Context,
	pool *pgxpool.Pool,
	client FirefliesClient,
	actorID, meetingID, requestID uuid.UUID,
) (SummaryResult, error) {
	if actorID == uuid.Nil {
		return SummaryResult{}, errors.New("meetings: LoadSummary requires actorID")
	}
	if meetingID == uuid.Nil {
		return SummaryResult{}, errors.New("meetings: LoadSummary requires meetingID")
	}
	if requestID == uuid.Nil {
		return SummaryResult{}, errors.New("meetings: LoadSummary requires requestID")
	}
	if client == nil {
		return SummaryResult{}, errors.New("meetings: LoadSummary requires client")
	}

	// Phase 1: RLS-gated metadata lookup. Pulls fireflies_meeting_id
	// + availability. Mirrors LoadTranscript's phase 1.
	var (
		firefliesID  string
		availability string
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
			return SummaryResult{}, ErrUniformNotFound
		}
		return SummaryResult{}, fmt.Errorf("meetings: load meeting for summary: %w", loadErr)
	}
	if availability == string(AvailabilityUnavailable) {
		// M3.6 tombstone — metadata is preserved for the lead,
		// but Fireflies no longer holds the meeting. Refuse the
		// fetch attempt; no audit row (we never reached out to
		// Fireflies).
		return SummaryResult{}, ErrUniformNotFound
	}

	// Phase 2: live fetch. Whatever the outcome, the audit row
	// lands recording the attempt.
	summary, bytesFetched, fetchErr := client.GetSummary(ctx, firefliesID)
	outcome := classifyFetchOutcome(fetchErr)

	// Phase 3: write the audit row with fetch_kind='summary'.
	// Same tx-binding pattern as the transcript audit. The
	// fresh request_id for the INSERT's app.request_id tx
	// setting is intentional — the audit row's own request_id
	// column carries the caller-supplied requestID so the
	// transcript_fetches row correlates with the http_request
	// log line.
	auditErr := runTx(ctx, pool, actorID, "meeting_view", uuid.New(), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO audit.transcript_fetches (
				request_id, actor_id, fireflies_meeting_id,
				meeting_record_id, bytes_fetched, fetch_outcome, fetch_kind
			) VALUES ($1, $2, $3, $4, $5, $6, 'summary')`,
			requestID, actorID, firefliesID, meetingID, bytesFetched, outcome,
		)
		return err
	})
	if auditErr != nil {
		// Refuse the read on audit-write failure. Same shape as
		// the existing audit-write failures in audit.ReadRecord
		// + LoadTranscript.
		return SummaryResult{}, fmt.Errorf("meetings: write summary fetch audit: %w", auditErr)
	}

	if fetchErr != nil {
		// Audit row recorded the failure; surface it to the
		// caller. The route handler maps this to a uniform 404.
		return SummaryResult{}, fetchErr
	}

	return SummaryResult{
		Summary:      summary,
		BytesFetched: bytesFetched,
	}, nil
}
