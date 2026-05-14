package api

import "time"

// meResponse is returned by GET /api/me. Echo of identity that the UI
// uses to render the session ribbon. M5.1 slice D adds personId so
// the team page can match "the viewer is the lead of this team" for
// the invite-affordance gate (otherwise the invite button would need
// a separate round-trip).
type meResponse struct {
	PersonID    string `json:"personId"`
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

// ---- Meetings (M3.1a) ----

// meetingListItem is the metadata returned by
// GET /api/contractors/{id}/meetings. AI-derived fields (summary,
// action items, sentiment) are deliberately absent — the v1.1 design
// doc draws the metadata/AI-content line here, and adding any of
// those fields means crossing it. M3.1b lands them on the detail
// surface, not the list.
type meetingListItem struct {
	ID                 string `json:"id"`
	Title              string `json:"title"`
	StartedAt          string `json:"startedAt"`
	DurationMinutes    int    `json:"durationMinutes,omitempty"`
	OrganizerEmail     string `json:"organizerEmail,omitempty"`
	OrganizerName      string `json:"organizerName,omitempty"`
	MeetingType        string `json:"meetingType"`
	ParticipantCount   int    `json:"participantCount"`
	// M3.6 — strictly additive. "available" | "unavailable". The
	// lead UI's card renders an "Unavailable" badge when this is
	// not "available". List endpoint deliberately omits
	// unavailableSince (timestamp lives on the detail surface).
	AvailabilityStatus string `json:"availabilityStatus"`
}

type meetingListResponse struct {
	Meetings []meetingListItem `json:"meetings"`
}

// meetingDetailResponse is what GET /api/meetings/{id} returns to a
// lead with visibility on the meeting. Same metadata-only rule:
// no summary, no action items, no transcript body. Audit row pair
// lands per call via meetings.ReadMeeting.
//
// firefliesUrl is included on this endpoint because the lead UI may
// render the canonical "open in Fireflies" anchor. The link is
// activated via /api/meetings/{id}/open (the audited interstitial)
// rather than navigated to directly, so the URL still flows through
// an audited path before the browser leaves the dashboard.
type meetingDetailResponse struct {
	ID              string                   `json:"id"`
	Title           string                   `json:"title"`
	StartedAt       string                   `json:"startedAt"`
	DurationMinutes int                      `json:"durationMinutes,omitempty"`
	OrganizerEmail  string                   `json:"organizerEmail,omitempty"`
	OrganizerName   string                   `json:"organizerName,omitempty"`
	MeetingType     string                   `json:"meetingType"`
	FirefliesURL    string                   `json:"firefliesUrl"`
	MeetingLink     string                   `json:"meetingLink,omitempty"`
	Participants    []meetingParticipantView `json:"participants"`
	// M3.6 — strictly additive. The detail page reads both
	// fields; UnavailableSince is non-nil iff AvailabilityStatus
	// is "unavailable" (DB CHECK constraint pairs them, so the
	// pair is consistent on read).
	AvailabilityStatus string  `json:"availabilityStatus"`
	UnavailableSince   *string `json:"unavailableSince,omitempty"`
}

type meetingParticipantView struct {
	Email       string `json:"email"`
	DisplayName string `json:"displayName,omitempty"`
	PersonID    string `json:"personId,omitempty"`
	IsInternal  bool   `json:"isInternal"`
	IsOrganizer bool   `json:"isOrganizer"`
}

// ---- Meeting summary (M3.4.1 Stage 2) ----

// meetingSummaryResponse is the JSON shape served by
// GET /api/contractors/{cid}/meetings/{mid}/summary when the
// Fireflies posture is configured and all RLS / scope /
// availability gates pass. The summary comes from a live
// Fireflies fetch and is NEVER persisted — Cache-Control:
// no-store on the response extends that contract to the
// client side.
//
// Fields are Fireflies-native ONLY. The exclusion is binding:
// sentiment, score, risk, ranking, performance, evaluation,
// engagement, talk-time — none of those appear here, under any
// name, regardless of whether Fireflies returns them. Adding
// such a field is a Rule Zero violation; the M3.4.1 §5d.ii
// banned-vocabulary tripwire enforces at the static-file level
// and a dedicated forbidden-key test scans this response shape.
//
// The provenance label "Generated by Fireflies — review before
// reuse." is rendered by the UI on every item; the lead's
// "Use in note" affordance stages text into the composer
// textarea with the locked nudge (M3.4.1 §7e). Saved coaching
// notes are authored by the lead — no AI-authored flag, no
// provenance column on the note record (M3.4.1 scope binding).
type meetingSummaryResponse struct {
	Overview        string   `json:"overview"`
	ShortSummary    string   `json:"shortSummary"`
	ActionItems     string   `json:"actionItems"`
	TopicsDiscussed []string `json:"topicsDiscussed"`
	Outline         string   `json:"outline"`
}

// ---- Meeting transcript (M3.4.1 Stage 3) ----

// meetingTranscriptResponse is the JSON shape served by
// GET /api/contractors/{cid}/meetings/{mid}/transcript when the
// Fireflies posture is configured and all RLS / scope / availability
// gates pass. The sentences come from a live Fireflies fetch and
// are NEVER persisted in our DB — Cache-Control: no-store on the
// response extends that contract to the client side.
//
// Each sentence carries its index (for ordering), text, speaker
// name (verbatim from Fireflies — NOT joined to people.id by
// design; M3.4.1 §12 out-of-scope), and start-time in seconds.
// Text length is uncapped at the response layer; the lead UI's
// "Use in note" affordance enforces the 200-char cap per stage
// span.
type meetingTranscriptResponse struct {
	Sentences []meetingTranscriptSentence `json:"sentences"`
}

type meetingTranscriptSentence struct {
	Index        int     `json:"index"`
	Text         string  `json:"text"`
	SpeakerName  string  `json:"speakerName,omitempty"`
	StartTimeSec float64 `json:"startTimeSec"`
}

// ---- Meeting lead prep (M3.4.1 Stage 4) ----

// meetingLeadPrepResponse is the JSON shape served by BOTH
// POST and GET /api/contractors/{cid}/meetings/{mid}/lead-prep
// when all gates pass. POST returns the just-generated review +
// metadata in the same shape as a subsequent GET would return —
// the UI uses the response directly without round-tripping.
//
// Locked-label contract (M3.4.1 §5d.i, binding): the six review
// fields below are the ONLY top-level review keys. Their names
// match LeadPrepLockedLabels exactly. The forbidden-keys
// tripwire test scans this response for sentiment / score / risk
// / ranking / performance / evaluation / negatives tokens and
// for any unknown top-level review key.
//
// Provenance: generatedAt / expiresAt / provider / modelId
// power the "Generated by <provider> · <model_id> · expires in
// N days" footer string. The lead UI is required to render
// these (M3.4.1 §3); the static-file tripwire scans the
// rendered DOM after page load to assert they're present.
//
// No "score", no "ranking", no "rating", no "verdict", no
// "sentiment" — under any name, regardless of what the model
// emits. The service-side validator already rejects banned
// vocab; this response shape's static type enforces it at the
// wire-format layer too (defense in depth).
type meetingLeadPrepResponse struct {
	ID                string                   `json:"id"`
	MeetingID         string                   `json:"meetingId"`
	GeneratedAt       string                   `json:"generatedAt"`
	ExpiresAt         string                   `json:"expiresAt"`
	Provider          string                   `json:"provider"`
	ModelID           string                   `json:"modelId"`
	ClientSignals     []meetingLeadPrepItem    `json:"clientSignals"`
	WinsToReinforce   []meetingLeadPrepItem    `json:"winsToReinforce"`
	FollowUpQuestions []meetingLeadPrepItem    `json:"followUpQuestions"`
	PossibleFriction  []meetingLeadPrepItem    `json:"possibleFriction"`
	UnansweredItems   []meetingLeadPrepItem    `json:"unansweredItems"`
	Next11Prompts     []meetingLeadPrepItem    `json:"next11Prompts"`
}

// meetingLeadPrepItem is one validated claim from the model.
// Each item carries at least one evidence entry — the "no
// evidence, no item" rule is enforced by the service-side
// validator before the row is ever persisted; if a response
// somehow reaches this layer with an empty Evidence, that's a
// service contract bug, not a render-time degradation.
type meetingLeadPrepItem struct {
	Claim    string                   `json:"claim"`
	Evidence []meetingLeadPrepEvidence `json:"evidence"`
}

// meetingLeadPrepEvidence carries the per-quote evidence anchor:
// a transcript timestamp (in seconds, matching the transcript
// endpoint's startTimeSec contract) + a ≤200-char quote drawn
// from the transcript text.
type meetingLeadPrepEvidence struct {
	StartTimeSec float64 `json:"startTimeSec"`
	Quote        string  `json:"quote"`
}

// ---- Meeting detail page (M3.4.1 Stage 1) ----

// meetingDetailPageResponse is the JSON shape served by
// GET /api/contractors/{cid}/meetings/{mid}. It embeds the
// existing meetingDetailResponse so the metadata fields stay
// identical to the M3.1a detail endpoint — same titles, dates,
// participants, organizer, etc. The Stage 1 additions are
// strictly the page-level context the M3.4.1 detail page
// needs: which contractor this URL is scoped to (echoed for
// client-side sanity), a per-meeting sync-freshness pair, and
// a gate-status snapshot the page's footer renders.
//
// AI-derived fields are deliberately absent. Stages 2-4 will
// add their own endpoints (transcript / Fireflies AI summary /
// lead prep) behind their own posture gates; THIS response
// shape is frozen as metadata-only by design.
type meetingDetailPageResponse struct {
	meetingDetailResponse
	ContractorID string             `json:"contractorId"`
	LastSeenAt   string             `json:"lastSeenAt"`
	Freshness    string             `json:"freshness"`
	GateStatus   gateStatusResponse `json:"gateStatus"`
}

// ---- Meetings sync status (M3.5) ----

// meetingSyncStatusResponse is what GET /api/meetings/sync-status
// returns. Lead-scoped via RLS; no contractor id in the path
// because the indicator describes the lead's view as a whole.
//
// Shape contract (see docs/M3.5-fireflies-sync-status-design.md §8b):
//   - lastSyncedAt: ISO-8601 timestamp, OR null when the actor has
//     zero visible meetings (freshness=no_visible_meetings_yet).
//     Marshaling as a pointer keeps "" out of the wire format —
//     null is the honest signal that no value exists.
//   - visibleMeetingCount: COUNT(*) over the same RLS-scoped
//     query. Always present; zero in the empty-scope case.
//   - freshness: server-computed state. The UI branches on this
//     rather than recomputing the 24h threshold client-side, so
//     clock-skew between server + browser cannot drift the
//     indicator.
//
// AI-derived fields are deliberately absent — same M3.1a invariant
// that the existing list/detail surfaces enforce. M3.5 does not
// move the metadata/AI-content line.
type meetingSyncStatusResponse struct {
	LastSyncedAt        *string `json:"lastSyncedAt"`
	VisibleMeetingCount int     `json:"visibleMeetingCount"`
	Freshness           string  `json:"freshness"`
}

// ---- M4.3 commit C — Clients / Events / Offers ----
//
// JSON shapes for the lead-only create + read flows. Mirror the
// service-layer types in internal/clientsledger but in lower
// camelCase per the rest of the API surface.
//
// Money fields are integer cents (A5 binding). Currency is a
// 3-letter ISO code. Client-side display formatting is locale-
// aware; the wire shape stays cents.

type clientOrgView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt string `json:"createdAt"`
}

