package api

import (
	"errors"
	"net/http"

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
// iterate without a null-check.
func projectTeam(pod *team.Pod) teamView {
	if pod == nil {
		return teamView{
			Members: []teamMemberView{},
			Pulse:   teamPulseStub{Status: "coming_soon"},
			Kudos:   teamKudosStub{Status: "coming_soon", Posts: []teamKudosPostStub{}},
		}
	}
	v := teamView{
		NoActiveTeam: pod.NoActiveTeam,
		MemberCount:  pod.MemberCount,
		Members:      make([]teamMemberView, 0, len(pod.Members)),
		Pulse:        teamPulseStub{Status: "coming_soon"},
		Kudos:        teamKudosStub{Status: "coming_soon", Posts: []teamKudosPostStub{}},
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
