package meetings

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// internalRow is a per-email lookup result used by Classify.
type internalRow struct {
	PersonID    uuid.UUID
	Role        string
	DisplayName string
}

// Classify runs the v1.1 design's classification + mapping heuristics
// against a Fireflies transcript:
//
//  1. Skip transcripts with IsLive=true (the caller should filter them
//     out before calling; Classify returns an error if asked to handle
//     one to keep the contract explicit).
//  2. Normalise + look up each attendee email in people.email.
//  3. Set MeetingType per the v1.1 rules (one_on_one / internal /
//     client_call / unknown).
//  4. Set MappingStatus + SubjectPersonID:
//     - exactly one matched contractor → matched + that uuid
//     - multiple matched contractors → ambiguous + uuid.Nil
//     - zero matched contractors    → unmatched + uuid.Nil
//  5. Derive OrganizerName from the matching attendee row.
//
// Classify reads from the people table directly. Calls happen via the
// caller-supplied transaction so the same actor context (service
// principal under purpose=fireflies_ingest) covers the lookup and any
// downstream writes.
func Classify(
	ctx context.Context,
	tx pgx.Tx,
	t FirefliesTranscript,
) (ClassifiedMeeting, error) {
	if t.ID == "" {
		return ClassifiedMeeting{}, errors.New("meetings: transcript missing id")
	}
	if t.IsLive {
		return ClassifiedMeeting{}, errors.New("meetings: classify called on a live transcript (caller should skip)")
	}

	startedAt, err := parseStartedAt(t.DateString)
	if err != nil {
		return ClassifiedMeeting{}, fmt.Errorf("transcript %s: %w", t.ID, err)
	}

	// Normalise attendee emails + build a stable participant slice.
	participants := make([]ClassifiedParticipant, 0, len(t.Attendees))
	emails := make([]string, 0, len(t.Attendees))
	seen := make(map[string]struct{}, len(t.Attendees))
	organizerEmailNorm := strings.ToLower(strings.TrimSpace(t.OrganizerEmail))
	for _, a := range t.Attendees {
		em := strings.ToLower(strings.TrimSpace(a.Email))
		if em == "" {
			continue
		}
		if _, dup := seen[em]; dup {
			continue
		}
		seen[em] = struct{}{}
		emails = append(emails, em)
		participants = append(participants, ClassifiedParticipant{
			Email:       em,
			DisplayName: a.DisplayName,
			IsOrganizer: em == organizerEmailNorm,
		})
	}

	internals, err := lookupInternalPeople(ctx, tx, emails)
	if err != nil {
		return ClassifiedMeeting{}, fmt.Errorf("transcript %s lookup: %w", t.ID, err)
	}

	contractorMatches := make([]uuid.UUID, 0)
	internalCount := 0
	for i := range participants {
		row, ok := internals[participants[i].Email]
		if !ok {
			continue
		}
		participants[i].IsInternal = true
		participants[i].PersonID = row.PersonID
		internalCount++
		if row.Role == "contractor" {
			contractorMatches = append(contractorMatches, row.PersonID)
		}
	}

	// Map contractor matches → mapping status + subject.
	var (
		mappingStatus MappingStatus
		subjectID     uuid.UUID
	)
	switch len(contractorMatches) {
	case 0:
		mappingStatus = MappingUnmatched
	case 1:
		mappingStatus = MappingMatched
		subjectID = contractorMatches[0]
	default:
		mappingStatus = MappingAmbiguous
	}

	// Classify meeting type from internal-vs-external participant shape.
	meetingType := classifyMeetingType(participants, internals)

	// Derive organizer display name. If the organizer email matches an
	// internal person, use their people.display_name. Otherwise fall
	// back to the meeting_attendees entry's displayName.
	organizerName := ""
	if organizerEmailNorm != "" {
		if row, ok := internals[organizerEmailNorm]; ok && row.DisplayName != "" {
			organizerName = row.DisplayName
		} else {
			for _, a := range t.Attendees {
				if strings.EqualFold(strings.TrimSpace(a.Email), organizerEmailNorm) {
					organizerName = a.DisplayName
					break
				}
			}
		}
	}

	return ClassifiedMeeting{
		FirefliesMeetingID: t.ID,
		StartedAt:          startedAt,
		DurationMinutes:    int(t.Duration + 0.5),
		Title:              t.Title,
		OrganizerEmail:     organizerEmailNorm,
		OrganizerName:      organizerName,
		FirefliesURL:       t.TranscriptURL,
		MeetingLink:        t.MeetingLink,
		MeetingType:        meetingType,
		MappingStatus:      mappingStatus,
		SubjectPersonID:    subjectID,
		Participants:       participants,
	}, nil
}

