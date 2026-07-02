package api

import (
	"errors"
	"html"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/meetings"
)

// handleListMeetings is the lead-facing "Meeting intelligence" list.
// Metadata only: no AI-derived content, no transcript body. RLS on
// meeting_records under purpose=meeting_view scopes the result to
// meetings whose subject is a contractor in the actor's active
// relationships. The list itself is not per-row audited — clicking
// into a meeting (audited detail) is the recorded interaction.
//
// Same response shape pattern as /api/contractors and /api/timeline:
// empty arrays returned as []  rather than null. Uniform 404 on
// unparseable id.
func (s *Server) handleListMeetings(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	contractorID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	items, err := meetings.ListForContractor(r.Context(), s.pool, actor.PersonID, contractorID)
	if err != nil {
		writeServerError(w, err)
		return
	}

	out := meetingListResponse{Meetings: []meetingListItem{}}
	for _, m := range items {
		out.Meetings = append(out.Meetings, meetingListItem{
			ID:                 m.ID.String(),
			Title:              m.Title,
			StartedAt:          formatTime(m.StartedAt),
			DurationMinutes:    m.DurationMinutes,
			OrganizerEmail:     m.OrganizerEmail,
			OrganizerName:      m.OrganizerName,
			MeetingType:        string(m.MeetingType),
			ParticipantCount:   m.ParticipantCount,
			AvailabilityStatus: string(m.AvailabilityStatus),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleContractorMeetingDetail is the M3.4.1 Stage 1 endpoint
// powering the internal meeting detail page. URL shape:
//
//	GET /api/contractors/{cid}/meetings/{mid}
//
// Contract:
//   - Loads the meeting through the existing audited path
//     (meetings.ReadMeeting → one audit-row pair lands).
//   - After the audited load succeeds, asserts that
//     meeting.subject_person_id == cid. A mismatch is a uniform
//     404 even when the lead can see both records — this is the
//     M3.4.1 §6a "route assertion absolute" contract. RLS alone
//     is not sufficient; the URL itself encodes scope.
//   - Builds the response: M3.1a metadata + M3.5-style per-meeting
//     sync freshness + M3.0a gate-status snapshot. NO AI fields,
//     NO transcript, NO summary — Stage 1 is metadata-only.
//
// Stages 2-4 will not extend this handler — each future panel
// gets its own endpoint behind its own posture gate so the
// gate-status logic stays in one place. This handler's response
// shape is therefore frozen as metadata-only by design.
func (s *Server) handleContractorMeetingDetail(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	contractorID, err := uuid.Parse(r.PathValue("cid"))
	if err != nil {
		writeNotFound(w)
		return
	}
	meetingID, err := uuid.Parse(r.PathValue("mid"))
	if err != nil {
		writeNotFound(w)
		return
	}

	res, err := meetings.ReadMeeting(r.Context(), s.pool, actor.PersonID, meetingID, uuid.New())
	if err != nil {
		if errors.Is(err, meetings.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}

	// Route-level scope assertion (M3.4.1 §6a, binding).
	// The lead may legitimately have RLS access to both this
	// meeting and the contractor in the URL, but if the meeting's
	// subject is a DIFFERENT contractor on the lead's crew, this
	// URL is wrong and the page must not render. Uniform 404
	// matches the existing M3.1a deny shape; no oracle leak.
	if res.Detail.SubjectPersonID != contractorID {
		writeNotFound(w)
		return
	}

	// Per-meeting freshness uses the same M3.5 thresholds; we
	// compute it server-side so clock skew between server and
	// browser does not drift the badge. The classifyFreshness
	// helper treats "count=1, non-nil lastSeen" exactly as the
	// global-scope path does — fresh if within FreshWindow,
	// stale otherwise. The no_visible_meetings_yet branch is
	// structurally impossible here (we just loaded the row).
	lastSeen := res.Detail.LastSeenAt
	freshness := meetings.ClassifyFreshness(&lastSeen, 1, time.Now().UTC())

	out := buildMeetingDetailResponse(res.Detail)

	// M3.4.1 Stage 1 additions on the detail-page response shape.
	// The base meetingDetailResponse stays unchanged so the
	// existing /api/meetings/{id} surface isn't affected.
	lastSeenStr := formatTime(res.Detail.LastSeenAt)
	pageResp := meetingDetailPageResponse{
		meetingDetailResponse: out,
		ContractorID:          contractorID.String(),
		LastSeenAt:            lastSeenStr,
		Freshness:             string(freshness),
		GateStatus:            gateStatus(),
	}
	writeJSON(w, http.StatusOK, pageResp)
}

// handleContractorMeetingTranscript is the M3.4.1 Stage 3
// endpoint. URL shape:
//
//	GET /api/contractors/{cid}/meetings/{mid}/transcript
//
// Three gates stack:
//
//   1. Posture gate (runtime): refuse if the Fireflies posture
//      isn't configured in the deploy's env. Same gateStatus()
//      check the M3.4.1 Stage 1 footer uses for honest copy;
//      here it's binding (uniform 404 on refusal).
//   2. Route-level scope assertion (M3.4.1 §6a): the meeting's
//      subject_person_id must equal {cid}. Mismatch → uniform 404.
//   3. RLS + availability gates (inside meetings.LoadTranscript):
//      lead must be able to see the meeting under meeting_view,
//      and the meeting must be available='available' (an M3.6
//      tombstone refuses transcript fetch — no point pulling a
//      Fireflies transcript that's been deleted on Fireflies' side).
//
// Audit (SEC-001): meetings.LoadTranscript routes the content read
// through the canonical audit.ReadRecord path. EVERY decision writes an
// authorization row — including an RLS deny, which previously left no
// audit row. On allow the service fetches sentences live, a delivery row
// records the outcome, and one supplementary audit.transcript_fetches row
// records bytes + kind (NEVER content). The in-memory sentences are
// returned as JSON; the lead UI MUST NOT persist the response.
//
// On any deny: uniform 404 (the authorization row is still written). A
// pre-boundary refusal — posture gate (gate 1) or scope mismatch (gate 2,
// where {cid} != the meeting subject) — short-circuits before the audit
// boundary and writes no row; RLS/unavailable denies (gate 3) go through
// ReadRecord and ARE audited.
func (s *Server) handleContractorMeetingTranscript(w http.ResponseWriter, r *http.Request) {
	// Gate 1: posture configured at runtime?
	if !gateStatus().FirefliesPostureSigned {
		writeNotFound(w)
		return
	}
	// Gate 1.5: do we have a Fireflies client wired? Production
	// configures it; tests may run the server without one. The
	// route silently 404s rather than 500ing — same uniform-shape
	// contract as the other gates.
	if s.firefliesClient == nil {
		writeNotFound(w)
		return
	}

	actor, _ := actorFromContext(r.Context())
	contractorID, err := uuid.Parse(r.PathValue("cid"))
	if err != nil {
		writeNotFound(w)
		return
	}
	meetingID, err := uuid.Parse(r.PathValue("mid"))
	if err != nil {
		writeNotFound(w)
		return
	}

	// Gate 2: route-level scope assertion. Load the meeting under
	// the existing audited path (ReadMeeting is idempotent w.r.t.
	// the M3.1a meeting_view audit pair — one extra pair per
	// transcript request is acceptable; the transcript fetch is a
	// substantial action), then assert subject==cid.
	res, err := meetings.ReadMeeting(r.Context(), s.pool, actor.PersonID, meetingID, uuid.New())
	if err != nil {
		if errors.Is(err, meetings.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	if res.Detail.SubjectPersonID != contractorID {
		writeNotFound(w)
		return
	}

	// Gate 3 inside LoadTranscript. Use a fresh request_id so the
	// audit row correlates with this specific transcript fetch
	// (not the ReadMeeting audit pair above, which has its own).
	transcriptReqID := uuid.New()
	result, err := meetings.LoadTranscript(
		r.Context(), s.pool, s.firefliesClient,
		actor.PersonID, meetingID, transcriptReqID,
	)
	if err != nil {
		if errors.Is(err, meetings.ErrUniformNotFound) ||
			errors.Is(err, meetings.ErrTranscriptNotFound) {
			writeNotFound(w)
			return
		}
		// Live-fetch failure (network, GraphQL error, etc.).
		// The audit row already landed inside LoadTranscript
		// with outcome='failed' or 'timeout'. Surface a 502
		// to the lead UI rather than 404 so the UI can render
		// a "couldn't reach Fireflies" message instead of
		// silently hiding the transcript section.
		writeJSON(w, http.StatusBadGateway, APIError{
			Code:    "fireflies_unavailable",
			Message: "Transcript could not be fetched. Try again in a moment.",
		})
		return
	}

	out := meetingTranscriptResponse{
		Sentences: []meetingTranscriptSentence{},
	}
	for _, s := range result.Sentences {
		out.Sentences = append(out.Sentences, meetingTranscriptSentence{
			Index:        s.Index,
			Text:         s.Text,
			SpeakerName:  s.SpeakerName,
			StartTimeSec: s.StartTimeSec,
		})
	}
	// Cache-Control: no-store is binding for the transcript
	// response. The lead's browser must not cache the transcript
	// across reloads — Stage 3's "never persisted" invariant
	// extends to the client side.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	writeJSON(w, http.StatusOK, out)
}

// handleContractorMeetingSummary is the M3.4.1 Stage 2
// endpoint. URL shape:
//
//	GET /api/contractors/{cid}/meetings/{mid}/summary
//
// Same three-gate stack as the Stage 3 transcript endpoint:
//
//   1. Posture gate (runtime): refuse if the Fireflies posture
//      isn't configured in the deploy's env.
//   2. Route-level scope assertion (M3.4.1 §6a): the meeting's
//      subject_person_id must equal {cid}. Mismatch → uniform 404.
//   3. RLS + availability gates (inside meetings.LoadSummary):
//      lead must be able to see the meeting under meeting_view,
//      and the meeting must be 'available' (M3.6 tombstones
//      refuse summary fetch — same reason as transcript).
//
// On allow: the service fetches Fireflies-native summary fields
// live, writes one audit.transcript_fetches row with
// fetch_kind='summary' (bytes + outcome, NEVER content), and
// returns the in-memory summary as JSON. The lead UI MUST NOT
// persist the response.
//
// On any deny: uniform 404 with the same shape as the M3.1a
// list endpoint's deny path. Live-fetch failures map to 502 so
// the UI can render a "couldn't reach Fireflies" message
// rather than silently hiding the panel.
//
// Forbidden response shape: the API response carries ONLY the
// Fireflies-native fields the design lists (overview,
// shortSummary, actionItems, topicsDiscussed, outline). NO
// sentiment, score, risk, ranking, performance, or evaluation
// fields under any name. Enforced by the FirefliesSummary type
// + a tripwire test scanning the response for forbidden tokens.
func (s *Server) handleContractorMeetingSummary(w http.ResponseWriter, r *http.Request) {
	// Gate 1: posture configured at runtime?
	if !gateStatus().FirefliesPostureSigned {
		writeNotFound(w)
		return
	}
	if s.firefliesClient == nil {
		writeNotFound(w)
		return
	}

	actor, _ := actorFromContext(r.Context())
	contractorID, err := uuid.Parse(r.PathValue("cid"))
	if err != nil {
		writeNotFound(w)
		return
	}
	meetingID, err := uuid.Parse(r.PathValue("mid"))
	if err != nil {
		writeNotFound(w)
		return
	}

	// Gate 2: route-level scope assertion. Load the meeting
	// under the existing audited path (one ReadMeeting audit
	// pair lands), then assert subject==cid.
	res, err := meetings.ReadMeeting(r.Context(), s.pool, actor.PersonID, meetingID, uuid.New())
	if err != nil {
		if errors.Is(err, meetings.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	if res.Detail.SubjectPersonID != contractorID {
		writeNotFound(w)
		return
	}

	// Gate 3 inside LoadSummary. Fresh request_id so the
	// transcript_fetches row correlates with this specific
	// summary fetch (not the ReadMeeting audit pair).
	summaryReqID := uuid.New()
	result, err := meetings.LoadSummary(
		r.Context(), s.pool, s.firefliesClient,
		actor.PersonID, meetingID, summaryReqID,
	)
	if err != nil {
		if errors.Is(err, meetings.ErrUniformNotFound) ||
			errors.Is(err, meetings.ErrSummaryNotFound) {
			writeNotFound(w)
			return
		}
		// Live-fetch failure (Fireflies 5xx, network, etc.).
		// Audit row already landed inside LoadSummary with
		// outcome='failed' or 'timeout'. Surface 502 to the
		// UI so it can render a retryable error state.
		writeJSON(w, http.StatusBadGateway, APIError{
			Code:    "fireflies_unavailable",
			Message: "Summary could not be fetched. Try again in a moment.",
		})
		return
	}

	out := meetingSummaryResponse{
		Overview:        result.Summary.Overview,
		ShortSummary:    result.Summary.ShortSummary,
		ActionItems:     result.Summary.ActionItems,
		Outline:         result.Summary.Outline,
		TopicsDiscussed: append([]string{}, result.Summary.TopicsDiscussed...),
	}
	// Cache-Control: no-store is binding. The summary
	// response must not cache across reloads — Stage 2's
	// "never persisted" invariant extends to the client side.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	writeJSON(w, http.StatusOK, out)
}

// handleContractorMeetingLeadPrepGenerate is the M3.4.1 Stage 4
// generate endpoint. URL shape:
//
//	POST /api/contractors/{cid}/meetings/{mid}/lead-prep
//
// Four gates stack:
//
//   1. Posture gates (runtime, BOTH required): Fireflies AND LLM
//      postures must both report configured. Refusal is uniform
//      404. The lead UI hides the panel under the same condition
//      so a refusal from the API is itself a misconfigured-deploy
//      signal rather than a user-facing affordance.
//   2. Client wiring (BOTH required): firefliesClient + llmClient
//      both non-nil. A deploy that signed the postures but didn't
//      wire the vendor secrets is misconfigured; we 404 rather
//      than 500 so the surface stays uniform.
//   3. Route-level scope assertion (M3.4.1 §6a): meeting.
//      subject_person_id == {cid}. Mismatch → 404 before any
//      LLM call.
//   4. Service-level gates (inside meetings.GenerateLeadPrep):
//      RLS visibility under meeting_view + availability=available
//      + transcript-fetch success + LLM response validation.
//
// On success: persists the encrypted artifact with a 7-day TTL,
// writes an audit.write_attempts row, and returns the same JSON
// shape a subsequent GET would return (the UI renders directly
// without a round-trip).
//
// On any deny: uniform 404. Generation/validation failures inside
// the service write a 'create_failed' audit row; the API maps the
// sentinel to 422 with a "Couldn't generate lead prep right now"
// message so the UI can render a retryable-error state.
//
// Lead-triggered ONLY: there is no auto-generate path. The button
// on the UI is the audit trigger. Re-clicks generate new rows;
// the latest non-expired one wins the read path.
//
// Single-flight is NOT enforced server-side in v1 — a lead who
// double-clicks gets two rows. Both audit. Subsequent reads
// return the latest. M3.4.6 may add a single-flight guard if
// the audit-noise turns into a real issue.
//
// Forbidden vocabulary in the response: same shape as the summary
// endpoint. The meetingLeadPrepResponse type's static JSON keys
// are the six locked labels; the service-side validator rejects
// any banned vocabulary in claim/quote text before the row lands.
// A dedicated tripwire test scans the response for sentiment /
// score / risk / ranking / performance tokens.
func (s *Server) handleContractorMeetingLeadPrepGenerate(w http.ResponseWriter, r *http.Request) {
	// Gates 1 + 2: both postures + both clients required.
	gs := gateStatus()
	if !gs.FirefliesPostureSigned || !gs.LLMPostureSigned {
		writeNotFound(w)
		return
	}
	if s.firefliesClient == nil || s.llmClient == nil {
		writeNotFound(w)
		return
	}

	actor, _ := actorFromContext(r.Context())
	contractorID, err := uuid.Parse(r.PathValue("cid"))
	if err != nil {
		writeNotFound(w)
		return
	}
	meetingID, err := uuid.Parse(r.PathValue("mid"))
	if err != nil {
		writeNotFound(w)
		return
	}

	// Gate 3: route-level scope assertion via the existing audited
	// ReadMeeting path. One read-pair audit row lands; this is the
	// same shape the Stage 2/3 generate-side endpoints follow.
	res, err := meetings.ReadMeeting(r.Context(), s.pool, actor.PersonID, meetingID, uuid.New())
	if err != nil {
		if errors.Is(err, meetings.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	if res.Detail.SubjectPersonID != contractorID {
		writeNotFound(w)
		return
	}

	// Gate 4 inside meetings.GenerateLeadPrep. Fresh request_id so
	// the generate-side audit row correlates with this specific
	// POST (not the ReadMeeting audit pair above).
	out, err := meetings.GenerateLeadPrep(r.Context(), s.pool, meetings.GenerateLeadPrepInput{
		ActorID:         actor.PersonID,
		MeetingID:       meetingID,
		RequestID:       uuid.New(),
		EncryptionKey:   s.encryptionKey,
		Provider:        s.llmProvider,
		ModelID:         s.llmModelID,
		LLMClient:       s.llmClient,
		FirefliesClient: s.firefliesClient,
	})
	if err != nil {
		if errors.Is(err, meetings.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		// Validation / LLM / transcript failure. The service has
		// already written a 'create_failed' audit row; we surface
		// 422 to the UI so it can render a retryable state with a
		// neutral copy. The lead's request triggered the work; an
		// error here is not a deny, it's a transient failure.
		writeJSON(w, http.StatusUnprocessableEntity, APIError{
			Code:    "lead_prep_generation_failed",
			Message: "Couldn't generate lead prep right now. The attempt was recorded.",
		})
		return
	}

	resp := buildLeadPrepResponse(out.ReviewID, out.Metadata, out.Review)

	// Cache-Control: no-store extends the "encrypted-at-rest with
	// 7-day TTL" contract to the client side — the browser must
	// not cache the response. The body IS persisted server-side
	// (unlike transcript/summary), but the cache header is still
	// no-store because the canonical read path (GET) re-issues an
	// audit pair. Caching the POST response would let a tab back-
	// button bypass the read-audit on the same content.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	writeJSON(w, http.StatusOK, resp)
}

// handleContractorMeetingLeadPrepRead is the M3.4.1 Stage 4
// read endpoint. URL shape:
//
//	GET /api/contractors/{cid}/meetings/{mid}/lead-prep
//
// Same four-gate stack as the generate endpoint. On allow,
// returns the latest non-expired non-redacted review for the
// (lead, meeting) pair via meetings.ReadLatestLeadPrep — which
// writes one audit.read_authorization_decision +
// audit.read_delivery_result pair per call (audit.ReadRecord
// pattern).
//
// If no qualifying review exists (none generated yet, OR all
// generated reviews have expired, OR all redacted), the
// response is uniform 404. The lead UI maps that to the "no
// prep generated yet — click Generate" button state.
//
// Same Cache-Control + forbidden-vocab tripwire shape as the
// generate handler.
func (s *Server) handleContractorMeetingLeadPrepRead(w http.ResponseWriter, r *http.Request) {
	// Gates 1 + 2 — same as generate.
	gs := gateStatus()
	if !gs.FirefliesPostureSigned || !gs.LLMPostureSigned {
		writeNotFound(w)
		return
	}
	if s.firefliesClient == nil || s.llmClient == nil {
		writeNotFound(w)
		return
	}

	actor, _ := actorFromContext(r.Context())
	contractorID, err := uuid.Parse(r.PathValue("cid"))
	if err != nil {
		writeNotFound(w)
		return
	}
	meetingID, err := uuid.Parse(r.PathValue("mid"))
	if err != nil {
		writeNotFound(w)
		return
	}

	// Gate 3: route-level scope assertion. Same shape as generate
	// — one ReadMeeting audit pair lands here even on the read
	// path. Acceptable: the audit trail captures the lead's
	// intent to read the lead-prep surface for this contractor.
	res, err := meetings.ReadMeeting(r.Context(), s.pool, actor.PersonID, meetingID, uuid.New())
	if err != nil {
		if errors.Is(err, meetings.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	if res.Detail.SubjectPersonID != contractorID {
		writeNotFound(w)
		return
	}

	// Gate 4 inside ReadLatestLeadPrep. Fresh request_id so the
	// audit ReadRecord pair correlates with this specific GET.
	out, err := meetings.ReadLatestLeadPrep(r.Context(), s.pool, meetings.ReadLatestLeadPrepInput{
		ActorID:       actor.PersonID,
		MeetingID:     meetingID,
		RequestID:     uuid.New(),
		EncryptionKey: s.encryptionKey,
	})
	if err != nil {
		if errors.Is(err, meetings.ErrLeadPrepNotFound) ||
			errors.Is(err, meetings.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}

	resp := buildLeadPrepResponse(out.Metadata.ID, out.Metadata, out.Review)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	writeJSON(w, http.StatusOK, resp)
}

// buildLeadPrepResponse projects the service-layer struct into
// the API JSON shape. Shared between generate + read so both
// endpoints return identical structures. The mapping is
// mechanical (one-to-one between LeadPrepReview's six fields
// and the response's six locked-label arrays); the only
// derived work is timestamp formatting + per-item evidence
// fan-out.
func buildLeadPrepResponse(id uuid.UUID, md meetings.LeadPrepMetadata, review meetings.LeadPrepReview) meetingLeadPrepResponse {
	return meetingLeadPrepResponse{
		ID:                id.String(),
		MeetingID:         md.MeetingID.String(),
		GeneratedAt:       formatTime(md.GeneratedAt),
		ExpiresAt:         formatTime(md.ExpiresAt),
		Provider:          md.Provider,
		ModelID:           md.ModelID,
		ClientSignals:     mapLeadPrepItems(review.ClientSignals),
		WinsToReinforce:   mapLeadPrepItems(review.WinsToReinforce),
		FollowUpQuestions: mapLeadPrepItems(review.FollowUpQuestions),
		PossibleFriction:  mapLeadPrepItems(review.PossibleFriction),
		UnansweredItems:   mapLeadPrepItems(review.UnansweredItems),
		Next11Prompts:     mapLeadPrepItems(review.Next11Prompts),
	}
}

func mapLeadPrepItems(items []meetings.LeadPrepItem) []meetingLeadPrepItem {
	out := make([]meetingLeadPrepItem, 0, len(items))
	for _, it := range items {
		ev := make([]meetingLeadPrepEvidence, 0, len(it.Evidence))
		for _, e := range it.Evidence {
			ev = append(ev, meetingLeadPrepEvidence{
				StartTimeSec: e.StartTimeSec,
				Quote:        e.Quote,
			})
		}
		out = append(out, meetingLeadPrepItem{
			Claim:    it.Claim,
			Evidence: ev,
		})
	}
	return out
}

// handleMeetingsSyncStatus answers the M3.5 sync-status surface for
// the Meeting intelligence section header. Lead-scoped via RLS —
// no contractor id in the path because the indicator describes
// the lead's view as a whole.
//
// Aggregate-only response: one timestamp (or null), one count, one
// derived freshness label. No per-record content, no PII, no audit
// row pair. The shape mirrors the M3.1a list endpoint's RLS-only
// contract — adding an audit purpose for an aggregate-counts read
// would be write-amplification on every profile load with no
// investigative value. See design §8c.
//
// Cross-lead access (stranger lead, no relationships) returns
// `visibleMeetingCount: 0` + `freshness: "no_visible_meetings_yet"`
// — uniform no-signal shape, same as the M3.1a list endpoint's
// empty `{"meetings":[]}` response. No 404, no oracle.
func (s *Server) handleMeetingsSyncStatus(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	status, err := meetings.LoadSyncStatus(r.Context(), s.pool, actor.PersonID, meetings.SyncStatusOptions{})
	if err != nil {
		writeServerError(w, err)
		return
	}

	out := meetingSyncStatusResponse{
		VisibleMeetingCount: status.VisibleMeetingCount,
		Freshness:           string(status.Freshness),
	}
	if status.LastSyncedAt != nil {
		s := formatTime(*status.LastSyncedAt)
		out.LastSyncedAt = &s
	}
	writeJSON(w, http.StatusOK, out)
}

// handleReadMeeting is the audited detail surface for a single
// meeting record. Two audit rows land per call (authorization +
// delivery) via meetings.ReadMeeting. The response carries metadata
// + the participant list; no AI-derived content, no transcript body.
//
// Uniform 404 on any deny — cross-lead, inactive auth, ambiguous /
// unmatched meeting, missing id all collapse to the same response
// shape. The audit log records the true reason.
func (s *Server) handleReadMeeting(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	meetingID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	res, err := meetings.ReadMeeting(r.Context(), s.pool, actor.PersonID, meetingID, uuid.New())
	if err != nil {
		if errors.Is(err, meetings.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}

	out := buildMeetingDetailResponse(res.Detail)
	writeJSON(w, http.StatusOK, out)
}

// buildMeetingDetailResponse projects a meetings.MeetingDetail into
// the JSON shape returned by both the M3.1a detail endpoint
// (/api/meetings/{id}) and the M3.4.1 Stage 1 contractor-scoped
// detail (/api/contractors/{cid}/meetings/{mid}). M3.6 adds
// availabilityStatus + unavailableSince to the shape (additive).
// Shared between handlers so a future field landing on one path
// also lands on the other.
func buildMeetingDetailResponse(d meetings.MeetingDetail) meetingDetailResponse {
	out := meetingDetailResponse{
		ID:                 d.ID.String(),
		Title:              d.Title,
		StartedAt:          formatTime(d.StartedAt),
		DurationMinutes:    d.DurationMinutes,
		OrganizerEmail:     d.OrganizerEmail,
		OrganizerName:      d.OrganizerName,
		MeetingType:        string(d.MeetingType),
		FirefliesURL:       d.FirefliesURL,
		MeetingLink:        d.MeetingLink,
		Participants:       []meetingParticipantView{},
		AvailabilityStatus: string(d.AvailabilityStatus),
	}
	if d.UnavailableSince != nil {
		s := formatTime(*d.UnavailableSince)
		out.UnavailableSince = &s
	}
	for _, p := range d.Participants {
		mp := meetingParticipantView{
			Email:       p.Email,
			DisplayName: p.DisplayName,
			IsInternal:  p.IsInternal,
			IsOrganizer: p.IsOrganizer,
		}
		if p.PersonID != uuid.Nil {
			mp.PersonID = p.PersonID.String()
		}
		out.Participants = append(out.Participants, mp)
	}
	return out
}

// handleOpenMeeting is the audited "open in Fireflies" path. Mirrors
// handleOpenSource (M2.6): instead of issuing a 302, we render an
// internal interstitial HTML page. The Continue anchor carries
// rel="noreferrer noopener" so the destination tab does not get a
// Referer header and cannot reach back via window.opener.
//
// Auth + audit happen inside meetings.ReadMeeting BEFORE the page
// renders. Any deny collapses to a uniform 404 — the Fireflies URL
// never appears in any response shape unless the read is authorized.
func (s *Server) handleOpenMeeting(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	meetingID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	res, err := meetings.ReadMeeting(r.Context(), s.pool, actor.PersonID, meetingID, uuid.New())
	if err != nil {
		if errors.Is(err, meetings.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	if res.Detail.FirefliesURL == "" {
		writeNotFound(w)
		return
	}
	parsed, perr := url.Parse(res.Detail.FirefliesURL)
	if perr != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		writeNotFound(w)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")

	writeMeetingInterstitial(w, res.Detail.Title, parsed)
}

// writeMeetingInterstitial renders the audited-open page for a
// Fireflies meeting link. Same template + security shape as the
// source interstitial in M2.6; the copy differs to make it
// unambiguous that this is meeting metadata navigation rather than a
// generic external link.
func writeMeetingInterstitial(w http.ResponseWriter, title string, parsed *url.URL) {
	dest := parsed.String()
	displayTitle := title
	if displayTitle == "" {
		displayTitle = "(untitled meeting)"
	}
	r := strings.NewReplacer(
		"{{TITLE}}", html.EscapeString(displayTitle),
		"{{HOST}}", html.EscapeString(parsed.Host),
		"{{URL}}", html.EscapeString(dest),
		"{{HREF}}", html.EscapeString(dest),
	)
	_, _ = w.Write([]byte(r.Replace(openMeetingInterstitialHTML)))
}

// openMeetingInterstitialHTML reuses the visual language of the source
// interstitial; the copy is meeting-specific so the user can tell
// what they're about to navigate to. No client-side JavaScript.
const openMeetingInterstitialHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Open in Fireflies · HR Coaching Record</title>
<style>
:root {
  --cream: #f6efe2; --cream-soft: #fbf6ec;
  --ink: #1f1d18; --ink-soft: #4a463d; --ink-muted: #756e60;
  --clay: #b89a76; --clay-line: #c4b094;
  --coral: #cc5b46;
  --serif: "Iowan Old Style", "Constantia", "Georgia", serif;
  --sans: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif;
  --mono: ui-monospace, "SF Mono", Menlo, Consolas, monospace;
}
* { box-sizing: border-box; }
html, body { margin: 0; padding: 0; background: var(--cream); color: var(--ink); font-family: var(--sans); }
body { min-height: 100vh; display: flex; align-items: center; justify-content: center; padding: 32px 16px; }
main { width: 100%; max-width: 520px; background: var(--cream-soft);
       border: 1px solid var(--clay-line); border-radius: 8px;
       padding: 28px 32px; box-shadow: 0 1px 0 rgba(31, 29, 24, 0.08); }
h1 { margin: 0 0 8px; font-family: var(--serif); font-weight: 500; font-size: 22px; }
p.copy { margin: 0 0 18px; color: var(--ink-soft); line-height: 1.5; }
dl { display: grid; grid-template-columns: max-content 1fr; gap: 6px 14px;
     margin: 0 0 18px; font-size: 14px; }
dt { color: var(--ink-muted); }
dd { margin: 0; color: var(--ink); word-break: break-all; }
dd.url { font-family: var(--mono); font-size: 13px; }
.audited { font-size: 13px; color: var(--ink-muted);
           padding: 10px 12px; border-radius: 4px;
           background: var(--cream); border: 1px solid var(--clay-line);
           margin: 0 0 18px; }
.actions { display: flex; justify-content: flex-end; gap: 10px; }
a.continue { display: inline-block; padding: 10px 18px;
             font-family: var(--sans); font-size: 15px; font-weight: 500;
             text-decoration: none; color: #fff;
             background: var(--coral); border: 1px solid var(--coral);
             border-radius: 6px; }
a.continue:hover { background: #b94f3a; }
.hint { font-size: 12px; color: var(--ink-muted); margin: 14px 0 0; }
</style>
</head>
<body>
<main>
<h1>Open meeting in Fireflies</h1>
<p class="copy">You're about to open this meeting in Fireflies. The open has been recorded.</p>
<dl>
<dt>Meeting</dt><dd>{{TITLE}}</dd>
<dt>Host</dt><dd>{{HOST}}</dd>
<dt>URL</dt><dd class="url">{{URL}}</dd>
</dl>
<p class="audited">This open has been recorded in the audit log.</p>
<div class="actions">
<a class="continue" href="{{HREF}}" rel="noreferrer noopener">Continue to Fireflies</a>
</div>
<p class="hint">Close this tab to cancel.</p>
</main>
</body>
</html>`