type clientContactView struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	Title              string `json:"title,omitempty"`
	Email              string `json:"email,omitempty"`
	ContractorVisible  bool   `json:"contractorVisible"`
	IsPrimary          bool   `json:"isPrimary"`
}

type eventView struct {
	ID              string `json:"id"`
	ClientOrgID     string `json:"clientOrgId"`
	Name            string `json:"name"`
	TimingText      string `json:"timingText"`
	Status          string `json:"status"`
	ActualHeadcount *int   `json:"actualHeadcount,omitempty"`
	CreatedAt       string `json:"createdAt"`
}

// offerView is the wire shape for one offer row. All money in
// integer cents; client UIs format. Lifecycle timestamps emit
// as null when unset rather than omitempty so the client can
// pattern-match against null vs missing (A6: the server is
// authoritative for the lifecycle state, including which
// transitions have happened).
type offerView struct {
	ID                 string  `json:"id"`
	EventID            string  `json:"eventId"`
	ClientContactID    string  `json:"clientContactId"`
	PlanType           string  `json:"planType"`
	EstimatedHeadcount int     `json:"estimatedHeadcount"`
	RatePerPersonCents int     `json:"ratePerPersonCents"`
	Currency           string  `json:"currency"`
	OriginalTotalCents int     `json:"originalTotalCents"`
	Notes              string  `json:"notes,omitempty"`
	Status             string  `json:"status"`
	SentAt             *string `json:"sentAt"`
	AcceptedAt         *string `json:"acceptedAt"`
	AcceptedByName     string  `json:"acceptedByName,omitempty"`
	AcceptedByMethod   string  `json:"acceptedByMethod,omitempty"`
	DeclinedAt         *string `json:"declinedAt"`
	WithdrawnAt        *string `json:"withdrawnAt"`
	PrepaidAt          *string `json:"prepaidAt"`
	CreatedAt          string  `json:"createdAt"`
}

