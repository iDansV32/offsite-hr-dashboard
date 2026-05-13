// Package clientsledger implements the M4.3 Clients · Events ·
// Offers · Ledger surface defined in
// docs/M4.3-clients-events-ledger-design.md.
//
// Commit C scope:
//   * Lead-only create flows: CreateClient, AddContact,
//     CreateEvent, CreateDraftOffer
//   * Lead-only read flows: ListClients, ReadClient, ReadEvent
//
// Commit C does NOT include:
//   * Offer send/accept/withdraw lifecycle (commit D)
//   * Contractor read paths (commit E)
//   * Assignment management (commit E)
//   * Ledger append + invoice helper (commit F)
//
// Every operation enforces:
//   * A1 — the HTTP handlers are flag-gated on M4_CLIENTS_ENABLED
//     (gate lives in internal/api; this package only enforces
//     the data contract).
//   * A4 — drafts are mutable; post-draft offer fields are
//     write-protected by the DB trigger. Commit C never touches
//     the post-draft path, but the constraints are real.
//   * A5 — money is in integer cents; the service computes
//     original_total_cents server-side and asserts the
//     arithmetic before INSERT (defense in depth alongside the
//     DB CHECK constraint).
package clientsledger

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

// PlanType matches the SQL enum plan_type.
type PlanType string

const (
	PlanConcierge     PlanType = "concierge"
	PlanConciergePlus PlanType = "concierge_plus"
)

// IsValid reports whether the plan string maps to an enum value
// the DB will accept. Used by the service-layer input validator
// before any DB round trip so bad input gets a clean 400.
func (p PlanType) IsValid() bool {
	switch p {
	case PlanConcierge, PlanConciergePlus:
		return true
	}
	return false
}

// OfferStatus matches the SQL enum offer_status.
type OfferStatus string

const (
	OfferDraft     OfferStatus = "draft"
	OfferSent      OfferStatus = "sent"
	OfferAccepted  OfferStatus = "accepted"
	OfferDeclined  OfferStatus = "declined"
	OfferWithdrawn OfferStatus = "withdrawn"
)

// EventStatus matches the SQL enum event_status.
type EventStatus string

const (
	EventPlanning  EventStatus = "planning"
	EventConfirmed EventStatus = "confirmed"
	EventDelivered EventStatus = "delivered"
	EventCancelled EventStatus = "cancelled"
)

// ClientOrg is the projection of one row in client_orgs.
type ClientOrg struct {
	ID        uuid.UUID
	Name      string
	CreatedAt time.Time
	CreatedBy uuid.UUID
}

// ClientContact is the projection of one row in client_contacts.
// Email is sometimes omitted from contractor-side projections
// per A10 — that filtering happens at the API/projection layer,
// not here.
type ClientContact struct {
	ID                uuid.UUID
	ClientOrgID       uuid.UUID
	Name              string
	Title             string
	Email             string
	ContractorVisible bool
	IsPrimary         bool
	CreatedAt         time.Time
	CreatedBy         uuid.UUID
}

// Event is the projection of one row in events.
type Event struct {
	ID              uuid.UUID
	ClientOrgID     uuid.UUID
	Name            string
	TimingText      string
	Status          EventStatus
	ActualHeadcount *int
	CreatedAt       time.Time
	CreatedBy       uuid.UUID
}

// Offer is the projection of one row in offers.
//
// CurrencyCode is a 3-letter ISO-4217 code, matching the schema's
// CHAR(3) column.
//
// All money fields are integer cents (A5). The service NEVER
// computes total in floating point; the original_total_cents
// field is set from estimated_headcount * rate_per_person_cents
// server-side and the DB CHECK constraint pins the invariant.
type Offer struct {
	ID                  uuid.UUID
	EventID             uuid.UUID
	ClientContactID     uuid.UUID
	PlanType            PlanType
	EstimatedHeadcount  int
	RatePerPersonCents  int
	CurrencyCode        string
	OriginalTotalCents  int
	Notes               string
	Status              OfferStatus
	SentAt              *time.Time
	AcceptedAt          *time.Time
	AcceptedByName      string
	AcceptedByMethod    string
	DeclinedAt          *time.Time
	WithdrawnAt         *time.Time
	PrepaidAt           *time.Time
	CreatedAt           time.Time
	CreatedBy           uuid.UUID
}

