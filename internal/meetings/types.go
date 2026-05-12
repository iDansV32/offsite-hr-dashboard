// Package meetings implements the M3.1a Fireflies metadata ingest and
// the audited read path for meeting records.
//
// Scope (M3.1a only):
//   - Metadata-only ingest. No AI-derived content (summaries, action
//     items, sentiment) and no transcript body. The M3.0 design doc
//     (v1.1) splits the Fireflies surface into metadata vs AI-content
//     gates; this package implements the metadata side.
//   - Idempotent upserts keyed by the Fireflies transcript id.
//   - Audited reads of meeting records — list (no per-row audit) and
//     detail (audited via audit.ReadRecord).
//
// The sync service is driven by a small FirefliesClient interface so
// tests can substitute a fake without an HTTP layer.
package meetings

import (
	"time"

	"github.com/google/uuid"
)

// MeetingType is our local classification of a Fireflies meeting.
// Run at ingest time and recomputed on every sync (so reclassification
// follows participant changes). Maps to the meeting_type enum.
type MeetingType string

const (
	MeetingTypeOneOnOne   MeetingType = "one_on_one"
	MeetingTypeInternal   MeetingType = "internal"
	MeetingTypeClientCall MeetingType = "client_call"
	MeetingTypeUnknown    MeetingType = "unknown"
)

// MappingStatus tracks whether the meeting's subject was resolved
// to exactly one contractor. Maps to the meeting_mapping_status enum.
type MappingStatus string

const (
	MappingMatched   MappingStatus = "matched"
	MappingAmbiguous MappingStatus = "ambiguous"
	MappingUnmatched MappingStatus = "unmatched"
)

// Availability tracks whether the meeting is still reachable in
// Fireflies. Maps to the meeting_availability enum.
type Availability string

const (
	AvailabilityAvailable   Availability = "available"
	AvailabilityUnavailable Availability = "unavailable"
)

// FirefliesTranscript is the slice of the Fireflies GraphQL Transcript
// type the sync consumes. Field names mirror the Fireflies schema (see
// design v1.1 §"Fields ingested — M3.1a"). Anything we don't ingest is
// deliberately absent so a future regression can't silently start
// pulling AI content through this struct.
type FirefliesTranscript struct {
	ID             string                 // transcript.id
	Title          string                 // transcript.title
	DateString     string                 // transcript.dateString (ISO 8601)
	Duration       float64                // transcript.duration (minutes; may be fractional)
	OrganizerEmail string                 // transcript.organizer_email
	TranscriptURL  string                 // transcript.transcript_url (Fireflies dashboard)
	MeetingLink    string                 // transcript.meeting_link (Zoom/Meet/etc.; optional)
	IsLive         bool                   // transcript.is_live (skip when true)
	Attendees      []FirefliesAttendee    // transcript.meeting_attendees[]
}

// FirefliesAttendee is the meeting_attendees[] element shape we need.
// Phone and location are documented Fireflies fields but unused by
// M3.1a — included here as zero values for forward-compat.
type FirefliesAttendee struct {
	Email       string
	DisplayName string
}

// FirefliesSentence is one element of Fireflies' transcript.sentences[]
// projection. Stage 3 surface — fetched live on demand, displayed in
// process memory, never persisted to our DB (constraint 10 binding,
// M3.4.1 §3).
//
// SpeakerName is the verbatim label Fireflies attaches to the sentence
// (e.g. "John Doe", "Speaker 1"). We do NOT map it to our people.id —
// M3.4.1 §12 out-of-scope binding: speaker → person mapping would
// re-introduce a fuzzy join the M3.4 v1.1 hard constraint forbids.
// The mapping (which person is which Fireflies speaker) flows
// implicitly through the verified-email participant list, never
// through string-matching the speaker label.
type FirefliesSentence struct {
	Index        int     // 0-based position in the transcript
	Text         string  // sentence body, verbatim from Fireflies
	SpeakerName  string  // verbatim label; NOT joined to people.id
	StartTimeSec float64 // seconds from meeting start
}