// clientListItemView is one row in GET /api/clients.
type clientListItemView struct {
	Org             clientOrgView      `json:"org"`
	PrimaryContact  *clientContactView `json:"primaryContact"`
	EventCount      int                `json:"eventCount"`
	LatestOffer     *offerView         `json:"latestOffer"`
	LatestEventName string             `json:"latestEventName,omitempty"`
}

type clientListResponse struct {
	Clients []clientListItemView `json:"clients"`
}

// clientDetailResponse is GET /api/clients/{id}.
type clientDetailResponse struct {
	Org      clientOrgView         `json:"org"`
	Contacts []clientContactView   `json:"contacts"`
	Events   []clientEventSummary  `json:"events"`
}

type clientEventSummary struct {
	Event       eventView  `json:"event"`
	LatestOffer *offerView `json:"latestOffer"`
}

// eventDetailResponse is GET /api/events/{id}.
type eventDetailResponse struct {
	Event   eventView          `json:"event"`
	Client  clientOrgView      `json:"client"`
	Contact *clientContactView `json:"contact"`
	Offers  []offerView        `json:"offers"`
	// E: active contractor assignments on this event. Empty
	// slice (never nil) when none — the JSON contract is "an
	// assignments array always exists".
	Assignments []eventAssignmentView `json:"assignments"`
	// F: append-only ledger entries (newest first) + the
	// server-computed invoice helper. Both surfaces always
	// appear in the response shape; entries is an empty array
	// when no rows exist; invoice carries zero totals until a
	// sent offer + a recorded change exist together.
	LedgerEntries []ledgerEntryView `json:"ledgerEntries"`
	Invoice       invoiceHelperView `json:"invoice"`
}

