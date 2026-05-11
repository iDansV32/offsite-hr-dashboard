package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/coaching"
)

// handleAttachSource attaches a source to a coaching note. Author-only;
// non-authors get a uniform 404 from the service layer (RLS guards it
// at the DB layer too). Same CSRF + rate-limit chain as every other
// /api/* write.
//
// Body shape (validated server-side):
//
//	{ kind: "link"|"excerpt"|"observation",
//	  label?: string,
//	  url?:   string,    // required for kind=link
//	  body?:  string }   // required for excerpt/observation
func (s *Server) handleAttachSource(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	entryID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	var req attachSourceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeInvalidInput(w, "Body is not valid JSON.")
		return
	}
	kind := coaching.SourceKind(req.Kind)
	if kind != coaching.SourceKindLink &&
		kind != coaching.SourceKindExcerpt &&
		kind != coaching.SourceKindObservation {
		writeInvalidInput(w, "kind must be link, excerpt, or observation.")
		return
	}

	res, err := coaching.AttachSource(r.Context(), s.pool, coaching.AttachSourceParams{
		ActorID:         actor.PersonID,
		TimelineEntryID: entryID,
		RequestID:       uuid.New(),
		Kind:            kind,
		Label:           req.Label,
		URL:             req.URL,
		Body:            req.Body,
		EncryptionKey:   s.encryptionKey,
	})
	if err != nil {
		if errors.Is(err, coaching.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		if errors.Is(err, coaching.ErrSourceInvalidKind) {
			writeInvalidInput(w, err.Error())
			return
		}
		writeServerError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, attachSourceResponse{
		ID:   res.SourceID.String(),
		Kind: req.Kind,
	})
}

// handleReadSource serves the source detail panel. Always audited
// via coaching.ReadSource (source_view). Response shape:
//   - kind=link, not redacted: metadata only, NO url (use /open).
//   - excerpt/observation, not redacted: metadata + decrypted body.
//   - redacted: tombstone shape (no body, no url).
//
// Uniform 404 for any deny — including a lead reading a source on
// a note they don't have a grant on. The audit row lands either way
// (allow or deny) inside ReadSource.
func (s *Server) handleReadSource(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	sourceID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	res, err := coaching.ReadSource(r.Context(), s.pool, coaching.ReadSourceRequest{
		ActorID:       actor.PersonID,
		SourceID:      sourceID,
		RequestID:     uuid.New(),
		EncryptionKey: s.encryptionKey,
	})
	if err != nil {
		if errors.Is(err, coaching.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}

	out := sourceDetailResponse{
		ID:         res.ID.String(),
		Kind:       string(res.Kind),
		Label:      res.Label,
		AuthorName: res.AuthorName,
		CreatedAt:  formatTime(res.CreatedAt),
		Redacted:   res.Redacted,
	}
	if res.Redacted {
		if !res.RedactedAt.IsZero() {
			out.RedactedAt = formatTime(res.RedactedAt)
		}
		out.RedactedByName = res.RedactedByName
		out.RedactedReason = res.RedactedReason
	} else if res.Kind == coaching.SourceKindExcerpt || res.Kind == coaching.SourceKindObservation {
		out.Body = res.Body
	}
	// For link kind we deliberately do NOT include res.URL on this
	// endpoint. The /open path is the only way to reach the URL,
	// and it audits + 302s in one motion so the URL never lands in
	// a cached JSON response.
	writeJSON(w, http.StatusOK, out)
}

// handleRedactSource is the unilateral policy_owner redaction
// surface. CSRF + rate-limit inherit from the /api/* chain;
// role check + auth-active + already-redacted guard live inside
// coaching.RedactSource. Audit row lands as record_type='source'
// with outcome='redacted'.
//
// Lead, contractor, and "source already redacted" all collapse to
// a uniform 404 from the service layer — no oracle for the deny
// reason.
func (s *Server) handleRedactSource(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	sourceID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	var req redactSourceRequest
	// Body is optional. Decode best-effort; an empty/invalid body
	// just means no reason was supplied.
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}

	res, err := coaching.RedactSource(r.Context(), s.pool, coaching.RedactSourceParams{
		ActorID:   actor.PersonID,
		SourceID:  sourceID,
		RequestID: uuid.New(),
		Reason:    req.Reason,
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
	writeJSON(w, http.StatusOK, redactSourceResponse{Outcome: "redacted"})
}

// handleOpenSource is the audited redirect for kind=link. Auth +
// audit fire BEFORE the 302 so unauthorized actors see a uniform 404
// and never learn the URL.
//
// Non-link sources, redacted links, and any deny path all return 404
// — including the deny is part of the contract: 404 is the only
// shape any non-allowed access surface produces.
//
// Cache-Control: no-store on the response so a browser doesn't skip
// the audit on a subsequent navigation. Without it, the 302's
// Location could be cached and re-used silently.
func (s *Server) handleOpenSource(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	sourceID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	res, err := coaching.ReadSource(r.Context(), s.pool, coaching.ReadSourceRequest{
		ActorID:       actor.PersonID,
		SourceID:      sourceID,
		RequestID:     uuid.New(),
		EncryptionKey: s.encryptionKey,
	})
	if err != nil {
		if errors.Is(err, coaching.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	if res.Kind != coaching.SourceKindLink {
		// /open is link-only. Don't reveal that the source exists in
		// a different kind — uniform 404.
		writeNotFound(w)
		return
	}
	if res.Redacted {
		// Redacted link tombstone — never redirect to the (still-
		// stored) URL. Uniform 404 matches every other deny shape.
		writeNotFound(w)
		return
	}
	if res.URL == "" {
		// Shouldn't happen for allow + link + not-redacted, but
		// fail closed.
		writeNotFound(w)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, res.URL, http.StatusFound)
}
