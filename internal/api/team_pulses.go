package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/team"
)

// team_pulses.go — M5.1 slice E HTTP handlers.
//
// Two endpoints registered in server.go's apiMux:
//   * POST /api/teams/{teamId}/pulses    — lead-only bulk send
//   * GET  /api/pulse/templates          — UI dropdown source
//
// The bulk-send is the load-bearing endpoint; the templates list
// is a small read surface so the team page can populate its modal
// without a follow-up roundtrip.

// ----- POST /api/teams/{teamId}/pulses -----

type bulkPulseRequest struct {
	Scope        string   `json:"scope"`                  // one | selected | all
	RecipientIDs []string `json:"recipientIds,omitempty"` // one: 1 element; selected: ≥1; all: ignored
	TemplateID   string   `json:"templateId"`
	EventLabel   string   `json:"eventLabel,omitempty"`
	EventDate    string   `json:"eventDate,omitempty"` // YYYY-MM-DD
}

type bulkPulseResponse struct {
	BatchID string                  `json:"batchId"`
	Sent    []bulkPulseSentEntry    `json:"sent"`
	Failed  []bulkPulseFailedEntry  `json:"failed"`
}

type bulkPulseSentEntry struct {
	PersonID     string `json:"personId"`
	InvitationID string `json:"invitationId"`
	// PreviewURL is non-empty ONLY in non-production with a
	// preview-capable mailer. Mirrors the single-send /api/pulse/
	// invitations surface — the production path never sees it.
	PreviewURL string `json:"previewUrl,omitempty"`
}

type bulkPulseFailedEntry struct {
	PersonID string `json:"personId"`
	Reason   string `json:"reason"`
	Message  string `json:"message,omitempty"`
}

