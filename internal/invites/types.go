// Package invites implements the M5.1 account invitation service.
//
// Scope (M5.1 slice D):
//   * CreateInvite — admin / invite_manager / lead creates an
//     invite for an @offsite.com email. Pre-creates a `people` row
//     (auth_active=false) + optional `relationships` row + the
//     `account_invites` row in one tx. Mailer.Send fires AFTER the
//     tx commits (A2 binding).
//   * ListInvites — admin / invite_manager / inviter reads
//     pending invites scoped by RLS.
//   * RevokeInvite — inviter (or admin / invite_manager) moves a
//     pending invite to status='revoked'.
//   * EmailRetry — replaces a pending invite with a fresh row
//     (with a new token) and revokes the prior in the SAME tx.
//     Raw tokens are never persisted, so we cannot re-mail the
//     original; a replacement row is the only correct shape.
//   * ResolveTokenAndMarkSeen — token lookup for the
//     `/invite/{token}` public landing. Hash + match + bump
//     seen_at if first view. Every invalid / expired / claimed /
//     revoked input maps to the SAME neutral "invalid invite"
//     state so the surface has no oracle.
//   * ClaimPendingInviteByEmail — the A1 hook for the OAuth
//     callback's third resolution branch. Looks up a pending
//     invite by case-insensitive email; on match, creates the
//     person_identity, flips people.auth_active=true, marks the
//     invite claimed — all in one tx under purpose
//     'account_invite_claim'.
//
// Bindings:
//   * A1 — claim is its own branch (not LinkByEmail), gated on
//     status='pending' AND not expired. The auth_active flip lives
//     INSIDE the claim tx, before session creation.
//   * A2 — invite create COMMITS before Mailer.Send. A send
//     failure leaves the invite + person rows in place and writes
//     a failed email_deliveries row; the inviter retries via
//     EmailRetry.
//   * A3 — pulse-shaped types are untouched; the invite mailer
//     uses email.Mailer directly (no adapter dance — account
//     invites are a fresh code path).
package invites

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

// Role enumerates the valid invitee roles in v1. v1 supports
// `contractor` and `lead` and `admin` (matching design §3.2).
// `policy_owner` and `service` are NOT invitable through this
// surface — adding them is a written amendment.
type Role string

const (
	RoleContractor Role = "contractor"
	RoleLead       Role = "lead"
	RoleAdmin      Role = "admin"
)

// validRole reports whether r is one of the three invitable v1
// roles. The service refuses anything else with ErrInvalidInput.
func validRole(r Role) bool {
	switch r {
	case RoleContractor, RoleLead, RoleAdmin:
		return true
	}
	return false
}

// Status mirrors the account_invite_status enum in migration 034.
type Status string

const (
	StatusPending Status = "pending"
	StatusClaimed Status = "claimed"
	StatusExpired Status = "expired"
	StatusRevoked Status = "revoked"
)

// Invite is the lead/admin-visible shape of an account_invites
// row. Tokens NEVER appear — they live only in the email body and
// in the GET /invite/{token} lookup path's input.
type Invite struct {
	ID                uuid.UUID
	InviteePersonID   uuid.UUID
	InviteeDisplay    string
	InviteeEmail      string
	InviteeRole       Role
	RelationshipID    *uuid.UUID
	InviterID         uuid.UUID
	InviterName       string
	Status            Status
	CreatedAt         time.Time
	ExpiresAt         time.Time
	SeenAt            *time.Time
	ClaimedAt         *time.Time
	RevokedAt         *time.Time
	RevokedReason     string
	InviterMessage    string
	LatestDelivery    *DeliveryStatus // most recent email_deliveries row, if any
}

// DeliveryStatus summarises the latest email send for an invite.
// Surfaces in the lead UI so the "Email failed — Retry?" banner
// can render after an A2 send failure.
type DeliveryStatus struct {
	Status            string    // queued | sent | failed | bounced
	MailerName        string
	ProviderResponse  string
	QueuedAt          time.Time
	SentAt            *time.Time
	FailedAt          *time.Time
}

// CreateInviteInput is the service-layer payload for CreateInvite.
// All required fields are validated before any DB work.
type CreateInviteInput struct {
	ActorID        uuid.UUID
	RequestID      uuid.UUID
	InviteeEmail   string
	InviteeDisplay string
	InviteeRole    Role

	// LeadID is required for contractor invites: it identifies the
	// lead whose team the contractor will join. For lead / admin
	// invites the field is ignored (validated to be uuid.Nil).
	LeadID uuid.UUID

	// InviterMessage is an optional short note rendered in the
	// email body. Cap is 500 chars at the DB layer; the service
	// trims + length-validates ahead of insert.
	InviterMessage string
}

// CreateInviteResult is what CreateInvite returns. PreviewURL is
// populated only for non-production deploys with a preview-capable
// mailer (the inner email.Mailer's AllowsPreviewURL controls this
// upstream; the handler wraps it with the env-level check too).
type CreateInviteResult struct {
	Invite       Invite
	PreviewURL   string         // dev only; empty otherwise
	DeliveryRow  DeliveryStatus // status the mailer reported
	DeliveryID   uuid.UUID      // email_deliveries.id; surfaces to the UI for retry
}

// Sentinel errors.
var (
	// ErrInvalidInput covers shape problems: malformed email,
	// missing display name, wrong role, etc. Surfaces as 400.
	ErrInvalidInput = errors.New("invites: invalid input")

	// ErrUniformNotFound is the catch-all deny class — uniform 404.
	// Used for: actor without permission, invite not visible to
	// actor, no such id. Mirrors the M4.3 / team-page conventions.
	ErrUniformNotFound = errors.New("invites: uniform not found")

	// ErrAlreadyExists is the explicit conflict class. Two
	// subclasses surface via the typed error itself; the handler
	// decides which 409 code to send.
	ErrAlreadyExists = errors.New("invites: already exists")

	// ErrInvitePending — caller's email matches an existing
	// account_invites row in status='pending'. Surfaces 409
	// invite_pending.
	ErrInvitePending = errors.New("invites: pending invite already exists for this email")

	// ErrPersonActive — caller's email matches a `people` row
	// that is already auth_active. Surfaces 409 already_exists.
	ErrPersonActive = errors.New("invites: an active person already exists for this email")
)
