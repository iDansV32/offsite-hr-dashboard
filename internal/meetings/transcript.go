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

// TranscriptResult is the M3.4.1 Stage 3 return shape. Sentences
// live in process memory for the duration of one request; callers
// MUST NOT persist them. The bytesFetched count is recorded in
// audit.transcript_fetches; content is not.
type TranscriptResult struct {
	Sentences    []FirefliesSentence
	BytesFetched int
}

// LoadTranscript fetches transcript sentences for one meeting, routed
// through the canonical audit.ReadRecord path under purpose=meeting_view
// (AGENTS hard rule 3). Returns the in-memory result; the CALLER must
// not persist the sentences.
//
// Audit model (SEC-001 remediation): the transcript CONTENT read is a
// sensitive read, so it goes through audit.ReadRecord exactly like
// ReadMeeting. An authorization row lands for EVERY decision — including
// denies, closing the prior no-audit-on-deny gap (NEW-007). It records
// the meeting subject (NEW-006) whenever the meeting is loadable under
// RLS; a no-visible-row deny records a NULL subject, consistent with
// ReadMeeting (a denied actor read nothing, so there is no subject to
// attribute, and recovering it would require bypassing RLS). On an allow,
// a terminal delivery row records the fetch outcome. A supplementary
// audit.transcript_fetches row records the byte count + fetch_kind that
// the generic delivery row does not. The sentence content never flows
// through the audit layer (the fetcher returns a nil payload and captures
// the result in a local var).
//
// Contract (binding from docs/M3.4.1-meeting-detail-page-design.md §9 Stage 3):
//
//   - Authorization is decided under meeting_view via RLS (the lead's
//     policy, M3.4 v1.1 + migration 021). A deny collapses to
//     ErrUniformNotFound — but, unlike before, the authorization row is
//     still written.
//   - An availability_status='unavailable' meeting (M3.6 tombstone,
//     migration 021) stays visible to leads but its transcript is no
//     longer fetchable; the read is authorized but the delivery fails,
//     recorded as an allow + failed pair and surfaced as
//     ErrUniformNotFound.
//   - The cid==subject_person_id route assertion is the CALLER's
//     responsibility (M3.4.1 §6a). LoadTranscript trusts its meetingID
//     input was already scope-asserted at the route.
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

	var (
		firefliesID  string
		availability string
		result       TranscriptResult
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
			// RLS-gated metadata lookup. A deny (no visible row) comes
			// back as ErrNoRows under the lead's meeting_view policy.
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
			// Authorized, but the content is gone — record an allow +
			// failed delivery (better than the prior silent 404).
			return audit.Failed, nil, ErrUniformNotFound
		}
		sentences, bytesFetched, fetchErr := client.GetTranscriptSentences(ctx, firefliesID)
		outcome := classifyAuditOutcome(fetchErr)
		if auditErr := writeTranscriptFetch(ctx, pool, actorID, requestID, firefliesID, meetingID, bytesFetched, outcome, "transcript"); auditErr != nil {
			// The supplementary byte-detail row is part of the trust
			// artifact; refuse the read if it can't be written.
			return audit.Failed, nil, fmt.Errorf("meetings: write transcript_fetches audit: %w", auditErr)
		}
		if fetchErr != nil {
			return outcome, nil, fetchErr
		}
		// Content stays in the local var, NOT the payload — no sentence
		// text flows through audit.ReadRecord.
		result = TranscriptResult{Sentences: sentences, BytesFetched: bytesFetched}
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
		// decide() failed before any audit row was written.
		return TranscriptResult{}, err
	}
	if !res.Decision.IsAllow() {
		return TranscriptResult{}, ErrUniformNotFound
	}
	if err != nil {
		// Allow + failed delivery. An unavailable tombstone collapses to
		// a uniform 404; a live-fetch error surfaces raw so the route
		// handler can render a 502 (couldn't reach Fireflies).
		if errors.Is(err, ErrUniformNotFound) {
			return TranscriptResult{}, ErrUniformNotFound
		}
		return TranscriptResult{}, err
	}
	return result, nil
}

// classifyAuditOutcome maps a Fireflies-fetch error to an audit.Outcome.
// Its string form also feeds the audit.transcript_fetches.fetch_outcome
// enum, whose values ('delivered'|'failed'|'timeout') match. nil →
// delivered; context cancel/deadline → timeout; anything else → failed.
func classifyAuditOutcome(err error) audit.Outcome {
	if err == nil {
		return audit.Delivered
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return audit.Timeout
	}
	return audit.Failed
}

// writeTranscriptFetch records the supplementary byte-detail forensic
// row (bytes + fetch_kind) that the generic delivery row does not
// capture. Shared by LoadTranscript and LoadSummary. Runs under its own
// short transaction; the GUC binding uses a fresh request_id while the
// row stores the caller's requestID for http-log correlation, matching
// the audit.transcript_fetches INSERT policy.
func writeTranscriptFetch(
	ctx context.Context,
	pool *pgxpool.Pool,
	actorID, requestID uuid.UUID,
	firefliesID string,
	meetingID uuid.UUID,
	bytesFetched int,
	outcome audit.Outcome,
	kind string,
) error {
	return runTx(ctx, pool, actorID, "meeting_view", uuid.New(), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO audit.transcript_fetches (
				request_id, actor_id, fireflies_meeting_id,
				meeting_record_id, bytes_fetched, fetch_outcome, fetch_kind
			) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			requestID, actorID, firefliesID, meetingID, bytesFetched, string(outcome), kind,
		)
		return err
	})
}
