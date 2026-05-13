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
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, projectTeam(pod))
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
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, projectTeam(pod))
}

// projectTeam renders a team.Pod into the wire shape. Posts is
// always an empty slice (never nil) so the client renderer can
// iterate without a null-check. Slice D ships the dedicated
// kudos endpoint; GET /api/team still returns a coming_soon
// stub here (the team-detail call doesn't inline the thread —
// the UI fetches it separately, which earns its own audit
// pair per §A3).
func projectTeam(pod *team.Pod) teamView {
	if pod == nil {
		return teamView{
			Members: []teamMemberView{},
			Pulse:   teamPulseStub{Status: "coming_soon"},
			Kudos:   teamKudosStub{Status: "ready", Posts: []kudosPostView{}},
		}
	}
	v := teamView{
		NoActiveTeam: pod.NoActiveTeam,
		MemberCount:  pod.MemberCount,
		Members:      make([]teamMemberView, 0, len(pod.Members)),
		Pulse:        teamPulseStub{Status: "coming_soon"},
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