// classifyMeetingType applies the v1.1 design rules. Pure function;
// the lookup map is read-only.
func classifyMeetingType(participants []ClassifiedParticipant, internals map[string]internalRow) MeetingType {
	if len(participants) == 0 {
		return MeetingTypeUnknown
	}

	hasExternal := false
	leadCount := 0
	contractorCount := 0
	for _, p := range participants {
		if !p.IsInternal {
			hasExternal = true
			continue
		}
		row := internals[p.Email]
		switch row.Role {
		case "lead":
			leadCount++
		case "contractor":
			contractorCount++
		}
	}

	if hasExternal {
		return MeetingTypeClientCall
	}
	// All participants are internal.
	if len(participants) == 2 && leadCount == 1 && contractorCount == 1 {
		return MeetingTypeOneOnOne
	}
	if len(participants) > 2 {
		return MeetingTypeInternal
	}
	// 2 internal participants but not lead+contractor (e.g., two leads)
	// → internal still, since they're all in the people table.
	if len(participants) == 2 {
		return MeetingTypeInternal
	}
	return MeetingTypeUnknown
}

// lookupInternalPeople resolves the given normalised emails against
// people.email. Returns a map keyed by email (lowercase). Redacted
// people and those with auth_active=false are excluded — they're not
// "internal" for the purposes of meeting mapping. Per design v1.1:
// verified-email-only, no fuzzy matching.
func lookupInternalPeople(
	ctx context.Context,
	tx pgx.Tx,
	emails []string,
) (map[string]internalRow, error) {
	out := make(map[string]internalRow)
	if len(emails) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT id, lower(email), role::text, display_name
		FROM people
		WHERE lower(email) = ANY($1)
		  AND auth_active = true
		  AND redacted_at IS NULL`,
		emails,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id          uuid.UUID
			emailLower  string
			role        string
			displayName string
		)
		if err := rows.Scan(&id, &emailLower, &role, &displayName); err != nil {
			return nil, err
		}
		out[emailLower] = internalRow{
			PersonID:    id,
			Role:        role,
			DisplayName: displayName,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// parseStartedAt accepts a Fireflies dateString in either RFC3339 or
// the documented ISO 8601 forms Fireflies returns. Returns an error
// on an unparseable / empty string so we never insert a zero-value
// timestamp into meeting_records.
func parseStartedAt(dateString string) (time.Time, error) {
	s := strings.TrimSpace(dateString)
	if s == "" {
		return time.Time{}, errors.New("meetings: empty dateString")
	}
	// Try the common formats. RFC3339 covers most.
	for _, layout := range []string{
		time.RFC3339,
		"2006-01-02T15:04:05.000Z",
		"2006-01-02T15:04:05Z",
		"2006-01-02T15:04:05.000-07:00",
		"2006-01-02T15:04:05-07:00",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("meetings: unparseable dateString %q", s)
}

// pool is needed only by the higher-level Classify flow when a caller
// doesn't already have a tx. Provided as a thin wrapper that opens a
// short read-only tx bound to the service-principal context.
func ClassifyWithPool(
	ctx context.Context,
	pool *pgxpool.Pool,
	actorID uuid.UUID,
	requestID uuid.UUID,
	t FirefliesTranscript,
) (ClassifiedMeeting, error) {
	var out ClassifiedMeeting
	err := runTx(ctx, pool, actorID, "fireflies_ingest", requestID, func(tx pgx.Tx) error {
		c, err := Classify(ctx, tx, t)
		if err != nil {
			return err
		}
		out = c
		return nil
	})
	return out, err
}
