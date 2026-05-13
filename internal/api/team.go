package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/team"
)

// team.go — M4.1 slice C HTTP surface.
//
// Two routes:
//
//   GET /api/team             — actor reads their own team
//   GET /api/teams/{teamId}   — actor reads an explicit team
//                                (must match their own resolved
//                                 teamId; any mismatch 404s)
//
// Both routes audit one team_view auth + delivery pair per
// successful fetch (A3 binding). Denied explicit reads emit a
// single team_view auth row with decision=deny_no_grant and no
// delivery row. The audit shape lives in the team service via
// audit.ReadRecord.
//
// Slice C ships roster only. The response carries honest stubs
// for pulse (status="coming_soon") and kudos
// (status="coming_soon", posts=[]); slices D and E flip those
// fields without changing the JSON keys.

// handleGetMyTeam serves GET /api/team.
//
// A3 binding: one team_view audit pair per /api/team fetch.
// Slice E does NOT inline pulse data on this response —
// inlining would emit a second pair (the pulse fetch is its
// own audited unit). The UI fetches /api/teams/{teamId}/pulse
// separately; that GET earns its own pair. The kudos thread
// follows the same pattern (slice D).
//
// What this response DOES carry for the pulse field: a
// "ready" status stub with empty slices, signalling the UI
// to call /pulse for the live metrics. Same shape as the
// kudos stub.
func (s *Server) handleGetMyTeam(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	in := team.PodInput{
		ActorID:   actor.PersonID,
		RequestID: uuid.New(),
	}
	pod, err := team.ReadOwnPodAudited(r.Context(), s.pool, in)
	if err != nil {
		if errors.Is(err, team.ErrInvalidInput) {
			writeInvalidInput(w, err.Error())
			return
		}
		if errors.Is(err, team.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	view := projectTeam(pod)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, view)
}

// handleGetExplicitTeam serves GET /api/teams/{teamId}.
//
// Three deny shapes that all collapse to the uniform 404
// envelope (the audit row records the real reason; the
// response body is byte-identical for every deny):
//
//   - teamId is not a valid UUID  → 404 without any audit row
//     (parse failure is pre-audit). The handler still emits
//     uniform 404 because surfacing `invalid_input` here would
//     leak that the path-shape is teamId-bearing.
//   - teamId doesn't match actor's own team → service-side
//     team_view auth + deny_no_grant row, no delivery.
//   - actor has no team at all (contractor without lead) →
//     same auth + deny_no_grant row, no delivery.
func (s *Server) handleGetExplicitTeam(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	teamID, err := uuid.Parse(r.PathValue("teamId"))
	if err != nil {
		writeNotFound(w)
		return
	}
	in := team.PodInput{
		ActorID:   actor.PersonID,
		RequestID: uuid.New(),
		TeamID:    teamID,
	}
	pod, err := team.ReadExplicitPodAudited(r.Context(), s.pool, in)
	if err != nil {
		if errors.Is(err, team.ErrInvalidInput) {
			writeInvalidInput(w, err.Error())
			return
		}
		if errors.Is(err, team.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	// A3: one team_view audit pair per fetch. Pulse data is
	// not inlined; the UI calls /api/teams/{teamId}/pulse
	// separately, which earns its own pair.
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, projectTeam(pod))
}

// projectTeam renders a team.Pod into the wire shape. Slice E
// keeps pulse data OUT of this response (A3: one team_view
// audit pair per fetch). The pulse field carries a "ready"
// stub with empty slices; the UI knows to call /api/teams/
// {teamId}/pulse for the live metrics (mirrors the slice-D
// kudos pattern).
func projectTeam(pod *team.Pod) teamView {
	if pod == nil {
		return teamView{
			Members: []teamMemberView{},
			Pulse:   emptyTeamPulseStub("ready"),
			Kudos:   teamKudosStub{Status: "ready", Posts: []kudosPostView{}},
		}
	}
	v := teamView{
		NoActiveTeam: pod.NoActiveTeam,
		MemberCount:  pod.MemberCount,
		Members:      make([]teamMemberView, 0, len(pod.Members)),
		Pulse:        emptyTeamPulseStub("ready"),
		Kudos:        teamKudosStub{Status: "ready", Posts: []kudosPostView{}},
	}
	if pod.TeamID != uuid.Nil {
		v.TeamID = pod.TeamID.String()
	}
	if pod.TeamName != "" {
		v.TeamName = pod.TeamName
	}
	if !pod.NoActiveTeam {
		v.Lead = &teamLeadView{
			PersonID:    pod.Lead.PersonID.String(),
			DisplayName: pod.Lead.DisplayName,
		}
	}
	for _, m := range pod.Members {
		v.Members = append(v.Members, projectMember(m))
	}
	return v
}

// ============================================================
// M4.1 slice D — Kudos thread
// ============================================================

// handleGetKudos serves GET /api/teams/{teamId}/kudos.
//
//   - Membership-gated by the service; cross-team / past-team
//     attempts collapse to uniform 404.
//   - Pagination: ?limit (default 20, max 100) + ?cursor (opaque
//     base64).
//   - Audited as one team_view auth + delivery pair per fetch
//     per A3.
func (s *Server) handleGetKudos(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	teamID, err := uuid.Parse(r.PathValue("teamId"))
	if err != nil {
		writeNotFound(w)
		return
	}
	limit := 20
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, parseErr := strconv.Atoi(l); parseErr == nil && v > 0 {
			limit = v
		}
	}
	cursor := r.URL.Query().Get("cursor")

	paged, err := team.ListKudos(r.Context(), s.pool, actor.PersonID, uuid.New(), teamID, limit, cursor)
	if err != nil {
		if errors.Is(err, team.ErrInvalidInput) {
			writeInvalidInput(w, err.Error())
			return
		}
		if errors.Is(err, team.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	resp := kudosThreadResponse{
		Posts:      make([]kudosPostView, 0, len(paged.Posts)),
		HasMore:    paged.HasMore,
		NextCursor: paged.NextCursor,
	}
	for _, p := range paged.Posts {
		resp.Posts = append(resp.Posts, projectKudosPost(p))
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, resp)
}

// handleCreateKudos serves POST /api/teams/{teamId}/kudos.
//
//   - Body: { body, mentionedPersonId? }. The author is the
//     authenticated actor; any body-supplied author is ignored.
//   - Validation: body 1..1200 after trim; mention (if present)
//     must be a current team member.
//   - Cross-team or non-member attempts collapse to uniform 404.
//   - Audited as one write_attempts row (purpose
//     team_kudos_write, outcome `created`).
func (s *Server) handleCreateKudos(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	teamID, err := uuid.Parse(r.PathValue("teamId"))
	if err != nil {
		writeNotFound(w)
		return
	}
	var req createKudosRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeInvalidInput(w, "invalid JSON body")
		return
	}
	in := team.CreateKudosInput{
		ActorID:   actor.PersonID,
		RequestID: uuid.New(),
		TeamID:    teamID,
		Body:      req.Body,
	}
	if req.MentionedPersonID != "" {
		mention, parseErr := uuid.Parse(req.MentionedPersonID)
		if parseErr != nil {
			writeInvalidInput(w, "mentionedPersonId is not a valid UUID")
			return
		}
		in.MentionedPersonID = mention
	}

	post, err := team.CreateKudos(r.Context(), s.pool, in)
	if err != nil {
		if errors.Is(err, team.ErrInvalidInput) {
			writeInvalidInput(w, err.Error())
			return
		}
		if errors.Is(err, team.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, projectKudosPost(*post))
}

// handleDeleteKudos serves DELETE
// /api/teams/{teamId}/kudos/{postId}.
//
//   - Author tombstones their own post any time.
//   - Lead tombstones any post in their team any time.
//   - Team-member-but-neither-author-nor-lead → 403 forbidden.
//   - Cross-team / past-team / non-existent post → uniform 404.
//   - No SQL DELETE: the row is updated with redacted_at /
//     redacted_by / redacted_reason. The
//     team_kudos_tombstone_only_trigger refuses any other column
//     change.
//   - Audited as one write_attempts row (purpose
//     team_kudos_write, outcome `redacted`).
func (s *Server) handleDeleteKudos(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	teamID, err := uuid.Parse(r.PathValue("teamId"))
	if err != nil {
		writeNotFound(w)
		return
	}
	postID, err := uuid.Parse(r.PathValue("postId"))
	if err != nil {
		writeNotFound(w)
		return
	}
	var req tombstoneKudosRequest
	if r.ContentLength > 0 {
		// Body is optional; only decode when the client sent one.
		// An empty body is a valid "use the default reason"
		// signal, not a 400.
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeInvalidInput(w, "invalid JSON body")
			return
		}
	}

	post, err := team.TombstoneKudos(r.Context(), s.pool, team.TombstoneKudosInput{
		ActorID:   actor.PersonID,
		RequestID: uuid.New(),
		TeamID:    teamID,
		PostID:    postID,
		Reason:    req.Reason,
	})
	if err != nil {
		if errors.Is(err, team.ErrInvalidInput) {
			writeInvalidInput(w, err.Error())
			return
		}
		if errors.Is(err, team.ErrForbidden) {
			writeJSON(w, http.StatusForbidden, APIError{
				Code:    "forbidden",
				Message: "Only the author or the team lead can remove a kudos.",
			})
			return
		}
		if errors.Is(err, team.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, projectKudosPost(*post))
}

// emptyTeamPulseStub returns the default-empty pulse shape so
// every team-detail response carries non-nil JSON slices (the
// UI iterates without null-checks).
func emptyTeamPulseStub(status string) teamPulseStub {
	return teamPulseStub{
		Status:        status,
		TrendSeries:   []teamPulseWeekView{},
		MemberOptions: []teamPulseMemberOption{},
	}
}

// projectTeamPulse renders a team.TeamPulse into the wire
// shape. NeedsTeammate / NoData are surfaced on dedicated
// boolean keys so the UI can branch on those before painting
// the metric tiles.
func projectTeamPulse(p *team.TeamPulse) teamPulseStub {
	if p == nil {
		return emptyTeamPulseStub("ready")
	}
	out := teamPulseStub{
		Status:                  "ready",
		LatestAverageRating:     p.LatestAverageRating,
		LatestAverageSuppressed: p.LatestAverageSuppressed,
		ResponseRateResponded:   p.ResponseRateResponded,
		ResponseRateDenominator: p.ResponseRateDenominator,
		TrendSeries:             make([]teamPulseWeekView, 0, len(p.TrendSeries)),
		PerMemberAvailable:      p.PerMemberAvailable,
		MemberOptions:           make([]teamPulseMemberOption, 0, len(p.MemberOptions)),
		NeedsTeammate:           p.NeedsTeammate,
		NoData:                  p.NoData,
	}
	for _, w := range p.TrendSeries {
		out.TrendSeries = append(out.TrendSeries, teamPulseWeekView{
			WeekStart:  w.WeekStart.UTC().Format("2006-01-02"),
			Average:    roundOneDecimal(w.Average),
			Suppressed: w.Suppressed,
		})
	}
	for _, o := range p.MemberOptions {
		out.MemberOptions = append(out.MemberOptions, teamPulseMemberOption{
			PersonID:    o.PersonID.String(),
			DisplayName: o.DisplayName,
		})
	}
	if p.MemberFilterID != uuid.Nil {
		out.MemberFilterID = p.MemberFilterID.String()
	}
	if p.LatestAverageRating != nil {
		// One-decimal rounding at the wire layer so the UI
		// doesn't try to format floats.
		rounded := roundOneDecimal(*p.LatestAverageRating)
		out.LatestAverageRating = &rounded
	}
	return out
}

// roundOneDecimal rounds to one decimal place (half-up).
func roundOneDecimal(v float64) float64 {
	if v < 0 {
		return -roundOneDecimal(-v)
	}
	return float64(int(v*10+0.5)) / 10
}

// handleGetTeamPulse serves GET
// /api/teams/{teamId}/pulse[?memberId=...].
//
// Wire shape: teamPulseStub (same as the inline pulse field
// on /api/team). Members of the team see the All Team aggregate
// by default. memberId is lead-only:
//
//   * lead + valid teammate id → per-member metrics (mirrors
//     the M3.2a per-contractor pulse view; no new audit purpose).
//   * lead + non-team-member id → uniform 404.
//   * contractor + any memberId → uniform 404 (§5.4 binding).
//
// Audits one team_view auth + delivery pair per fetch (A3).
func (s *Server) handleGetTeamPulse(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	teamID, err := uuid.Parse(r.PathValue("teamId"))
	if err != nil {
		writeNotFound(w)
		return
	}
	in := team.ReadTeamPulseInput{
		ActorID:   actor.PersonID,
		RequestID: uuid.New(),
		TeamID:    teamID,
	}
	if m := r.URL.Query().Get("memberId"); m != "" {
		mid, parseErr := uuid.Parse(m)
		if parseErr != nil {
			// Don't echo "memberId malformed" — keep the uniform
			// 404 envelope so a probe of the query-param shape
			// reveals nothing.
			writeNotFound(w)
			return
		}
		in.MemberFilterID = mid
	}
	pulse, err := team.ReadTeamPulse(r.Context(), s.pool, in)
	if err != nil {
		if errors.Is(err, team.ErrInvalidInput) {
			writeInvalidInput(w, err.Error())
			return
		}
		if errors.Is(err, team.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, projectTeamPulse(pulse))
}

// projectKudosPost renders a team.KudosPost into the wire
// shape. Tombstoned rows: Body stays empty, RedactedAt set,
// RedactedReason populated; the renderer paints the
// "[removed by ...]" stub off RedactedReason.
func projectKudosPost(p team.KudosPost) kudosPostView {
	v := kudosPostView{
		ID:                p.ID.String(),
		AuthorID:          p.AuthorID.String(),
		AuthorDisplayName: p.AuthorDisplayName,
		AuthorPhotoURL:    p.AuthorPhotoURL,
		Body:              p.Body,
		CreatedAt:         formatTime(p.CreatedAt),
		CanTombstone:      p.CanTombstone,
	}
	if p.MentionedPersonID != uuid.Nil {
		v.MentionedPersonID = p.MentionedPersonID.String()
		v.MentionedDisplayName = p.MentionedDisplayName
	}
	if p.EditedAt != nil {
		// A2: never populated in v1; the trigger refuses any
		// UPDATE that would set it. Forward-compat wire field.
		v.EditedAt = formatTime(*p.EditedAt)
	}
	if p.RedactedAt != nil {
		v.RedactedAt = formatTime(*p.RedactedAt)
		v.RedactedReason = p.RedactedReason
	}
	return v
}

func projectMember(m team.Member) teamMemberView {
	out := teamMemberView{
		PersonID:        m.PersonID.String(),
		DisplayName:     m.DisplayName,
		PositionTitle:   m.PositionTitle,
		CurrentLocation: m.CurrentLocation,
		Hometown:        m.Hometown,
		ProfilePhotoURL: m.ProfilePhotoURL,
		IsLead:          m.IsLead,
		BioHref:         "/dashboard/contractors/" + m.PersonID.String() + "/profile",
	}
	if m.HireDate != nil {
		out.HireDate = m.HireDate.Format("2006-01-02")
	}
	if m.TenureDays != nil {
		td := *m.TenureDays
		out.TenureDays = &td
	}
	return out
}
