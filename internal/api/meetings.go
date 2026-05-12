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
			ID:               m.ID.String(),
			Title:            m.Title,
			StartedAt:        formatTime(m.StartedAt),
			DurationMinutes:  m.DurationMinutes,
			OrganizerEmail:   m.OrganizerEmail,
			OrganizerName:    m.OrganizerName,
			MeetingType:      string(m.MeetingType),
			ParticipantCount: m.ParticipantCount,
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

	out := meetingDetailResponse{
		ID:               res.Detail.ID.String(),
		Title:            res.Detail.Title,
		StartedAt:        formatTime(res.Detail.StartedAt),
		DurationMinutes:  res.Detail.DurationMinutes,
		OrganizerEmail:   res.Detail.OrganizerEmail,
		OrganizerName:    res.Detail.OrganizerName,
		MeetingType:      string(res.Detail.MeetingType),
		FirefliesURL:     res.Detail.FirefliesURL,
		MeetingLink:      res.Detail.MeetingLink,
		Participants:     []meetingParticipantView{},
	}
	for _, p := range res.Detail.Participants {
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

	out := meetingDetailResponse{
		ID:               res.Detail.ID.String(),
		Title:            res.Detail.Title,
		StartedAt:        formatTime(res.Detail.StartedAt),
		DurationMinutes:  res.Detail.DurationMinutes,
		OrganizerEmail:   res.Detail.OrganizerEmail,
		OrganizerName:    res.Detail.OrganizerName,
		MeetingType:      string(res.Detail.MeetingType),
		FirefliesURL:     res.Detail.FirefliesURL,
		MeetingLink:      res.Detail.MeetingLink,
		Participants:     []meetingParticipantView{},
	}
	for _, p := range res.Detail.Participants {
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
	writeJSON(w, http.StatusOK, out)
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