// ClientListItem is the per-row shape for the Clients tab.
// Aggregates the org's name + a snapshot of the latest live offer
// so the list view can render the status pill, the plan pill, and
// the money total without a per-row fetch. Latest = highest
// (status_rank, created_at) — drafts rank below sent/accepted so
// a "draft beside an accepted" client surfaces the accepted one
// as the headline.
type ClientListItem struct {
	Org             ClientOrg
	PrimaryContact  *ClientContact // nil if no contact yet
	EventCount      int
	LatestOffer     *Offer    // nil if no live offer yet
	LatestEventName string    // empty if no events yet
}

// ClientDetail is the read shape for /dashboard/clients/{id}.
// Carries the org + every active contact + every active event
// (plus a per-event latest-offer summary so the detail view can
// list events with their status pills inline).
type ClientDetail struct {
	Org      ClientOrg
	Contacts []ClientContact
	Events   []EventListItem
}

// EventListItem is one row in the client-detail event list.
type EventListItem struct {
	Event       Event
	LatestOffer *Offer
}

// EventDetail is the read shape for /dashboard/clients/{cid}/events/{eid}.
// Carries the event + every offer for it (including drafts) +
// the parent client snapshot so the lead's event-detail page
// can render the breadcrumb without a second fetch.
type EventDetail struct {
	Event   Event
	Client  ClientOrg
	Contact *ClientContact   // primary contact for the parent org
	Offers  []Offer          // ordered by created_at DESC
	// E: active contractor assignments on this event. Empty
	// slice (never nil) when none. Ordered by assigned_at ASC
	// so the first-assigned contractor sits at the top of the
	// lead's UI list. C left this nil; E populates it.
	Assignments []EventAssignment
	// F: append-only ledger of state-change entries (newest first)
	// + the server-computed invoice helper. Both are populated
	// only when the event has a non-draft offer (the helper
	// computation needs the frozen offer snapshot for the
	// rate). Until a sent offer exists, LedgerEntries is empty
	// and InvoiceHelper carries zero totals.
	LedgerEntries []LedgerEntry
	Invoice       InvoiceHelper
}

// EventAssignment is one row from event_assignments joined to
// the contractor's display name. ended_at non-nil represents a
// tombstoned (past) assignment; the lead-side UI typically
// filters to active rows.
type EventAssignment struct {
	EventID        uuid.UUID
	ContractorID   uuid.UUID
	ContractorName string
	AssignedBy     uuid.UUID
	AssignedAt     time.Time
	RoleLabel      string
	EndedAt        *time.Time
}

// ---- input shapes (commit C creates) ----

// CreateClientInput is the lead's "+ New client" form payload.
type CreateClientInput struct {
	ActorID   uuid.UUID
	RequestID uuid.UUID
	Name      string
	// Optional: if Name + PrimaryContact* are all provided, the
	// service creates the contact in the same tx. If only Name
	// is set, the org is created without contacts and the lead
	// adds one later via AddContact.
	PrimaryContactName  string
	PrimaryContactTitle string
	PrimaryContactEmail string
}

// AddContactInput is the "+ New contact" form payload.
type AddContactInput struct {
	ActorID     uuid.UUID
	RequestID   uuid.UUID
	ClientOrgID uuid.UUID
	Name        string
	Title       string
	Email       string
	// A10: forward-compat opt-in. v1 contractor view hides email
	// regardless of this flag; reserved for a future per-contact
	// override surface.
	ContractorVisible bool
	IsPrimary         bool
}

// CreateEventInput is the "+ New event" payload.
type CreateEventInput struct {
	ActorID     uuid.UUID
	RequestID   uuid.UUID
	ClientOrgID uuid.UUID
	Name        string
	TimingText  string
}

