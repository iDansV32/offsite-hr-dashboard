package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"offsite.com/hr-dashboard/internal/auth"
	"offsite.com/hr-dashboard/internal/coaching"
)

// handleMe returns the current actor's display name + role + devAuth
// flag. Always 200 because the middleware would have refused already
// if there was no actor.
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	writeJSON(w, http.StatusOK, meResponse{
		PersonID:    actor.PersonID.String(),
		DisplayName: actor.DisplayName,
		Role:        actor.Role,
		Email:       actor.Email,
		// DevAuth is true when the actor was resolved from the
		// X-Dev-Actor-Id header instead of a real session row. The
		// dev-auth path leaves SessionID at zero.
		DevAuth:   actor.SessionID == uuid.Nil,
		CSRFToken: actor.CSRFToken,
	})
}

// handleListContractors returns the contractors the actor leads, split
// into active and past stewardship. Active = relationships.ended_at IS
// NULL; past = ended_at IS NOT NULL. Reads via the migration role for
// now since relationships have no per-record audit story — the
// "knowing who is on your roster" surface is metadata-only.
//
// This intentionally bypasses the per-record audited read path because
// contractor identity + relationship range is operational metadata, not
// HR content. Note bodies still go through ReadCoachingNote.
func (s *Server) handleListContractors(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	// Sort by started_at ASC so the longest-tenured relationship sits
	// at the top — that's typically the lead's most context-laden
	// contractor and the natural focus on initial load.
	rows, err := s.pool.Query(r.Context(), `
		SELECT p.id, p.display_name, r.started_at, r.ended_at
		FROM relationships r
		JOIN people p ON p.id = r.contractor_id
		WHERE r.lead_id = $1 AND r.redacted_at IS NULL
		ORDER BY r.started_at ASC`, actor.PersonID)
	if err != nil {
		writeServerError(w, err)
		return
	}
	defer rows.Close()

	resp := contractorsResponse{Active: []contractorSummary{}, Past: []contractorSummary{}}
	for rows.Next() {
		var (
			id          uuid.UUID
			displayName string
			startedAt   time.Time
			endedAt     *time.Time
		)
		if err := rows.Scan(&id, &displayName, &startedAt, &endedAt); err != nil {
			writeServerError(w, err)
			return
		}
		c := contractorSummary{
			ID:                id.String(),
			DisplayName:       displayName,
			RelationshipSince: formatTime(startedAt),
		}
		if endedAt != nil {
			s := formatTime(*endedAt)
			c.RelationshipEnded = &s
			resp.Past = append(resp.Past, c)
		} else {
			resp.Active = append(resp.Active, c)
		}
	}
	if err := rows.Err(); err != nil {
		writeServerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleTimeline returns the contractor profile + the timeline of notes
// the actor has visibility on. Each note body is fetched via
// coaching.ReadCoachingNote, which means each render emits one
// authorization + one delivery audit row per note. No bulk SQL shortcut
// that decrypts bodies directly.
//
// Pending redaction state is batched via ListPendingRedactionRequests,
// then merged into each note by ID. Pending state is metadata about a
// note's lifecycle, not its content, so a single batched fetch is fine.
func (s *Server) handleTimeline(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	contractorID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	// Verify the actor leads this contractor (active or past). If not,
	// uniform 404 — same shape as if the contractor didn't exist.
	contractor, ok, err := s.loadContractorForLead(r.Context(), actor.PersonID, contractorID)
	if err != nil {
		writeServerError(w, err)
		return
	}
	if !ok {
		writeNotFound(w)
		return
	}

	// List timeline entry IDs visible to the actor. RLS on
	// timeline_entries (grant-based) filters this naturally.
	entryIDs, err := s.listVisibleEntryIDs(r.Context(), actor, contractorID)
	if err != nil {
		writeServerError(w, err)
		return
	}

	// Per-note audited reads. Each call produces its own authorization
	// + delivery audit rows. For typical timeline sizes (< 50 notes
	// per contractor) this is acceptable; future optimization could
	// batch the audit writes into a single tx.
	notes := make([]timelineNote, 0, len(entryIDs))
	for _, entryID := range entryIDs {
		n, err := s.fetchNote(r.Context(), actor, entryID)
		if err != nil {
			// Individual note read failure is logged but doesn't fail
			// the whole timeline. In v0.5 the missing note just doesn't
			// appear; production would want an error placeholder card.
			slog.Warn("api: fetchNote failed", "entry_id", entryID, "err", err)
			continue
		}
		notes = append(notes, n)
	}

	// Batch pending redaction state. Bypasses per-record audit for
	// pending status; see internal/coaching/pending.go for the
	// rationale.
	pending, err := coaching.ListPendingRedactionRequests(r.Context(), s.pool, actor.PersonID, entryIDs)
	if err != nil {
		writeServerError(w, err)
		return
	}
	for i, n := range notes {
		entryUUID, _ := uuid.Parse(n.ID)
		if p, ok := pending[entryUUID]; ok {
			// Look up requester display name for UI render.
			var requesterName string
			err := s.pool.QueryRow(r.Context(),
				`SELECT display_name FROM people WHERE id = $1`, p.RequestedBy,
			).Scan(&requesterName)
			if err != nil {
				// Fall back to a generic label rather than failing the
				// whole timeline.
				requesterName = "(unknown)"
			}
			notes[i].PendingRedaction = &pendingRedactionInfo{
				ReasonCategory:  p.ReasonCategory,
				RequestedAt:     formatTime(p.RequestedAt),
				RequestedByName: requesterName,
			}
		}
	}

	// Sources attached to each note. Metadata only — body and URL
	// surface only through the audited /api/sources/{id} and
	// /api/sources/{id}/open endpoints, not on this list.
	for i, n := range notes {
		entryUUID, _ := uuid.Parse(n.ID)
		srcs, err := coaching.ListSourcesForEntry(r.Context(), s.pool, actor.PersonID, entryUUID, "timeline_view")
		if err != nil {
			// Per-note listing failure shouldn't fail the whole timeline.
			slog.Warn("api: ListSourcesForEntry failed", "entry_id", entryUUID, "err", err)
			continue
		}
		items := make([]sourceListItem, 0, len(srcs))
		for _, src := range srcs {
			items = append(items, sourceListItem{
				ID:         src.ID.String(),
				Kind:       string(src.Kind),
				Label:      src.Label,
				AuthorName: src.AuthorName,
				CreatedAt:  formatTime(src.CreatedAt),
				Redacted:   src.Redacted,
			})
		}
		notes[i].Sources = items
	}

	canWrite, err := s.contractorCanWrite(r.Context(), actor.PersonID, contractorID)
	if err != nil {
		writeServerError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, timelineResponse{
		Contractor: *contractor,
		Notes:      notes,
		CanWrite:   canWrite,
	})
}

// contractorCanWrite reports whether the actor can currently write a
// new coaching note about the contractor: the relationship must be
// active AND the contractor's manual_coaching_note consent must be
// active. Mirrors the gates inside coaching.WriteManualCoachingNote's
// decider so the UI's blocked-composer state matches what the API
// would actually deny.
func (s *Server) contractorCanWrite(ctx context.Context, actorID, contractorID uuid.UUID) (bool, error) {
	var canWrite bool
	err := s.pool.QueryRow(ctx, `
		SELECT
			EXISTS (
				SELECT 1 FROM relationships
				WHERE lead_id = $1 AND contractor_id = $2
				  AND ended_at IS NULL AND redacted_at IS NULL
			)
			AND
			EXISTS (
				SELECT 1 FROM consents
				WHERE person_id = $2 AND purpose_name = 'manual_coaching_note'
				  AND revoked_at IS NULL AND redacted_at IS NULL
			)`, actorID, contractorID).Scan(&canWrite)
	if err != nil {
		return false, fmt.Errorf("contractor canWrite check: %w", err)
	}
	return canWrite, nil
}

// handleCreateNote creates a coaching note (or correction). Body, kind,
// subject_id from JSON; actor + request_id + purpose + encryption key
// from server context.
func (s *Server) handleCreateNote(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	var req createNoteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeInvalidInput(w, "Body is not valid JSON.")
		return
	}
	subjectID, err := uuid.Parse(req.SubjectID)
	if err != nil {
		writeInvalidInput(w, "subjectId must be a UUID.")
		return
	}
	if req.Kind != "shared" && req.Kind != "private" {
		writeInvalidInput(w, "kind must be 'shared' or 'private'.")
		return
	}
	if req.Body == "" {
		writeInvalidInput(w, "body required.")
		return
	}

	writeReq := coaching.WriteRequest{
		ActorID:       actor.PersonID,
		SubjectID:     subjectID,
		RequestID:     uuid.New(),
		Body:          req.Body,
		Kind:          req.Kind,
		EncryptionKey: s.encryptionKey,
	}
	if req.CorrectsID != "" {
		cid, err := uuid.Parse(req.CorrectsID)
		if err != nil {
			writeInvalidInput(w, "correctsId must be a UUID.")
			return
		}
		writeReq.CorrectsID = cid
	}

	res, err := coaching.WriteManualCoachingNote(r.Context(), s.pool, writeReq)
	if err != nil {
		if errors.Is(err, coaching.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}

	writeJSON(w, http.StatusCreated, createNoteResponse{
		ID:         res.RecordID.String(),
		CreatedAt:  formatTime(time.Now()),
		Kind:       req.Kind,
		AuthorName: actor.DisplayName,
	})
}

// handleRequestRedaction submits a redaction request on a note.
func (s *Server) handleRequestRedaction(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	recordID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	var req requestRedactionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeInvalidInput(w, "Body is not valid JSON.")
		return
	}
	if req.ReasonCategory == "" {
		writeInvalidInput(w, "reasonCategory required.")
		return
	}

	res, err := coaching.RequestRedaction(r.Context(), s.pool, coaching.RequestRedactionRequest{
		ActorID:        actor.PersonID,
		RecordID:       recordID,
		RequestID:      uuid.New(),
		ReasonCategory: req.ReasonCategory,
		Justification:  req.Justification,
		EncryptionKey:  s.encryptionKey,
	})
	if err != nil {
		if errors.Is(err, coaching.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}

	writeJSON(w, http.StatusCreated, requestRedactionResponse{
		ID:             res.RedactionRequestID.String(),
		ReasonCategory: req.ReasonCategory,
		RequestedAt:    formatTime(time.Now()),
	})
}

// ---- helpers ----

// loadContractorForLead returns the contractor summary if the actor
// leads them (active or past). Returns (nil, false, nil) when no such
// relationship exists — the handler maps that to a uniform 404 so the
// response shape doesn't distinguish "contractor doesn't exist" from
// "you don't lead them."
func (s *Server) loadContractorForLead(
	ctx context.Context,
	actorID, contractorID uuid.UUID,
) (*contractorSummary, bool, error) {
	var (
		displayName string
		startedAt   time.Time
		endedAt     *time.Time
	)
	err := s.pool.QueryRow(ctx, `
		SELECT p.display_name, r.started_at, r.ended_at
		FROM relationships r
		JOIN people p ON p.id = r.contractor_id
		WHERE r.lead_id = $1 AND r.contractor_id = $2 AND r.redacted_at IS NULL
		ORDER BY r.started_at DESC
		LIMIT 1`, actorID, contractorID,
	).Scan(&displayName, &startedAt, &endedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	c := &contractorSummary{
		ID:                contractorID.String(),
		DisplayName:       displayName,
		RelationshipSince: formatTime(startedAt),
	}
	if endedAt != nil {
		s := formatTime(*endedAt)
		c.RelationshipEnded = &s
	}
	return c, true, nil
}

// listVisibleEntryIDs returns the timeline entry IDs the actor has a
// grant on for the given subject. RLS filters by grant; the join
// against grants makes the visibility explicit so the SELECT can use
// indexes effectively.
func (s *Server) listVisibleEntryIDs(
	ctx context.Context,
	actor auth.SessionActor,
	contractorID uuid.UUID,
) ([]uuid.UUID, error) {
	// Bind actor context so RLS sees the right actor for the grants
	// subquery.
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, kv := range []struct{ name, value string }{
		{"app.actor_id", actor.PersonID.String()},
		{"app.purpose", "timeline_view"},
		{"app.request_id", uuid.New().String()},
	} {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", kv.name, kv.value); err != nil {
			return nil, err
		}
	}

	rows, err := tx.Query(ctx, `
		SELECT te.id
		FROM timeline_entries te
		WHERE te.subject_person_id = $1
		ORDER BY te.created_at ASC`, contractorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// fetchNote runs the audited ReadCoachingNote and shapes the result
// for the timeline response. After step 7.5, ReadCoachingNote returns
// envelope metadata alongside the body, so no second query is needed
// here — one audited read produces everything the UI renders.
func (s *Server) fetchNote(
	ctx context.Context,
	actor auth.SessionActor,
	entryID uuid.UUID,
) (timelineNote, error) {
	res, err := coaching.ReadCoachingNote(ctx, s.pool, coaching.ReadRequest{
		ActorID:       actor.PersonID,
		RecordID:      entryID,
		RequestID:     uuid.New(),
		EncryptionKey: s.encryptionKey,
	})
	if err != nil {
		// Both ErrUniformNotFound and unexpected errors land here.
		// The caller (handleTimeline) skips the note and logs.
		return timelineNote{}, err
	}

	note := timelineNote{
		ID:         entryID.String(),
		Kind:       res.Kind,
		AuthorName: res.AuthorName,
		CreatedAt:  formatTime(res.CreatedAt),
		Redacted:   res.Redacted,
	}
	if !res.Redacted {
		note.Body = res.Body
	}
	if res.CorrectsID != uuid.Nil {
		c := res.CorrectsID.String()
		note.CorrectsID = &c
	}
	if res.Redacted {
		if !res.RedactedAt.IsZero() {
			note.RedactedAt = formatTime(res.RedactedAt)
		}
		note.RedactedByName = res.RedactedByName
		note.RedactedReasonCategory = res.RedactedReasonCategory
	}
	return note, nil
}