// eventAssignmentView is the per-row shape for the lead-side
// assignments list on event detail. Carries the contractor's
// display name so the lead UI doesn't need a separate
// /api/contractors fetch to render the chips.
type eventAssignmentView struct {
	ContractorID   string `json:"contractorId"`
	ContractorName string `json:"contractorName"`
	AssignedAt     string `json:"assignedAt"`
	RoleLabel      string `json:"roleLabel,omitempty"`
}

// createClientRequest is the body for POST /api/clients.
type createClientRequest struct {
	Name                string `json:"name"`
	PrimaryContactName  string `json:"primaryContactName,omitempty"`
	PrimaryContactTitle string `json:"primaryContactTitle,omitempty"`
	PrimaryContactEmail string `json:"primaryContactEmail,omitempty"`
}

type createClientResponse struct {
	OrgID     string `json:"orgId"`
	ContactID string `json:"contactId,omitempty"`
}

// addContactRequest is the body for POST /api/clients/{id}/contacts.
type addContactRequest struct {
	Name              string `json:"name"`
	Title             string `json:"title,omitempty"`
	Email             string `json:"email,omitempty"`
	ContractorVisible bool   `json:"contractorVisible,omitempty"`
	IsPrimary         bool   `json:"isPrimary,omitempty"`
}