// CreateDraftOfferInput is the compose-offer form payload.
// The service computes OriginalTotalCents server-side from
// EstimatedHeadcount × RatePerPersonCents (A5 + A6). The client
// can preview the total in the form but the persisted value is
// the server's computation.
type CreateDraftOfferInput struct {
	ActorID            uuid.UUID
	RequestID          uuid.UUID
	EventID            uuid.UUID
	ClientContactID    uuid.UUID
	PlanType           PlanType
	EstimatedHeadcount int
	RatePerPersonCents int
	CurrencyCode       string // optional; defaults to "USD"
	Notes              string
}

// ---- M4.3 commit E — assignment + contractor read shapes ----

// AssignContractorInput is the lead's "Assign contractor" form
// payload. Lead can assign only a contractor they currently lead
// (relationships.ended_at IS NULL); the service enforces that
// stewardship gate explicitly before the INSERT, because RLS
// alone does not check the leadership boundary — that lives in
// the relationships table, not in events.
type AssignContractorInput struct {
	ActorID      uuid.UUID
	RequestID    uuid.UUID
	EventID      uuid.UUID
	ContractorID uuid.UUID
	RoleLabel    string // optional free-form
}

// ContractorEventListItem is one row in the contractor's
// Clients tab list. Carries the minimum surface for the list
// view: event identity + org name + the live commercial-active
// offer's plan + original total. No audit row is emitted for
// the list (A8 + §10.3 — bulk read).
type ContractorEventListItem struct {
	Event       Event
	OrgName     string
	LatestOffer *Offer // nil if no sent/accepted offer (RLS would have hidden the event entirely in that case)
}

// ContractorEventDetail is the read shape for
// /api/me/client-events/{eventId}. Per A2:
//   - plan type
//   - original estimated headcount
//   - rate per person
//   - original total
//   - current projected total
//   - signed delta
//   - immutable ledger (empty list in E; F populates)
//
// Per A10 v1: Contact email + future phone NOT exposed to
// contractors. ProjectedTotalCents == OriginalTotalCents until F
// adds ledger deltas; SignedDeltaCents is always zero in E.
type ContractorEventDetail struct {
	Event                 Event
	OrgName               string
	Contact               *ContractorContactView // nil if no primary contact; never carries email in v1
	Offer                 Offer                  // the live offer (status IN sent/accepted); RLS guarantees no draft leaks
	Invoice               InvoiceHelper          // server-computed totals + delta (A6)
	LedgerEntries         []LedgerEntry          // F: chronological (newest first); empty when no rows
}

// ContractorContactView is the contractor-projected slice of a
// client_contacts row. Email + phone are deliberately omitted —
// the type itself encodes A10 v1 invariant. (Forward-compat: F
// or later may add a single field surfaced only when
// contractor_visible=true on the source row.)
type ContractorContactView struct {
	ID    uuid.UUID
	Name  string
	Title string
	// NO Email field, by design. The struct's shape is the privacy contract.
}

// LedgerField mirrors the ledger_field Postgres enum from
// migration 026. The enum-bound set of fields is a deliberate
// constraint: ledger entries record state transitions on a
// known, audited surface, not free-form metadata. A future
// amendment can extend the enum; the service refuses any
// value not on this list at validation time.
type LedgerField string

const (
	LedgerFieldEventStatus        LedgerField = "event_status"
	LedgerFieldEventTimingText    LedgerField = "event_timing_text"
	LedgerFieldEventName          LedgerField = "event_name"
	LedgerFieldEstimatedHeadcount LedgerField = "estimated_headcount"
	LedgerFieldActualHeadcount    LedgerField = "actual_headcount"
	LedgerFieldPlanType           LedgerField = "plan_type"
	LedgerFieldRatePerPersonCents LedgerField = "rate_per_person_cents"
	LedgerFieldClientContact      LedgerField = "client_contact"
	LedgerFieldNotes              LedgerField = "notes"
	LedgerFieldAssignment         LedgerField = "assignment"
)

