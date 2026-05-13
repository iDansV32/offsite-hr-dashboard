package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/profiles"
)

// profiles.go — M4.2 slice C HTTP surface.
//
// Three routes:
//
//   GET   /api/me/profile                 — actor reads own
//   PATCH /api/me/profile                 — actor upserts own
//   GET   /api/people/{personId}/profile  — actor reads someone
//                                            (self OR lead-of)
//
// Wire shape is the same for all three GETs (profileView); the
// /api/people/{id} route additionally supports self-read via
// the personID == actorID branch, in which case the same shape
// the /api/me/profile route returns is used.
//
// Phone projection: every GET response carries `phone` ONLY
// when one of these is true:
//   * The actor is the subject (self-read).
//   * The actor is a non-subject and the subject's
//     `phone_visible_to_lead` is true.
// The projection is enforced by the service layer's
// profiles.Profile.LeadProjection() (called automatically by
// ReadPersonProfile on non-self reads). The API just
// serialises the field iff non-empty.

// handleGetMyProfile serves GET /api/me/profile.
func (s *Server) handleGetMyProfile(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	p, err := profiles.ReadMyProfile(r.Context(), s.pool, actor.PersonID, uuid.New())
	if err != nil {
		writeServerError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, projectProfile(p))
}

// handlePatchMyProfile serves PATCH /api/me/profile. JSON
// body is profileUpdateRequest; every field is a pointer so
// the service can distinguish "omitted" from "cleared".
func (s *Server) handlePatchMyProfile(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	var req profileUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeInvalidInput(w, "invalid JSON body")
		return
	}

	in := profiles.UpdateProfileInput{
		ActorID:            actor.PersonID,
		RequestID:          uuid.New(),
		ProfilePhotoURL:    req.ProfilePhotoURL,
		Hometown:           req.Hometown,
		CurrentLocation:    req.CurrentLocation,
		Timezone:           req.Timezone,
		PositionTitle:      req.PositionTitle,
		HireDate:           req.HireDate,
		AboutMe:            req.AboutMe,
		Phone:              req.Phone,
		PhoneVisibleToLead: req.PhoneVisibleToLead,
		TeamName:           req.TeamName,
	}

	p, err := profiles.UpdateMyProfile(r.Context(), s.pool, in)
	if err != nil {
		if errors.Is(err, profiles.ErrInvalidInput) {
			writeInvalidInput(w, err.Error())
			return
		}
		if errors.Is(err, profiles.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, projectProfile(p))
}

// handleGetPersonProfile serves GET /api/people/{personId}/profile.
// Three behavioural cases:
//
//   * personId == actorID  → self-read; no audit boundary
//     (the service's audited wrapper short-circuits self-reads
//     per A5 v1).
//
//   * personId is a contractor the actor leads (current or
//     past stewardship) → lead read; audited via
//     profiles.ReadPersonProfileAudited under
//     record_type='person_profile'. Phone is projected per
//     `phone_visible_to_lead`.
//
//   * Any other case → uniform 404 (the audited wrapper
//     records a deny_no_grant audit row; no delivery row).
func (s *Server) handleGetPersonProfile(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	personID, err := uuid.Parse(r.PathValue("personId"))
	if err != nil {
		writeNotFound(w)
		return
	}
	p, err := profiles.ReadPersonProfileAudited(
		r.Context(), s.pool, actor.PersonID, uuid.New(), personID,
	)
	if err != nil {
		if errors.Is(err, profiles.ErrInvalidInput) {
			writeInvalidInput(w, err.Error())
			return
		}
		if errors.Is(err, profiles.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, projectProfile(p))
}

// projectProfile renders a profiles.Profile to the wire shape.
// The wire shape always carries personId / displayName / role /
// editable; profile fields are populated when present; phone is
// dropped when the service's projection has zeroed it.
//
// The HasRow signal is NOT directly surfaced — the UI infers
// "empty profile" from the absence of body fields, which lets
// the UI render the same empty-state CTA for both
// "never-saved" subjects and "saved-then-cleared" subjects.
func projectProfile(p *profiles.Profile) profileView {
	if p == nil {
		return profileView{}
	}
	v := profileView{
		PersonID:    p.PersonID.String(),
		DisplayName: p.DisplayName,
		Role:        p.Role,
		Editable:    p.Editable,
	}
	if p.LeadDisplayName != "" {
		v.LeadDisplayName = p.LeadDisplayName
	}
	if p.HasRow {
		v.ProfilePhotoURL = p.ProfilePhotoURL
		v.Hometown = p.Hometown
		v.CurrentLocation = p.CurrentLocation
		v.Timezone = p.Timezone
		v.PositionTitle = p.PositionTitle
		v.AboutMe = p.AboutMe
		// Phone: present only when non-empty. The service's
		// LeadProjection() zeroes Phone for non-self reads
		// unless the subject opted in via
		// PhoneVisibleToLead=true. We omit the JSON field
		// entirely on empty so the response never carries a
		// literal "phone":"" oracle.
		if p.Phone != "" {
			v.Phone = p.Phone
		}
		// PhoneVisibleToLead is private metadata about the
		// subject's disclosure preference. Surface it only on
		// self-reads (Editable=true), so the contractor's UI
		// can render the toggle but a lead never sees its
		// state.
		if p.Editable {
			vb := p.PhoneVisibleToLead
			v.PhoneVisibleToLead = &vb
			// TeamName is meaningful only on self-reads.
			// A lead reading a contractor's bio shouldn't see
			// the contractor's team_name (contractors don't
			// have one in v1 anyway). The self-read carries
			// the field so the editor can show + edit it.
			if p.TeamName != "" {
				v.TeamName = p.TeamName
			}
		}
		if p.HireDate != nil {
			s := p.HireDate.Format("2006-01-02")
			v.HireDate = s
		}
		v.UpdatedAt = formatTime(p.UpdatedAt)
	}
	return v
}
