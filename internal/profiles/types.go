// Package profiles is the M4.2 subject-authored profile
// surface. It owns the storage projection + service-layer
// validation + audited read for `person_profiles` rows
// (migration 029).
//
// Three public entry points:
//
//   - ReadMyProfile           — actor reads their own row;
//                               returns an empty shape if no
//                               row exists yet. Never creates
//                               a row from a read.
//
//   - UpdateMyProfile         — actor upserts their own row.
//                               Trigger writes history on
//                               every INSERT or UPDATE.
//
//   - ReadPersonProfile       — actor reads someone's row.
//                               Self-read returns the full
//                               shape (phone included). Lead
//                               read returns the lead-projected
//                               shape (phone omitted unless
//                               `phone_visible_to_lead=true`),
//                               wrapped in audit.ReadRecord per
//                               the A5 / A8 design bindings.
//
// Privacy bindings honoured here:
//
//   - A3 photo URL: empty / NULL is the default and MUST NOT
//     block save. Service-layer host allowlist for non-empty
//     URLs. DB CHECK is the HTTPS-shape floor; the allowlist
//     is service-level so adding a host doesn't need a
//     migration.
//
//   - A4 phone: the `Profile` struct carries a Phone field
//     for the wire shape. The projection helper
//     LeadProjection() returns a copy with Phone zeroed
//     unless `phone_visible_to_lead=true`.
//
//   - A5 audit: ReadPersonProfileAudited wraps the read in
//     audit.ReadRecord under purpose=`bio_view`,
//     record_type=`person_profile`. Self-reads via
//     ReadPersonProfile skip the audit boundary entirely (no
//     row emitted) per the v1 binding.
//
//   - A10 in spirit: lead's projection drops phone. This
//     package owns the projection, not the API layer, so
//     callers can't accidentally serialise an unprojected
//     struct to a lead's wire shape.
package profiles

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

// Profile is the in-memory shape of a person_profiles row,
// plus the joined display fields the API surfaces are likely
// to need (display name + role + optional lead-name for the
// contractor case). Phone is always populated when reading
// from the DB; the projection step decides whether to send
// it on the wire.
//
// All "optional" string columns are stored as Go strings
// here, with empty == NULL on the DB side. The Has* accessor
// pattern is intentionally not used — the M4.2 UI distinguishes
// "no value" from "empty string" only on photo URL, and that
// distinction is captured in the photo-URL allowlist's
// EmptyOrAllowed() shape rather than per-field nullability.
type Profile struct {
	// Identity slice — comes from the joined `people` row,
	// not from person_profiles. Surfaces unconditionally for
	// every read.
	PersonID    uuid.UUID
	DisplayName string
	Role        string

	// LeadDisplayName is populated only when this Profile
	// describes a contractor and exactly one currently-active
	// lead row exists in `relationships`. Optional; the UI
	// hides the field when empty.
	LeadDisplayName string

	// Profile body fields. Mirror the A9 column set 1:1. Empty
	// string == DB NULL for the optional text columns; hire_date
	// is a *time.Time so the "no value" case is unambiguous.
	ProfilePhotoURL    string
	Hometown           string
	CurrentLocation    string
	Timezone           string
	PositionTitle      string
	HireDate           *time.Time
	AboutMe            string
	Phone              string
	PhoneVisibleToLead bool

	// TeamName is the lead-editable display name for the team
	// this person leads (M4.1 — added by migration 031). Only
	// meaningful when this profile's owner is a lead; ignored
	// (NULL) on contractor profiles. The M4.1 team-page header
	// reads this and falls back to "{first name}'s Pod" when
	// empty.
	TeamName string

	// Provenance / state.
	HasRow    bool      // false when no person_profiles row exists yet
	CreatedAt time.Time // zero-value when HasRow is false
	UpdatedAt time.Time
	UpdatedBy uuid.UUID

	// Editable is true iff the actor in the request context
	// is the subject of this profile. Computed by the service
	// at read time; the UI uses this to decide whether to
	// render an "Edit profile" affordance.
	Editable bool
}

// LeadProjection returns a copy of the Profile with the lead-
// visible fields only. Phone is dropped unless
// PhoneVisibleToLead is true. PhoneVisibleToLead is itself
// also dropped — the lead has no reason to see "your
// contractor opted out of phone sharing"; it's a private bit.
//
// Editable is forced false (a lead reading someone else's
// profile can never edit).
//
// This is the canonical lead-side projection; callers MUST
// pass a Profile through LeadProjection before serialising
// it to a lead's HTTP response. The API handler is responsible
// for calling this when the read is on behalf of a non-subject.
func (p Profile) LeadProjection() Profile {
	out := p
	if !p.PhoneVisibleToLead {
		out.Phone = ""
	}
	// The boolean itself is private metadata about the
	// contractor's disclosure preference; don't surface it to
	// a non-subject.
	out.PhoneVisibleToLead = false
	out.Editable = false
	return out
}

// UpdateProfileInput is the lead's "PATCH /api/me/profile"
// payload. Every field is a pointer so the service can
// distinguish "field omitted from PATCH" (leave alone) from
// "field set to empty string" (clear). A `nil` *string means
// "do not touch"; a non-nil *string means "set to the
// provided value, which may be ''".
//
// HireDate uses *string to keep the API-layer parse + the
// service-layer "treat empty as clear" semantics aligned with
// the text columns.
type UpdateProfileInput struct {
	ActorID            uuid.UUID
	RequestID          uuid.UUID
	ProfilePhotoURL    *string
	Hometown           *string
	CurrentLocation    *string
	Timezone           *string
	PositionTitle      *string
	HireDate           *string // YYYY-MM-DD or empty to clear
	AboutMe            *string
	Phone              *string
	PhoneVisibleToLead *bool
	// TeamName is lead-editable in v1 (the team-page header
	// surfaces an "Edit team name" link routing here). The
	// service stores whatever the caller supplies — the role
	// gate is product-level, not DB-level. Empty / whitespace
	// clears the column; the DB CHECK pins length <= 80 and
	// the service additionally rejects > 60 chars to match the
	// design body §2.2.1 UI cap.
	TeamName *string
}

// ---- sentinel errors ----

var (
	// ErrUniformNotFound is returned for every deny class so the
	// API layer's uniform-404 envelope wraps it identically.
	// Mirrors clientsledger.ErrUniformNotFound and
	// meetings.ErrUniformNotFound.
	ErrUniformNotFound = errors.New("profiles: uniform not found")

	// ErrInvalidInput is returned when the input shape fails
	// service-layer validation BEFORE any DB round trip.
	// The handler maps it to 400 with code=invalid_input.
	ErrInvalidInput = errors.New("profiles: invalid input")
)