type addContactResponse struct {
	ContactID string `json:"contactId"`
}

// createEventRequest is the body for POST /api/clients/{id}/events.
type createEventRequest struct {
	Name       string `json:"name"`
	TimingText string `json:"timingText"`
}

type createEventResponse struct {
	EventID string `json:"eventId"`
}

// createDraftOfferRequest is the body for POST /api/events/{id}/offers.
// originalTotalCents is NOT accepted from the client; the server
// computes it from estimatedHeadcount × ratePerPersonCents (A5/A6
// binding). If the field is present, it's ignored — the response
// carries the server-side value and the lead UI replaces its form
// preview with that.
type createDraftOfferRequest struct {
	ClientContactID    string `json:"clientContactId"`
	PlanType           string `json:"planType"`
	EstimatedHeadcount int    `json:"estimatedHeadcount"`
	RatePerPersonCents int    `json:"ratePerPersonCents"`
	Currency           string `json:"currency,omitempty"`
	Notes              string `json:"notes,omitempty"`
}

type createDraftOfferResponse struct {
	OfferID            string `json:"offerId"`
	OriginalTotalCents int    `json:"originalTotalCents"`
}

// sendOfferResponse is the 200 body for
// POST /api/events/{eventId}/offers/{offerId}/send (M4.3 commit D).
// Carries the refreshed offer so the UI can re-render without
// a second round trip — the status pill flips from draft to sent
// off the same payload.
type sendOfferResponse struct {
	Offer offerView `json:"offer"`
}

// ---- M4.3 commit E — assignment + contractor read shapes ----

type assignContractorRequest struct {
	ContractorID string `json:"contractorId"`
	RoleLabel    string `json:"roleLabel,omitempty"`
}

type assignContractorResponse struct {
	EventID      string `json:"eventId"`
	ContractorID string `json:"contractorId"`
	AssignedAt   string `json:"assignedAt"`
}

// contractorContactView omits email/phone by design — A10 v1
// blocks them regardless of the contractor_visible column.
type contractorContactView struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Title string `json:"title,omitempty"`
}

// contractorEventListItemView is the per-row shape for
// GET /api/me/client-events.
type contractorEventListItemView struct {
	Event       eventView  `json:"event"`
	OrgName     string     `json:"orgName"`
	LatestOffer *offerView `json:"latestOffer,omitempty"`
}

type contractorEventListResponse struct {
	Events []contractorEventListItemView `json:"events"`
}

// contractorLedgerEntryView is the per-row shape inside
// contractorEventDetailResponse.LedgerEntries. F populates the
// rows. Same shape as the lead-side ledger entry view so both
// dashboards can render off identical JSON.
type contractorLedgerEntryView struct {
	ID         string `json:"id"`
	Field      string `json:"field"`
	OldValue   string `json:"oldValue,omitempty"`
	NewValue   string `json:"newValue"`
	Reason     string `json:"reason,omitempty"`
	CreatedAt  string `json:"createdAt"`
	AuthorName string `json:"authorName"`
}

