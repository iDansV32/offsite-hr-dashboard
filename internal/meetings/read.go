package meetings

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
)

// ErrUniformNotFound is the uniform-shape error returned on any deny
// decision, mirroring the coaching package. Callers map it to a 404.
var ErrUniformNotFound = errors.New("meetings: uniform_not_found")

// ListForContractor returns meeting metadata for a contractor visible
// to the actor under purpose=meeting_view. RLS does the heavy lifting:
// only meetings whose subject is a contractor in an active relationship
// with the actor (a current lead) are returned. The list is metadata
// only and is NOT per-row audited — that matches the source-list shape
// in M2.3, and mirrors the design v1.1 test contract.
//
// Returns an empty slice on a no-match (uniform shape with the "no
// meetings to show" UI state).
func ListForContractor(
	ctx context.Context,
	pool *pgxpool.Pool,
	actorID, contractorID uuid.UUID,
) ([]MeetingListItem, error) {
	if actorID == uuid.Nil {
		return nil, errors.New("meetings: ListForContractor requires actorID")
	}
	if contractorID == uuid.Nil {
		return nil, errors.New("meetings: ListForContractor requires contractorID")
	}

	var out []MeetingListItem
	err := runTx(ctx, pool, actorID, "meeting_view", uuid.New(), func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT m.id, m.started_at, m.duration_minutes, m.title,
			       COALESCE(m.organizer_email, ''),
			       COALESCE(m.organizer_name, ''),
			       m.meeting_type::text,
			       (SELECT COUNT(*) FROM meeting_participants p WHERE p.meeting_record_id = m.id),
			       m.fireflies_url,
			       m.availability_status::text
			FROM meeting_records m
			WHERE m.subject_person_id = $1
			ORDER BY m.started_at DESC`,
			contractorID,
		)
		if err != nil {
			return fmt.Errorf("query meetings: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var (
				item         MeetingListItem
				durationN    *int
				meetingType  string
				availability string
			)
			if err := rows.Scan(
				&item.ID, &item.StartedAt, &durationN, &item.Title,
				&item.OrganizerEmail, &item.OrganizerName,
				&meetingType, &item.ParticipantCount, &item.FirefliesURL,
				&availability,
			); err != nil {
				return fmt.Errorf("scan meeting: %w", err)
			}
			if durationN != nil {
				item.DurationMinutes = *durationN
			}
			item.MeetingType = MeetingType(meetingType)
			item.AvailabilityStatus = Availability(availability)
			out = append(out, item)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReadResult is the audited-read shape for a single meeting record.
// Detail is populated only on allow_*; Decision/Outcome describe the
// audit trail in every case.
type ReadResult struct {
	Decision audit.Decision
	Outcome  audit.Outcome
	Detail   MeetingDetail
}

// ReadMeeting performs an audited read of a single meeting record.
// Lands two audit rows (authorization + delivery) via audit.ReadRecord,
// matching the coaching-note pattern.
//
// Decider logic (purpose=meeting_view):
//  1. Actor.auth_active = true                       else DenyInactiveAuth
//  2. Meeting row visible under RLS                  else DenyNoGrant
//     (lead's SELECT policy on meeting_records requires an active
//     relationship to the meeting's subject; absent that the SELECT
//     returns zero rows and the decider can't load the envelope)
//  3. otherwise                                      → Allow
//
// No consent gate (yet) — meeting metadata is not in the same
// purpose-scoped consent regime as coaching notes for M3.1a. A
// follow-up may add a meeting-specific consent purpose; logged in the
// M3.0 design doc's open follow-ups.
func ReadMeeting(
	ctx context.Context,
	pool *pgxpool.Pool,
	actorID, meetingID, requestID uuid.UUID,
) (*ReadResult, error) {
	if actorID == uuid.Nil {
		return nil, errors.New("meetings: ReadMeeting requires actorID")
	}
	if meetingID == uuid.Nil {
		return nil, errors.New("meetings: ReadMeeting requires meetingID")
	}
	if requestID == uuid.Nil {
		return nil, errors.New("meetings: ReadMeeting requires requestID")
	}

	var (
		detail    MeetingDetail
		subjectID uuid.UUID
		found     bool
	)

	decide := func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) {
		var decision audit.Decision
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

			var (
				ffID              string
				durationN         *int
				meetingType       string
				organizerEm       *string
				organizerNm       *string
				meetingLinkN      *string
				startedAt         time.Time
				firefliesURL      string
				title             string
				subjectN          *uuid.UUID
				lastSeenAt        time.Time
				availability      string
				unavailableSince  *time.Time
			)
			err = tx.QueryRow(ctx, `
				SELECT id, fireflies_meeting_id, started_at, duration_minutes,
				       title, organizer_email, organizer_name, fireflies_url,
				       meeting_link, meeting_type::text, subject_person_id,
				       last_seen_at, availability_status::text, unavailable_since
				FROM meeting_records
				WHERE id = $1`, meetingID,
			).Scan(&detail.ID, &ffID, &startedAt, &durationN, &title,
				&organizerEm, &organizerNm, &firefliesURL, &meetingLinkN,
				&meetingType, &subjectN, &lastSeenAt,
				&availability, &unavailableSince)
			if errors.Is(err, pgx.ErrNoRows) {
				decision = audit.DenyNoGrant
				return nil
			}
			if err != nil {
				return fmt.Errorf("load meeting: %w", err)
			}
			found = true
			detail.FirefliesMeetingID = ffID
			detail.StartedAt = startedAt
			if durationN != nil {
				detail.DurationMinutes = *durationN
			}
			detail.Title = title
			if organizerEm != nil {
				detail.OrganizerEmail = *organizerEm
			}
			if organizerNm != nil {
				detail.OrganizerName = *organizerNm
			}
			detail.FirefliesURL = firefliesURL
			if meetingLinkN != nil {
				detail.MeetingLink = *meetingLinkN
			}
			detail.MeetingType = MeetingType(meetingType)
			detail.LastSeenAt = lastSeenAt
			detail.AvailabilityStatus = Availability(availability)
			detail.UnavailableSince = unavailableSince
			if subjectN != nil {
				detail.SubjectPersonID = *subjectN
				subjectID = *subjectN
			}

			// Participants — same tx, same actor context.
			rows, perr := tx.Query(ctx, `
				SELECT email, COALESCE(display_name, ''), person_id, is_internal, is_organizer
				FROM meeting_participants
				WHERE meeting_record_id = $1
				ORDER BY is_organizer DESC, email ASC`,
				detail.ID,
			)
			if perr != nil {
				return fmt.Errorf("load participants: %w", perr)
			}
			defer rows.Close()
			for rows.Next() {
				var (
					p        MeetingParticipantView
					personN  *uuid.UUID
				)
				if err := rows.Scan(&p.Email, &p.DisplayName, &personN, &p.IsInternal, &p.IsOrganizer); err != nil {
					return fmt.Errorf("scan participant: %w", err)
				}
				if personN != nil {
					p.PersonID = *personN
				}
				detail.Participants = append(detail.Participants, p)
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("iterate participants: %w", err)
			}

			decision = audit.Allow
			return nil
		})
		if err != nil {
			return "", audit.DeciderExtras{}, err
		}
		extras := audit.DeciderExtras{}
		if subjectID != uuid.Nil {
			extras.SubjectID = subjectID
		}
		return decision, extras, nil
	}

	fetch := func(_ context.Context) (audit.Outcome, []byte, error) {
		if !found {
			return audit.Failed, nil, errors.New("meetings: fetcher invoked without detail")
		}
		// Payload is empty: metadata is already in the detail struct
		// (loaded by the decider). The fetch event records that the
		// authorised read was delivered; no body bytes flow.
		return audit.Delivered, nil, nil
	}

	auditReq := audit.ReadRequest{
		ActorID:     actorID,
		PurposeName: "meeting_view",
		RequestID:   requestID,
		RecordType:  "meeting",
		RecordID:    meetingID,
	}
	res, err := audit.ReadRecord(ctx, pool, auditReq, decide, fetch)
	if err != nil && res == nil {
		return nil, err
	}
	out := &ReadResult{Decision: res.Decision, Outcome: res.Outcome}
	if res.Decision.IsAllow() {
		out.Detail = detail
	} else {
		return out, ErrUniformNotFound
	}
	return out, err
}
