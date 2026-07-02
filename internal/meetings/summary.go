package meetings

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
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

// LoadSummary fetches Fireflies-native summary fields for one meeting,
// routed through the canonical audit.ReadRecord path under
// purpose=meeting_view (AGENTS hard rule 3). Mirrors LoadTranscript's
// audit model exactly (SEC-001 remediation): an authorization row lands
// for every decision including denies (NEW-007), recording the meeting
// subject (NEW-006) whenever the meeting is loadable under RLS — a
// no-visible-row deny records a NULL subject, consistent with ReadMeeting.
// On an allow, a terminal delivery row records the outcome, and a
// supplementary audit.transcript_fetches row (fetch_kind='summary')
// records the byte count. Summary content never flows through the audit
// layer. Returns the in-memory result; the CALLER must not persist.
//
// Contract mirrors LoadTranscript:
//
//   - Authorization decided under meeting_view via RLS; a deny collapses
//     to ErrUniformNotFound with the authorization row still written.
//   - An availability_status='unavailable' meeting (M3.6 tombstone) is
//     authorized but its summary is no longer fetchable: recorded as an
//     allow + failed pair, surfaced as ErrUniformNotFound.
//   - The cid==subject_person_id route assertion is the CALLER's
//     responsibility (M3.4.1 §6a).
//
// Posture-runtime gating (env var configured; client wired) is the
// CALLER's responsibility — this function trusts the route layer to
// refuse when the Fireflies posture isn't configured.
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

	var (
		firefliesID  string
		availability string
		result       SummaryResult
	)

	decide := func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) {
		decision := audit.DenyNoGrant
		var extras audit.DeciderExtras
		err := runTx(ctx, pool, actorID, "meeting_view", requestID, func(tx pgx.Tx) error {
			var authActive bool
			err := tx.QueryRow(ctx,
				`SELECT auth_active FROM people WHERE id = $1`, actorID,
			).Scan(&authActive)
			if errors.Is(err, pgx.ErrNoRows) {
				decision = audit.DenyInactiveAuth
				return nil
			}
			if err != nil {
				return fmt.Errorf("check actor: %w", err)
			}
			if !authActive {
				decision = audit.DenyInactiveAuth
				return nil
			}
			var subjectN *uuid.UUID
			err = tx.QueryRow(ctx, `
				SELECT fireflies_meeting_id, availability_status::text, subject_person_id
				FROM meeting_records
				WHERE id = $1`, meetingID,
			).Scan(&firefliesID, &availability, &subjectN)
			if errors.Is(err, pgx.ErrNoRows) {
				decision = audit.DenyNoGrant
				return nil
			}
			if err != nil {
				return err
			}
			if subjectN != nil {
				extras.SubjectID = *subjectN
			}
			decision = audit.Allow
			return nil
		})
		if err != nil {
			return "", audit.DeciderExtras{}, err
		}
		return decision, extras, nil
	}

	fetch := func(ctx context.Context) (audit.Outcome, []byte, error) {
		if availability == string(AvailabilityUnavailable) {
			return audit.Failed, nil, ErrUniformNotFound
		}
		summary, bytesFetched, fetchErr := client.GetSummary(ctx, firefliesID)
		outcome := classifyAuditOutcome(fetchErr)
		if auditErr := writeTranscriptFetch(ctx, pool, actorID, requestID, firefliesID, meetingID, bytesFetched, outcome, "summary"); auditErr != nil {
			return audit.Failed, nil, fmt.Errorf("meetings: write summary fetch audit: %w", auditErr)
		}
		if fetchErr != nil {
			return outcome, nil, fetchErr
		}
		result = SummaryResult{Summary: summary, BytesFetched: bytesFetched}
		return audit.Delivered, nil, nil
	}

	res, err := audit.ReadRecord(ctx, pool, audit.ReadRequest{
		ActorID:     actorID,
		PurposeName: "meeting_view",
		RequestID:   requestID,
		RecordType:  "meeting",
		RecordID:    meetingID,
	}, decide, fetch)
	if res == nil {
		return SummaryResult{}, err
	}
	if !res.Decision.IsAllow() {
		return SummaryResult{}, ErrUniformNotFound
	}
	if err != nil {
		if errors.Is(err, ErrUniformNotFound) {
			return SummaryResult{}, ErrUniformNotFound
		}
		return SummaryResult{}, err
	}
	return result, nil
}