// contractorEventDetailResponse is the 200 body for
// GET /api/me/client-events/{eventId}. Carries the A2 fields:
// plan, original / projected / signed delta, current
// headcount source, and the immutable ledger.
type contractorEventDetailResponse struct {
	Event                  eventView                   `json:"event"`
	OrgName                string                      `json:"orgName"`
	Contact                *contractorContactView      `json:"contact,omitempty"`
	Offer                  offerView                   `json:"offer"`
	OriginalTotalCents     int                         `json:"originalTotalCents"`
	ProjectedTotalCents    int                         `json:"projectedTotalCents"`
	SignedDeltaCents       int                         `json:"signedDeltaCents"`
	CurrentHeadcountValue  int                         `json:"currentHeadcountValue"`
	CurrentHeadcountSource string                      `json:"currentHeadcountSource"`
	LedgerEntries          []contractorLedgerEntryView `json:"ledgerEntries"`
}

// ---- M4.3 commit F — lead-side append ledger entry ----

type appendLedgerEntryRequest struct {
	Field    string `json:"field"`
	NewValue string `json:"newValue"`
	Reason   string `json:"reason,omitempty"`
}

// ledgerEntryView is the lead-side row shape. Same fields as
// contractorLedgerEntryView (shared on the wire), kept as a
// separate type so the lead surface can grow independent
// metadata later without touching the contractor projection.
type ledgerEntryView struct {
	ID         string `json:"id"`
	Field      string `json:"field"`
	OldValue   string `json:"oldValue,omitempty"`
	NewValue   string `json:"newValue"`
	Reason     string `json:"reason,omitempty"`
	CreatedAt  string `json:"createdAt"`
	AuthorName string `json:"authorName"`
}

// invoiceHelperView is the wire-shape for the server-computed
// commercial summary. The four numeric fields are integer
// cents; the source string discriminates between "ledger" and
// "offer_estimate" so the UI can surface "based on latest
// recorded change" vs "based on original estimate".
type invoiceHelperView struct {
	OriginalTotalCents     int    `json:"originalTotalCents"`
	ProjectedTotalCents    int    `json:"projectedTotalCents"`
	SignedDeltaCents       int    `json:"signedDeltaCents"`
	CurrentHeadcountValue  int    `json:"currentHeadcountValue"`
	CurrentHeadcountSource string `json:"currentHeadcountSource"`
}

type appendLedgerEntryResponse struct {
	Entry   ledgerEntryView   `json:"entry"`
	Invoice invoiceHelperView `json:"invoice"`
}

// ---- M4.2 profile shapes ----