// IsValidLedgerField is the canonical service-layer guard for
// the enum. Returns true iff the supplied value matches one of
// the migration 026 ledger_field values. Used by validators on
// the lead-side append path.
func (f LedgerField) IsValid() bool {
	switch f {
	case LedgerFieldEventStatus, LedgerFieldEventTimingText, LedgerFieldEventName,
		LedgerFieldEstimatedHeadcount, LedgerFieldActualHeadcount,
		LedgerFieldPlanType, LedgerFieldRatePerPersonCents,
		LedgerFieldClientContact, LedgerFieldNotes, LedgerFieldAssignment:
		return true
	}
	return false
}

// LedgerEntry is the projected shape of an event_ledger row.
// Append-only at the DB layer (A7); the service never UPDATEs
// or DELETEs entries. Old/new values are TEXT; the service
// interpreter is responsible for parsing (e.g. integer cents
// from a numeric field).
type LedgerEntry struct {
	ID         uuid.UUID
	EventID    uuid.UUID
	Field      LedgerField
	OldValue   string // empty when the entry was a first-set with no predecessor
	NewValue   string
	Reason     string
	CreatedAt  time.Time
	AuthorID   uuid.UUID
	AuthorName string
}

// InvoiceHelper is the server-computed commercial summary that
// appears on both the lead's and contractor's event-detail
// surfaces. The four fields are derived from the frozen offer
// snapshot plus the latest applicable ledger entries; the
// client never recomputes the persisted projected total (A6).
//
// Computation rules (F binding):
//   - OriginalTotalCents = offer.OriginalTotalCents (frozen
//     snapshot; A4 guarantees immutability after the offer
//     leaves draft).
//   - CurrentHeadcountValue = the integer value of the most
//     recent ledger entry with field='estimated_headcount' if
//     one exists; otherwise offer.EstimatedHeadcount.
//   - CurrentHeadcountSource = "ledger" when the ledger
//     supplies the value, "offer_estimate" otherwise. Surfaces
//     to the UI so the user can see whether the number reflects
//     a recorded change or the original estimate.
//   - CurrentProjectedTotalCents = CurrentHeadcountValue ×
//     offer.RatePerPersonCents (the rate is part of the frozen
//     snapshot and never changes post-send; A4).
//   - SignedDeltaCents = CurrentProjectedTotalCents −
//     OriginalTotalCents. Positive when scope grew, negative
//     when it shrank, zero at baseline.
//
// All math is in integer cents (A5). No float, ever.
type InvoiceHelper struct {
	OriginalTotalCents         int
	CurrentProjectedTotalCents int
	SignedDeltaCents           int
	CurrentHeadcountValue      int
	CurrentHeadcountSource     string // "ledger" or "offer_estimate"
}

// ---- sentinel errors ----

var (
	// ErrUniformNotFound is returned for every deny class so the
	// API layer's uniform-404 envelope wraps it identically.
	// Mirrors meetings.ErrUniformNotFound.
	ErrUniformNotFound = errors.New("clientsledger: uniform not found")

	// ErrInvalidInput is returned when the input shape fails
	// service-layer validation BEFORE any DB round trip. The
	// handler maps it to 400.
	ErrInvalidInput = errors.New("clientsledger: invalid input")

	// ErrMoneyMath is returned when the original-total computation
	// would overflow INT, or when an explicit total is supplied
	// that disagrees with hc × rate. Should never reach the DB
	// CHECK; defense in depth.
	ErrMoneyMath = errors.New("clientsledger: money math invariant violated")

	// ErrOfferStateInvalid is returned when a state transition is
	// requested against an offer whose current status forbids it
	// — e.g. sending an already-sent offer, or attempting to
	// mutate a snapshot field after the offer has left draft (A4).
	//
	// The HTTP layer maps this to 409 with the design-bound code
	// `OFFER_FROZEN`. It is a "request was understood and refused
	// for state reasons" error, distinct from ErrUniformNotFound
	// (which conflates "doesn't exist" and "you can't see it").
	ErrOfferStateInvalid = errors.New("clientsledger: offer state invalid for requested transition")
)
