package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/coaching"
)

// handleListRedactionQueue serves the policy-owner queue view.
// Lead actors and any other role get a uniform 404 — same shape as
// every other access denial, so the queue can't be discovered by
// probing.
//
// No per-record audit on the list itself: each entry is metadata
// (no body, no justification, no decryption). Per-record audit lives
// on the detail and approve/reject paths.
func (s *Server) handleListRedactionQueue(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	if actor.Role != "policy_owner" {
		writeNotFound(w)
		return
	}

	pending, err := coaching.ListPendingForReview(r.Context(), s.pool, actor.PersonID)
	if err != nil {
		writeServerError(w, err)
		return
	}

	items := make([]redactionQueueItem, 0, len(pending))
	for _, p := range pending {
		items = append(items, redactionQueueItem{
			ID:             p.RequestID.String(),
			NoteID:         p.TimelineEntryID.String(),
			NoteCreatedAt:  formatTime(p.NoteCreatedAt),
			NoteKind:       p.NoteKind,
			AuthorName:     p.AuthorName,
			SubjectName:    p.SubjectName,
			RequesterName:  p.RequesterName,
			RequestedAt:    formatTime(p.RequestedAt),
			ReasonCategory: p.ReasonCategory,
		})
	}
	writeJSON(w, http.StatusOK, redactionQueueResponse{Pending: items})
}

// handleListResolvedRedactionQueue serves the policy-owner history
// view: every redaction request that has been resolved (approved or
// rejected), most-recently-resolved first. Read-only — no
// per-item action endpoints exist for resolved items. Body and
// justification are deliberately absent.
//
// Lead actors and other roles get a uniform 404, same as the pending
// queue, so the surface is invisible to non-policy_owners.
func (s *Server) handleListResolvedRedactionQueue(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	if actor.Role != "policy_owner" {
		writeNotFound(w)
		return
	}

	resolved, err := coaching.ListResolvedForReview(r.Context(), s.pool, actor.PersonID)
	if err != nil {
		writeServerError(w, err)
		return
	}

	items := make([]resolvedQueueItem, 0, len(resolved))
	for _, p := range resolved {
		items = append(items, resolvedQueueItem{
			ID:                 p.RequestID.String(),
			SubjectName:        p.SubjectName,
			AuthorName:         p.AuthorName,
			RequesterName:      p.RequesterName,
			RequestedAt:        formatTime(p.RequestedAt),
			ReasonCategory:     p.ReasonCategory,
			ResolverName:       p.ResolverName,
			ResolvedAt:         formatTime(p.ResolvedAt),
			Outcome:            p.Outcome,
			ResolutionCategory: p.ResolutionCategory,
		})
	}
	writeJSON(w, http.StatusOK, resolvedQueueResponse{Resolved: items})
}

