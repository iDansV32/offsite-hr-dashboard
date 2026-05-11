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

	// Sources attached to this note, metadata only. Body and URL
	// surface through /api/sources/{id} and /api/sources/{id}/open
	// respectively — both audited.
	Sources []sourceListItem `json:"sources,omitempty"`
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

// ---- Redaction review queue (M2.1) ----

// redactionQueueItem is one entry in the policy-owner queue list. The
// list version does NOT include the note body or the justification —
// the detail endpoint is the audited path to either.
type redactionQueueItem struct {
	ID             string `json:"id"`
	NoteID         string `json:"noteId"`
	NoteCreatedAt  string `json:"noteCreatedAt"`
	NoteKind       string `json:"noteKind"`
	AuthorName     string `json:"authorName"`
	SubjectName    string `json:"subjectName"`
	RequesterName  string `json:"requesterName"`
	RequestedAt    string `json:"requestedAt"`
	ReasonCategory string `json:"reasonCategory"`
}

type redactionQueueResponse struct {
	Pending []redactionQueueItem `json:"pending"`
}

// resolvedQueueItem is one entry in the policy-owner history view.
// Read-only — the UI doesn't expose actions for resolved items.
// Like the pending shape, body, justification, and decrypted
// resolution notes never appear here. resolutionCategory is what
// the policy_owner picked when they resolved the request;
// reasonCategory is what the lead supplied when submitting it.
type resolvedQueueItem struct {
	ID                 string `json:"id"`
	SubjectName        string `json:"subjectName"`
	AuthorName         string `json:"authorName"`
	RequesterName      string `json:"requesterName"`
	RequestedAt        string `json:"requestedAt"`
	ReasonCategory     string `json:"reasonCategory"`
	ResolverName       string `json:"resolverName"`
	ResolvedAt         string `json:"resolvedAt"`
	Outcome            string `json:"outcome"` // "redacted" or "rejected"
	ResolutionCategory string `json:"resolutionCategory"`
}

type resolvedQueueResponse struct {
	Resolved []resolvedQueueItem `json:"resolved"`
}

// ---- Sources (M2.3) ----

type attachSourceRequest struct {
	Kind  string `json:"kind"`
	Label string `json:"label,omitempty"`
	URL   string `json:"url,omitempty"`
	Body  string `json:"body,omitempty"`
}

type attachSourceResponse struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

// sourceListItem is the metadata-only shape included on each
// timeline note. body and url NEVER appear here — clients use
// GET /api/sources/{id} or /open to reach content, both of which
// are audited.
type sourceListItem struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Label      string `json:"label,omitempty"`
	AuthorName string `json:"authorName,omitempty"`
	CreatedAt  string `json:"createdAt"`
	Redacted   bool   `json:"redacted"`
}

// redactSourceRequest is the optional body for
// POST /api/sources/{id}/redact. reason lands on the audit detail
// + the source's redacted_reason column. UI may leave it blank.
type redactSourceRequest struct {
	Reason string `json:"reason,omitempty"`
}

type redactSourceResponse struct {
	Outcome string `json:"outcome"` // "redacted"
}

// sourceDetailResponse is what GET /api/sources/{id} returns. body
// is populated only for excerpt/observation when not redacted;
// url is NEVER populated on this endpoint (the /open route is the
// only audited path to a link's URL).
type sourceDetailResponse struct {
	ID             string `json:"id"`
	Kind           string `json:"kind"`
	Label          string `json:"label,omitempty"`
	AuthorName     string `json:"authorName,omitempty"`
	CreatedAt      string `json:"createdAt"`
	Body           string `json:"body,omitempty"`
	Redacted       bool   `json:"redacted"`
	RedactedAt     string `json:"redactedAt,omitempty"`
	RedactedByName string `json:"redactedByName,omitempty"`
	RedactedReason string `json:"redactedReason,omitempty"`
}

// redactionQueueDetailResponse adds the decrypted body and (optional)
// decrypted justification on top of the list-level metadata. Only
// served to policy_owner actors via the audited detail endpoint.
//
// Sources is the metadata-only list of evidence attached to the
// parent note. Same body-blind contract as the timeline list: the
// policy_owner sees chips and can click into each via the audited
// /api/sources/{id} path. Lets them spot a source that needs an
// independent redaction without making sources discoverable via
// any non-audited path.
type redactionQueueDetailResponse struct {
	Item          redactionQueueItem `json:"item"`
	Body          string             `json:"body"`
	Justification string             `json:"justification,omitempty"`
	Sources       []sourceListItem   `json:"sources,omitempty"`
}

// approveOrRejectRequest is the JSON body for both /approve and
// /reject. resolutionCategory is required (one of the
// resolution_category enum values); notes is optional and is
// encrypted at rest if present.
type approveOrRejectRequest struct {
	ResolutionCategory string `json:"resolutionCategory"`
	Notes              string `json:"notes,omitempty"`
}

// approveOrRejectResponse confirms the outcome. The UI uses this to
// refresh the queue (the resolved item should disappear).
type approveOrRejectResponse struct {
	Outcome string `json:"outcome"` // "approved" or "rejected"
}