// profileView is the wire shape for every profile GET. Same
// fields for /api/me/profile and /api/people/{id}/profile;
// the service's LeadProjection() decides whether Phone is
// dropped before this view is built. PhoneVisibleToLead is
// a *bool because we surface it ONLY on self-reads (Editable
// = true).
type profileView struct {
	PersonID           string `json:"personId"`
	DisplayName        string `json:"displayName"`
	Role               string `json:"role"`
	LeadDisplayName    string `json:"leadDisplayName,omitempty"`
	Editable           bool   `json:"editable"`
	ProfilePhotoURL    string `json:"profilePhotoUrl,omitempty"`
	Hometown           string `json:"hometown,omitempty"`
	CurrentLocation    string `json:"currentLocation,omitempty"`
	Timezone           string `json:"timezone,omitempty"`
	PositionTitle      string `json:"positionTitle,omitempty"`
	HireDate           string `json:"hireDate,omitempty"`
	AboutMe            string `json:"aboutMe,omitempty"`
	Phone              string `json:"phone,omitempty"`
	PhoneVisibleToLead *bool  `json:"phoneVisibleToLead,omitempty"`
	// TeamName is surfaced ONLY on self-reads (Editable=true);
	// a lead reading a contractor's profile doesn't need to see
	// the contractor's team_name (contractors don't have one in
	// v1 — the column is meaningful only for lead-row profiles).
	TeamName  string `json:"teamName,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// profileUpdateRequest is the PATCH /api/me/profile payload.
// Every field is a pointer so the service can distinguish
// "field omitted from PATCH" (no-op) from "field set to
// empty string" (clear / store NULL).
type profileUpdateRequest struct {
	ProfilePhotoURL    *string `json:"profilePhotoUrl,omitempty"`
	Hometown           *string `json:"hometown,omitempty"`
	CurrentLocation    *string `json:"currentLocation,omitempty"`
	Timezone           *string `json:"timezone,omitempty"`
	PositionTitle      *string `json:"positionTitle,omitempty"`
	HireDate           *string `json:"hireDate,omitempty"`
	AboutMe            *string `json:"aboutMe,omitempty"`
	Phone              *string `json:"phone,omitempty"`
	PhoneVisibleToLead *bool   `json:"phoneVisibleToLead,omitempty"`
	TeamName           *string `json:"teamName,omitempty"`
}

// ---- M4.1 slice C — Team roster wire shapes ----
//
// Self-scoped (GET /api/team) and explicit (GET /api/teams/
// {teamId}) both return teamView. Slice C ships roster only;
// pulse + kudos are honest stubs (status="coming_soon") with
// empty payload sections. Slices D + E populate them. The
// stub shape exists on the wire today so the UI can render a
// stable surface without flipping JSON keys when D/E land.
//
// Phone is deliberately NOT included on any roster card,
// regardless of M4.2's phone_visible_to_lead bit. §3 / §11.2
// pin the anti-leak contract.

type teamMemberView struct {
	PersonID        string `json:"personId"`
	DisplayName     string `json:"displayName"`
	PositionTitle   string `json:"positionTitle,omitempty"`
	CurrentLocation string `json:"currentLocation,omitempty"`
	Hometown        string `json:"hometown,omitempty"`
	HireDate        string `json:"hireDate,omitempty"`
	TenureDays      *int   `json:"tenureDays,omitempty"`
	ProfilePhotoURL string `json:"profilePhotoUrl,omitempty"`
	IsLead          bool   `json:"isLead"`
	BioHref         string `json:"bioHref"`
}

type teamLeadView struct {
	PersonID    string `json:"personId"`
	DisplayName string `json:"displayName"`
}

// teamPulseStub is the slice-C/E pulse panel shape. Slice E
// flipped status from "coming_soon" to "ready" and added the
// metric fields. The wire keys are stable so a future amendment
// can extend without versioning.
//
//   * LatestAverageRating is *float64 so a nil maps to JSON null
//     (the cohort-floor suppression case); the UI paints "—"
//     when null. One decimal at the wire layer.
//   * ResponseRateResponded / Denominator are surfaced as raw
//     integers so the UI can render "6 / 8" rather than a
//     percentage band (mirrors M3.2a's ResponseRate shape).
//   * TrendSeries has fixed length (8 weeks); each entry's
//     Suppressed flag carries the below-floor signal.
//   * PerMemberAvailable + MemberOptions are populated ONLY on
//     the lead surface (§5.4). Contractors get an empty options
//     list and PerMemberAvailable=false.
//   * NeedsTeammate / NoData are the §5.5 empty-state signals.
//
// Free-text bodies are deliberately NOT on this shape.
type teamPulseStub struct {
	Status                  string                   `json:"status"`
	LatestAverageRating     *float64                 `json:"latestAverageRating"`
	LatestAverageSuppressed bool                     `json:"latestAverageSuppressed"`
	ResponseRateResponded   int                      `json:"responseRateResponded"`
	ResponseRateDenominator int                      `json:"responseRateDenominator"`
	TrendSeries             []teamPulseWeekView      `json:"trendSeries"`
	PerMemberAvailable      bool                     `json:"perMemberAvailable"`
	MemberFilterID          string                   `json:"memberFilterId,omitempty"`
	MemberOptions           []teamPulseMemberOption  `json:"memberOptions"`
	NeedsTeammate           bool                     `json:"needsTeammate"`
	NoData                  bool                     `json:"noData"`
}

type teamPulseWeekView struct {
	WeekStart  string  `json:"weekStart"`
	Average    float64 `json:"average"`
	Suppressed bool    `json:"suppressed"`
}

type teamPulseMemberOption struct {
	PersonID    string `json:"personId"`
	DisplayName string `json:"displayName"`
}

// teamKudosStub is the slice-C placeholder for the kudos
// thread shape on the GET /api/team response. In slice D the
// status flips and posts populates inline. The dedicated
// GET /api/teams/{teamId}/kudos endpoint returns the full
// kudosThreadView shape (with pagination metadata).
type teamKudosStub struct {
	Status string          `json:"status"`
	Posts  []kudosPostView `json:"posts"`
}

// kudosPostView is one row of the kudos thread on the wire.
// Tombstoned rows: `body` is omitted (the service zeroes it
// before serialisation), `redactedAt` is set, `redactedReason`
// carries the canonical reason ("author_deleted" /
// "lead_moderated" / a verbatim caller-supplied reason). The
// renderer paints "[removed by ...]" off `redactedReason`.
//
// `canTombstone` is the actor's capability against this
// specific post — true for the author on their own row, true
// for the lead on any row in their team, false otherwise.
// Slice D's UI surfaces the "Remove" affordance off this
// flag.
//
// `editedAt` is always null in v1 (A2) but kept on the wire
// shape so a future amendment can flip it on without a wire
// change.
type kudosPostView struct {
	ID                   string `json:"id"`
	AuthorID             string `json:"authorId"`
	AuthorDisplayName    string `json:"authorDisplayName"`
	AuthorPhotoURL       string `json:"authorProfilePhotoUrl,omitempty"`
	Body                 string `json:"body,omitempty"`
	MentionedPersonID    string `json:"mentionedPersonId,omitempty"`
	MentionedDisplayName string `json:"mentionedDisplayName,omitempty"`
	CreatedAt            string `json:"createdAt"`
	EditedAt             string `json:"editedAt,omitempty"`
	RedactedAt           string `json:"redactedAt,omitempty"`
	RedactedReason       string `json:"redactedReason,omitempty"`
	CanTombstone         bool   `json:"canTombstone"`
}

// kudosThreadResponse is the GET /api/teams/{teamId}/kudos
// wire shape. Newest first; `nextCursor` is opaque to the
// client (a base64-encoded composite key); `hasMore` is the
// honest "there is at least one more page" signal.
type kudosThreadResponse struct {
	Posts      []kudosPostView `json:"posts"`
	HasMore    bool            `json:"hasMore"`
	NextCursor string          `json:"nextCursor,omitempty"`
}

// createKudosRequest is the POST /api/teams/{teamId}/kudos
// body. Body is required (1..1200 after trim); mentionedPersonId
// is optional. No author field — the server always sets
// author_id = actor.id and ignores any body-supplied value.
type createKudosRequest struct {
	Body              string `json:"body"`
	MentionedPersonID string `json:"mentionedPersonId,omitempty"`
}

// tombstoneKudosRequest is the optional DELETE body. The
// service computes a default reason from the actor's
// relationship to the post when blank.
type tombstoneKudosRequest struct {
	Reason string `json:"reason,omitempty"`
}

// teamView is the full slice-C response.
//
//   - teamId is present on a populated team; empty (omitted)
//     when noActiveTeam=true.
//   - teamName is the lead's person_profiles.team_name with
//     the "{first}'s Pod" fallback; empty when noActiveTeam.
//   - lead is present on a populated team; omitted when
//     noActiveTeam.
//   - members is always non-nil; on the noActiveTeam shape it
//     contains just the actor themselves so the contractor
//     sees their own identity slice on the panel.
type teamView struct {
	TeamID       string           `json:"teamId,omitempty"`
	TeamName     string           `json:"teamName,omitempty"`
	NoActiveTeam bool             `json:"noActiveTeam,omitempty"`
	Lead         *teamLeadView    `json:"lead,omitempty"`
	Members      []teamMemberView `json:"members"`
	MemberCount  int              `json:"memberCount"`
	Pulse        teamPulseStub    `json:"pulse"`
	Kudos        teamKudosStub    `json:"kudos"`
}