// handleRedactionQueueDetail serves the audited read of one queue
// item: decrypted note body + decrypted justification + envelope. A
// single audit row lands per call (record_type=coaching_note,
// purpose=note_redact).
func (s *Server) handleRedactionQueueDetail(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	if actor.Role != "policy_owner" {
		writeNotFound(w)
		return
	}

	requestID, err := uuid.Parse(r.PathValue("requestId"))
	if err != nil {
		writeNotFound(w)
		return
	}

	res, err := coaching.ReadForRedactionReview(r.Context(), s.pool, coaching.ReadForReviewRequest{
		ActorID:            actor.PersonID,
		RequestID:          uuid.New(),
		RedactionRequestID: requestID,
		EncryptionKey:      s.encryptionKey,
	})
	if err != nil {
		if errors.Is(err, coaching.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}

	// Sources attached to the note under review. Metadata only.
	// Listed under purpose=note_redact since this read is part of
	// the policy_owner's review of the note.
	sources, srcErr := coaching.ListSourcesForEntry(r.Context(), s.pool,
		actor.PersonID, res.TimelineEntryID, "note_redact")
	if srcErr != nil {
		// Non-fatal: the queue detail still renders without source
		// chips. Log + continue rather than fail the review surface.
		slog.Warn("api: ListSourcesForEntry failed for queue detail",
			"entry_id", res.TimelineEntryID, "err", srcErr)
	}
	srcItems := make([]sourceListItem, 0, len(sources))
	for _, src := range sources {
		srcItems = append(srcItems, sourceListItem{
			ID:         src.ID.String(),
			Kind:       string(src.Kind),
			Label:      src.Label,
			AuthorName: src.AuthorName,
			CreatedAt:  formatTime(src.CreatedAt),
			Redacted:   src.Redacted,
		})
	}

	writeJSON(w, http.StatusOK, redactionQueueDetailResponse{
		Sources: srcItems,
		Item: redactionQueueItem{
			ID:             res.RequestID.String(),
			NoteID:         res.TimelineEntryID.String(),
			NoteCreatedAt:  formatTime(res.NoteCreatedAt),
			NoteKind:       res.NoteKind,
			AuthorName:     res.AuthorName,
			SubjectName:    res.SubjectName,
			RequesterName:  res.RequesterName,
			RequestedAt:    formatTime(res.RequestedAt),
			ReasonCategory: res.ReasonCategory,
		},
		Body:          res.Body,
		Justification: res.Justification,
	})
}

// handleApproveRedaction approves a queue item: routes through
// coaching.RedactCoachingNote with the redaction_request_id set, so
// the note tombstones AND the resolution row lands in the same
// transaction. The note's subject is discovered server-side by the
// decider.
//
// Body requires resolutionCategory (must be one of the
// resolution_category enum values); notes is optional and is
// encrypted at rest if present.
func (s *Server) handleApproveRedaction(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	if actor.Role != "policy_owner" {
		writeNotFound(w)
		return
	}

	redReqID, err := uuid.Parse(r.PathValue("requestId"))
	if err != nil {
		writeNotFound(w)
		return
	}

	req, ok := decodeResolutionRequest(w, r)
	if !ok {
		return
	}

	// We need the underlying timeline_entry_id to pass to
	// RedactCoachingNote. Resolve it via a quick lookup using the
	// policy_owner-purpose SELECT on redaction_requests.
	entryID, err := s.resolvePendingNoteID(r.Context(), actor.PersonID, redReqID)
	if err != nil {
		// Either not pending or not visible — both shapes 404.
		writeNotFound(w)
		return
	}

	res, err := coaching.RedactCoachingNote(r.Context(), s.pool, coaching.RedactRequest{
		ActorID:            actor.PersonID,
		RecordID:           entryID,
		RequestID:          uuid.New(),
		Reason:             req.ResolutionCategory,
		RedactionRequestID: redReqID,
		ResolutionCategory: req.ResolutionCategory,
		ResolutionNotes:    req.Notes,
		EncryptionKey:      s.encryptionKey,
	})
	if err != nil {
		if errors.Is(err, coaching.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	_ = res
	writeJSON(w, http.StatusOK, approveOrRejectResponse{
		Outcome: "approved",
	})
}

// handleRejectRedaction rejects a queue item: writes a resolution row
// with outcome='rejected'. The underlying note is unchanged; the
// queue stops surfacing it because the request is no longer pending.
//
// Body requires resolutionCategory; notes is optional and encrypted
// at rest.
func (s *Server) handleRejectRedaction(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())
	if actor.Role != "policy_owner" {
		writeNotFound(w)
		return
	}

	redReqID, err := uuid.Parse(r.PathValue("requestId"))
	if err != nil {
		writeNotFound(w)
		return
	}

	req, ok := decodeResolutionRequest(w, r)
	if !ok {
		return
	}

	res, err := coaching.RejectRedactionRequest(r.Context(), s.pool, coaching.RejectRedactionRequestParams{
		ActorID:            actor.PersonID,
		RequestID:          uuid.New(),
		RedactionRequestID: redReqID,
		Category:           req.ResolutionCategory,
		Notes:              req.Notes,
		EncryptionKey:      s.encryptionKey,
	})
	if err != nil {
		if errors.Is(err, coaching.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	_ = res
	writeJSON(w, http.StatusOK, approveOrRejectResponse{
		Outcome: "rejected",
	})
}

// decodeResolutionRequest parses an approve/reject body and validates
// resolutionCategory against the recognised set. On failure it writes
// the 400 response and returns ok=false so the caller bails. Shared
// between the two handlers so the validation message is identical.
func decodeResolutionRequest(w http.ResponseWriter, r *http.Request) (approveOrRejectRequest, bool) {
	var req approveOrRejectRequest
	// PR C: body is optional only in the sense that
	// resolutionCategory could come from elsewhere — but the
	// validator below requires it, so in practice every
	// caller sends a body. A body that IS present must be
	// valid JSON matching the schema.
	if err := decodeJSONOptional(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return req, false
	}
	if req.ResolutionCategory == "" {
		writeInvalidInput(w, "resolutionCategory is required.")
		return req, false
	}
	if !coaching.IsValidResolutionCategory(req.ResolutionCategory) {
		writeInvalidInput(w, "resolutionCategory must be one of: "+
			strings.Join(coaching.ResolutionCategories(), ", "))
		return req, false
	}
	return req, true
}

// resolvePendingNoteID fetches the timeline_entry_id behind a pending
// redaction request, using the policy_owner SELECT policy with
// purpose=note_redact. Returns ErrUniformNotFound semantically (via
// pgx.ErrNoRows) when not pending or not visible.
func (s *Server) resolvePendingNoteID(ctx context.Context, actorID, redReqID uuid.UUID) (uuid.UUID, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, kv := range []struct{ name, value string }{
		{"app.actor_id", actorID.String()},
		{"app.purpose", "note_redact"},
		{"app.request_id", uuid.New().String()},
	} {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", kv.name, kv.value); err != nil {
			return uuid.Nil, err
		}
	}
	var entryID uuid.UUID
	err = tx.QueryRow(ctx, `
		SELECT rr.timeline_entry_id
		FROM redaction_requests rr
		LEFT JOIN redaction_request_resolutions rrr ON rrr.request_id = rr.id
		JOIN timeline_entries te ON te.id = rr.timeline_entry_id
		WHERE rr.id = $1
		  AND rrr.id IS NULL
		  AND rr.redacted_at IS NULL
		  AND te.redacted_at IS NULL`, redReqID,
	).Scan(&entryID)
	if err != nil {
		return uuid.Nil, err
	}
	return entryID, nil
}