func (s *Server) handleBulkSendPulses(w http.ResponseWriter, r *http.Request) {
	if s.pulseInvite == nil {
		writeServerError(w, errors.New("pulse: invite service not configured"))
		return
	}
	actor, _ := actorFromContext(r.Context())

	teamID, err := uuid.Parse(r.PathValue("teamId"))
	if err != nil {
		writeNotFound(w)
		return
	}
	// Auth check: actor MUST be the lead of teamID. In v1 the
	// team identity is the lead's person_id (A1). Cross-team /
	// non-lead actors collapse to uniform 404 — never confirm
	// teamId exists.
	if actor.PersonID != teamID {
		writeNotFound(w)
		return
	}

	var req bulkPulseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeInvalidInput(w, "Body is not valid JSON.")
		return
	}

	templateID, err := uuid.Parse(strings.TrimSpace(req.TemplateID))
	if err != nil {
		writeInvalidInput(w, "templateId must be a UUID.")
		return
	}

	recipients := make([]uuid.UUID, 0, len(req.RecipientIDs))
	for _, raw := range req.RecipientIDs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		id, err := uuid.Parse(raw)
		if err != nil {
			writeInvalidInput(w, "recipientIds entries must be UUIDs.")
			return
		}
		recipients = append(recipients, id)
	}

	var eventDate time.Time
	if d := strings.TrimSpace(req.EventDate); d != "" {
		parsed, err := time.Parse("2006-01-02", d)
		if err != nil {
			writeInvalidInput(w, "eventDate must be YYYY-MM-DD.")
			return
		}
		eventDate = parsed
	}

	scope := team.BulkPulseScope(strings.TrimSpace(req.Scope))
	switch scope {
	case team.BulkScopeOne, team.BulkScopeSelected, team.BulkScopeAll:
		// ok
	default:
		writeInvalidInput(w, "scope must be one of: one, selected, all.")
		return
	}

	// Mint the batch id from a fresh uuid. We don't use the HTTP
	// request_id from the request log middleware because that's
	// purely operational — the audit-layer batch identifier is a
	// distinct id space (design §7.3) and we want it returned
	// verbatim in the response.
	batchID := uuid.New()

	// Toggle the invite service's preview gate per the production
	// check. The handler mutates the field once; the per-recipient
	// loop reads it on each iteration. The handler resets the
	// service to the gate value on every call so a prior call
	// can't leave it stuck open.
	s.pulseInvite.AllowPreviewURL = s.pulsePreviewURLAllowed()

	res, err := team.BulkSendPulses(r.Context(), s.pool, s.pulseInvite, team.BulkSendPulsesInput{
		ActorID:      actor.PersonID,
		TeamID:       teamID,
		RequestID:    batchID,
		Scope:        scope,
		RecipientIDs: recipients,
		TemplateID:   templateID,
		EventLabel:   strings.TrimSpace(req.EventLabel),
		EventDate:    eventDate,
	})
	if err != nil {
		switch {
		case errors.Is(err, team.ErrUniformNotFound):
			writeNotFound(w)
		case errors.Is(err, team.ErrBulkInvalidInput):
			writeInvalidInput(w, strings.TrimPrefix(err.Error(), "team: bulk pulse invalid input: "))
		case errors.Is(err, team.ErrInvalidInput):
			writeInvalidInput(w, strings.TrimPrefix(err.Error(), "team: invalid input: "))
		default:
			writeServerError(w, err)
		}
		return
	}

	out := bulkPulseResponse{
		BatchID: res.BatchID.String(),
		Sent:    make([]bulkPulseSentEntry, 0, len(res.Sent)),
		Failed:  make([]bulkPulseFailedEntry, 0, len(res.Failed)),
	}
	includePreview := s.pulsePreviewURLAllowed()
	for _, r := range res.Sent {
		entry := bulkPulseSentEntry{
			PersonID:     r.PersonID.String(),
			InvitationID: r.InvitationID.String(),
		}
		if includePreview && r.PreviewURL != "" {
			entry.PreviewURL = r.PreviewURL
		}
		out.Sent = append(out.Sent, entry)
	}
	for _, r := range res.Failed {
		out.Failed = append(out.Failed, bulkPulseFailedEntry{
			PersonID: r.PersonID.String(),
			Reason:   r.Reason,
			Message:  r.Message,
		})
	}

	// Operational log line. Counts only — no raw tokens, no
	// per-recipient detail. The request-id is the bulk batch id.
	slog.Info("bulk_pulse_send",
		"actor_id", actor.PersonID.String(),
		"team_id", teamID.String(),
		"batch_id", out.BatchID,
		"template_id", templateID.String(),
		"scope", string(scope),
		"sent", len(out.Sent),
		"failed", len(out.Failed),
		"preview_url_returned", includePreview,
		"env", s.env,
	)
	writeJSON(w, http.StatusOK, out)
}

// ----- GET /api/pulse/templates -----
//
// Read-only list of active pulse templates the lead may send.
// Surfaces the cadence so the UI knows when to show the event
// label/date fields. The pulse_questions are NOT included — the
// contractor render path is the only place they need to surface.

type pulseTemplateJSON struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Cadence string `json:"cadence"`
	Version int    `json:"version"`
}

type listPulseTemplatesResponse struct {
	Templates []pulseTemplateJSON `json:"templates"`
}

func (s *Server) handleListPulseTemplates(w http.ResponseWriter, r *http.Request) {
	rows, err := s.pool.Query(r.Context(), `
		SELECT id, name, cadence::text, version
		  FROM pulse_templates
		 WHERE active = true
		 ORDER BY name`)
	if err != nil {
		writeServerError(w, err)
		return
	}
	defer rows.Close()
	out := listPulseTemplatesResponse{Templates: []pulseTemplateJSON{}}
	for rows.Next() {
		var t pulseTemplateJSON
		if err := rows.Scan(&t.ID, &t.Name, &t.Cadence, &t.Version); err != nil {
			writeServerError(w, err)
			return
		}
		out.Templates = append(out.Templates, t)
	}
	writeJSON(w, http.StatusOK, out)
}
