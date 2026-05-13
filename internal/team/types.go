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
)