// FirefliesSummary is the M3.4.1 Stage 2 projection of Fireflies'
// transcript.summary{} fields. Fetched live on demand; displayed
// in process memory; never persisted to our DB (constraint 10
// binding, M3.4.1 §3 — same as the transcript surface).
//
// We project only Fireflies-native fields that document what the
// meeting was about. Sentiment, emotion-tagging, engagement
// scores, talk-time ratios, and any scoring/ranking surface are
// DELIBERATELY EXCLUDED — banned by M3.4.1 §5d.ii product-copy
// rules + Rule Zero (the dashboard is not a scoring product).
// The exclusion is a posture, not an oversight: even if Fireflies
// generates those signals, we do not surface them.
//
// Field shapes match Fireflies' wire format:
//   - Overview: paragraph string (may be empty for short meetings).
//   - ShortSummary: a 1-2 sentence headline; can be absent for some
//     meeting types.
//   - ActionItems: Fireflies returns this as a single string with
//     newline-separated bullets ("• do X\n• follow up on Y\n").
//     We keep the wire shape — splitting client-side preserves
//     the bullet structure even when bullets are not real list
//     items.
//   - TopicsDiscussed: array of short topic strings.
//   - Outline: longer hierarchical text with section markers.
//
// "Generated by Fireflies — review before reuse." is the
// provenance label the lead UI renders on every panel item;
// the lead's coaching note remains human-authored even when
// staged from a Fireflies summary, per M3.4.1 §7e.
type FirefliesSummary struct {
	Overview        string
	ShortSummary    string
	ActionItems     string
	TopicsDiscussed []string
	Outline         string
}

// ClassifiedMeeting is the result of running the classification +
// mapping heuristics against a Fireflies transcript. The sync upserts
// rows shaped from this struct.
type ClassifiedMeeting struct {
	FirefliesMeetingID string
	StartedAt          time.Time
	DurationMinutes    int
	Title              string
	OrganizerEmail     string
	OrganizerName      string
	FirefliesURL       string
	MeetingLink        string
	MeetingType        MeetingType
	MappingStatus      MappingStatus
	SubjectPersonID    uuid.UUID // uuid.Nil when not matched

	Participants []ClassifiedParticipant
}

// ClassifiedParticipant carries the per-attendee state after
// matching against the people table.
type ClassifiedParticipant struct {
	Email       string
	DisplayName string
	PersonID    uuid.UUID // uuid.Nil when not internal
	IsInternal  bool
	IsOrganizer bool
}

// MeetingListItem is the metadata view returned by the list endpoint.
// Participants are summarised as a count; the detail surface returns
// the full list. No AI-derived fields ever appear here.
//
// M3.6: AvailabilityStatus is surfaced so the lead UI can render the
// "Unavailable" badge on cards without a second fetch. UnavailableSince
// is detail-page only (see MeetingDetail) — the list doesn't need the
// timestamp for the badge.
type MeetingListItem struct {
	ID                  uuid.UUID
	StartedAt           time.Time
	DurationMinutes     int
	Title               string
	OrganizerEmail      string
	OrganizerName       string
	MeetingType         MeetingType
	ParticipantCount    int
	FirefliesURL        string
	AvailabilityStatus  Availability
}

// MeetingDetail is the metadata returned by the audited detail
// endpoint. Includes the full participant list.
//
// M3.4.1 Stage 1: LastSeenAt is surfaced so the meeting detail
// page can render a per-meeting sync-freshness badge using the
// same M3.5 fresh/stale thresholds. The field is server-side
// only on the detail endpoint; the M3.1a list endpoint
// (handleListMeetings) does NOT surface it — the global
// indicator there comes from /api/meetings/sync-status.
type MeetingDetail struct {
	ID                 uuid.UUID
	FirefliesMeetingID string
	StartedAt          time.Time
	DurationMinutes    int
	Title              string
	OrganizerEmail     string
	OrganizerName      string
	FirefliesURL       string
	MeetingLink        string
	MeetingType        MeetingType
	SubjectPersonID    uuid.UUID
	LastSeenAt         time.Time
	// M3.6 mirror-on-deletion fields. AvailabilityStatus is the
	// current state ("available" or "unavailable"). UnavailableSince
	// is non-nil iff AvailabilityStatus == "unavailable" (DB CHECK
	// constraint pairs them). The detail page's banner reads both.
	AvailabilityStatus Availability
	UnavailableSince   *time.Time
	Participants       []MeetingParticipantView
}

// MeetingParticipantView is the read-side participant shape. PersonID
// is exposed as a string so the UI can render "internal" badges or
// link to the contractor profile when matched.
type MeetingParticipantView struct {
	Email       string
	DisplayName string
	PersonID    uuid.UUID
	IsInternal  bool
	IsOrganizer bool
}
