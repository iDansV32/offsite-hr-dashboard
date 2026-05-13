// Package team is the M4.1 team/pod surface. Slice C ships the
// read-only roster page only — no kudos, no pulse, no writes.
// Pulse and kudos are exposed in the API response as honest
// stub shapes (`status: "coming_soon"`); the data sections are
// intentionally empty pending slices D + E.
//
// The team is derived from `relationships` (§8 binding, A1):
// there is no `teams` table in v1. The wire-level `teamId` is
// the lead's `person_id`. Members = the lead row plus the rows
// in `relationships` where the lead is the team's lead and
// `ended_at IS NULL`.
//
// Resolver behaviour:
//
//   - Lead actor: the team is the lead's own team (`teamId =
//     actor.id`), with members = actor + actor's active
//     contractors.
//   - Contractor actor: the team is the contractor's current
//     active lead's team (`teamId = lead.id`), with members =
//     lead + active sibling contractors. Contractor with no
//     active lead returns a `NoActiveTeam` shape (§4.2), not
//     an error.
//
// Explicit-team reads (`GET /api/teams/{teamId}`) require the
// supplied teamId to match the actor's own resolved team;
// every mismatch — including past-team / random / cross-team —
// collapses to a uniform "not found" envelope. The audit row
// pair is one `team_view` allow+delivery per successful fetch;
// denied explicit reads emit a single auth deny row with no
// delivery.
//
// Profile data for roster cards is loaded under the same
// `team_view` purpose. Migration 032 broadened the
// person_profiles SELECT policies to accept `team_view` for
// self / lead-of / teammate visibility; the team service does
// not call audit.ReadRecord for the per-member profile rows
// (A3: the team-detail audit pair covers the whole payload).
package team

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

// Pod is the full slice-C wire shape for one team page.
// "Pod" instead of "Team" so the Go type name does not collide
// with the conceptual word "team" used in copy and route paths.
//
// The TeamID is the lead's person_id in v1 per A1; future
// callers should treat it as opaque.
type Pod struct {
	TeamID       uuid.UUID
	TeamName     string
	Lead         Member
	Members      []Member // includes the lead, alphabetised by display name, lead pinned first
	NoActiveTeam bool     // true when the contractor has no current lead; Members has only the actor + no Lead
	MemberCount  int      // len(Members); echoed so tests + UI don't recompute
}

// Member is the per-roster-card projection. Phone is
// deliberately omitted — slice C never serialises it,
// regardless of M4.2's phone_visible_to_lead bit. Email is
// omitted by the M4.2 wire shape itself.
type Member struct {
	PersonID        uuid.UUID
	DisplayName     string
	PositionTitle   string
	CurrentLocation string
	Hometown        string
	HireDate        *time.Time
	TenureDays      *int       // nil when HireDate is nil
	ProfilePhotoURL string     // empty when subject hasn't set one — UI paints the generated-avatar fallback
	IsLead          bool
}

// PodInput is the explicit-team query input. ActorID + RequestID
// are required; TeamID is non-Nil for `GET /api/teams/{teamId}`,
// uuid.Nil for the self-scoped `GET /api/team`.
type PodInput struct {
	ActorID   uuid.UUID
	RequestID uuid.UUID
	TeamID    uuid.UUID // uuid.Nil means "resolve actor's own team"
}

// ---- slice D — kudos types ----

// KudosPost is the per-row wire shape for a kudos thread row.
// Tombstoned rows: Body is empty, RedactedAt + RedactedBy +
// RedactedReason are populated. Author / mention display
// names are joined-in at read time from people.display_name
// (NOT person_profiles.display_name — kudos render the
// auth-identity name, which is stable across profile edits
// and survives a contractor leaving the team).
type KudosPost struct {
	ID                   uuid.UUID
	TeamID               uuid.UUID
	AuthorID             uuid.UUID
	AuthorDisplayName    string
	AuthorPhotoURL       string
	Body                 string // empty on tombstones; the API/UI fills the "[removed by ...]" stub
	MentionedPersonID    uuid.UUID // uuid.Nil when no mention
	MentionedDisplayName string    // empty when no mention
	CreatedAt            time.Time
	EditedAt             *time.Time // A2: always nil in v1
	RedactedAt           *time.Time
	RedactedBy           uuid.UUID
	RedactedReason       string

	// Capabilities the actor has against this specific post.
	// The UI uses these to decide whether to surface the
	// "Remove" affordance; the server is the source of truth.
	CanTombstone bool
}

// CreateKudosInput is the POST payload.
type CreateKudosInput struct {
	ActorID           uuid.UUID
	RequestID         uuid.UUID
	TeamID            uuid.UUID
	Body              string
	MentionedPersonID uuid.UUID // uuid.Nil when no mention
}

// TombstoneKudosInput is the DELETE payload.
//
// Reason is optional from the API caller; the service applies
// a default when blank:
//   - actor is the post author → "author_deleted"
//   - actor is the team lead   → "lead_moderated"
//
// The reason string is stored verbatim if supplied; the
// defaults are the §6.5 design contract.
type TombstoneKudosInput struct {
	ActorID   uuid.UUID
	RequestID uuid.UUID
	TeamID    uuid.UUID
	PostID    uuid.UUID
	Reason    string // optional
}

// PagedKudos is the paginated GET response. v1 supports
// cursor pagination by created_at; the cursor is opaque to
// callers (a base64-encoded TIMESTAMPTZ + tiebreaker uuid).
type PagedKudos struct {
	Posts      []KudosPost
	NextCursor string // empty when no more pages
	HasMore    bool
}

// kudos defaults
const (
	kudosBodyMax = 1200
)

// ReasonAuthorDeleted is the default redacted_reason when the
// post's author tombstones their own row. ReasonLeadModerated
// is the default when the team lead tombstones any row in
// their team. The DELETE handler stores the caller's reason
// verbatim if supplied; the defaults take over only when the
// caller leaves reason blank.
const (
	ReasonAuthorDeleted = "author_deleted"
	ReasonLeadModerated = "lead_moderated"
)

// ---- sentinel errors ----

var (
	// ErrUniformNotFound is returned for every deny class so the
	// API layer's uniform-404 envelope wraps it identically.
	// Mirrors profiles.ErrUniformNotFound and
	// clientsledger.ErrUniformNotFound.
	ErrUniformNotFound = errors.New("team: uniform not found")

	// ErrInvalidInput is returned when the input shape fails
	// service-layer validation BEFORE any DB round trip.
	ErrInvalidInput = errors.New("team: invalid input")

	// ErrForbidden is returned by tombstone when the actor is
	// a member of the team but is neither the post's author
	// nor the lead — the team is visible to them, but the
	// moderation gate refuses. Returns 403 at the API layer,
	// per §7's "Tombstone another's kudos in own team → deny
	// 403" row. Cross-team attempts use ErrUniformNotFound
	// (404) instead so we don't leak whether the post exists.
	ErrForbidden = errors.New("team: forbidden")
)
