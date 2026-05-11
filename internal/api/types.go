package api

import "time"

// meResponse is returned by GET /api/me. Echo of identity that the UI
// uses to render the session ribbon. Deliberately excludes actor ID
// (the ID lives in the dev-auth header the client already supplied;
// surfacing it back is needless).
type meResponse struct {
	DisplayName string `json:"displayName"`
	Role        string `json:"role"`
	// Email is empty for dev-auth sessions (those have no underlying
	// person_identity row). The session ribbon shows it when present.
	Email string `json:"email,omitempty"`
	// DevAuth is true when the actor was resolved from the
	// X-Dev-Actor-Id header. The lead UI uses this to render a small
	// "DEV AUTH" badge so it's never ambiguous which path is in play.
	DevAuth bool `json:"devAuth"`
	// CSRFToken is the per-session synchronizer token the front-end
	// must attach as X-CSRF-Token on POST/PUT/PATCH/DELETE. Empty for
	// dev-auth sessions (CSRF middleware skips them — see middleware
	// docs for rationale).
	CSRFToken string `json:"csrfToken,omitempty"`
}

// contractorSummary represents one contractor in the sidebar list.
type contractorSummary struct {
	ID                string  `json:"id"`
	DisplayName       string  `json:"displayName"`
	RelationshipSince string  `json:"relationshipSince"`
	RelationshipEnded *string `json:"relationshipEnded,omitempty"`
}

type contractorsResponse struct {
	Active []contractorSummary `json:"active"`
	Past   []contractorSummary `json:"past"`
}

// timelineNote is one note in the timeline render. Body is empty for
// redacted notes; the client renders the tombstone state from the
// Redacted flag plus RedactedAt / RedactedByName / RedactedReasonCategory
// when present (populated when the redaction resolved a request that
// supplied a reason category).
type timelineNote struct {
	ID         string  `json:"id"`
	Kind       string  `json:"kind"`
	AuthorName string  `json:"authorName"`
	CreatedAt  string  `json:"createdAt"`
	Body       string  `json:"body,omitempty"`
	Redacted   bool    `json:"redacted"`
	CorrectsID *string `json:"correctsId,omitempty"`

	// Redaction metadata, populated when Redacted is true. Date,
	// reviewer name, and high-level category — never the encrypted
	// justification text.
	RedactedAt             string `json:"redactedAt,omitempty"`
	RedactedByName         string `json:"redactedByName,omitempty"`
	RedactedReasonCategory string `json:"redactedReasonCategory,omitempty"`

	// Pending redaction request metadata, when one exists. Never
	// includes decrypted justification — only the canonical category.
	PendingRedaction *pendingRedactionInfo `json:"pendingRedaction,omitempty"`
}

type pendingRedactionInfo struct {
	ReasonCategory  string `json:"reasonCategory"`
	RequestedAt     string `json:"requestedAt"`
	RequestedByName string `json:"requestedByName"`
}

type timelineResponse struct {
	Contractor contractorSummary `json:"contractor"`
	Notes      []timelineNote    `json:"notes"`
	// CanWrite is false when the contractor's manual_coaching_note
	// consent is inactive OR the lead's relationship to them has
	// ended. The UI uses this to render a paused-composer state with
	// neutral copy. The reason isn't surfaced (consent vs ended
	// relationship is a policy detail the lead doesn't need on the
	// composer surface).
	CanWrite bool `json:"canWrite"`
}

// createNoteRequest is the JSON body for POST /api/coaching-notes.
// Crucially: no actor_id, no request_id, no purpose, no encryption key.
// The server supplies all of those.
type createNoteRequest struct {
	SubjectID  string `json:"subjectId"`
	Body       string `json:"body"`
	Kind       string `json:"kind"`
	CorrectsID string `json:"correctsId,omitempty"`
}

type createNoteResponse struct {
	ID         string `json:"id"`
	CreatedAt  string `json:"createdAt"`
	Kind       string `json:"kind"`
	AuthorName string `json:"authorName"`
}

// requestRedactionRequest is the JSON body for
// POST /api/coaching-notes/{id}/redaction-requests.
type requestRedactionRequest struct {
	ReasonCategory string `json:"reasonCategory"`
	Justification  string `json:"justification,omitempty"`
}

type requestRedactionResponse struct {
	ID             string `json:"id"`
	ReasonCategory string `json:"reasonCategory"`
	RequestedAt    string `json:"requestedAt"`
}

// formatTime renders a TIMESTAMPTZ as RFC3339 for client consumption.
// Centralised so every endpoint uses the same wire format.
func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}
