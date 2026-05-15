package coaching

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
)

// PendingForReview is one queue entry the policy-owner surface lists.
// Deliberately omits both note body and justification — the queue is a
// triage view, not a content read. The detail endpoint
// (ReadForRedactionReview) is the audited path to either.
type PendingForReview struct {
	RequestID       uuid.UUID
	TimelineEntryID uuid.UUID
	NoteCreatedAt   time.Time
	NoteKind        string
	AuthorID        uuid.UUID
	AuthorName      string
	SubjectID       uuid.UUID
	SubjectName     string
	RequestedBy     uuid.UUID
	RequesterName   string
	RequestedAt     time.Time
	ReasonCategory  string
}

// ListPendingForReview returns the open redaction queue visible to the
// policy_owner actor. Authorization:
//   - Actor must be auth_active.
//   - Actor.role must be policy_owner.
//
// Both checks are short-circuited in code AND enforced at the DB layer
// by the redaction_requests SELECT policy (which gates on role +
// purpose='note_redact'). The application-level check provides the
// uniform-404 shape; the DB-level check is the safety net.
//
// No per-record audit: this is a list-level metadata view (no
// decryption, no body, no justification). The HTTP request log
// records that a policy_owner queried the queue. Per-record audit
// happens on the detail and approve/reject paths.
func ListPendingForReview(
	ctx context.Context,
	pool *pgxpool.Pool,
	actorID uuid.UUID,
) ([]PendingForReview, error) {
	if actorID == uuid.Nil {
		return nil, errors.New("coaching: ListPendingForReview requires actorID")
	}

	var out []PendingForReview
	err := runTx(ctx, pool, actorID, "note_redact", uuid.New(), func(tx pgx.Tx) error {
		if err := verifyPolicyOwner(ctx, tx, actorID); err != nil {
			return err
		}

		rows, err := tx.Query(ctx, `
			SELECT
			    rr.id, rr.timeline_entry_id,
			    te.created_at, cn.kind::text,
			    te.author_id, author.display_name,
			    te.subject_person_id, subject.display_name,
			    rr.requested_by, requester.display_name,
			    rr.requested_at, rr.reason_category::text
			FROM redaction_requests rr
			LEFT JOIN redaction_request_resolutions rrr ON rrr.request_id = rr.id
			JOIN timeline_entries te ON te.id = rr.timeline_entry_id
			JOIN coaching_notes cn   ON cn.timeline_entry_id = te.id
			JOIN people author       ON author.id = te.author_id
			JOIN people subject      ON subject.id = te.subject_person_id
			JOIN people requester    ON requester.id = rr.requested_by
			WHERE rrr.id IS NULL
			  AND rr.redacted_at IS NULL
			  AND te.redacted_at IS NULL
			ORDER BY rr.requested_at ASC`,
		)
		if err != nil {
			return fmt.Errorf("query queue: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var p PendingForReview
			if err := rows.Scan(
				&p.RequestID, &p.TimelineEntryID,
				&p.NoteCreatedAt, &p.NoteKind,
				&p.AuthorID, &p.AuthorName,
				&p.SubjectID, &p.SubjectName,
				&p.RequestedBy, &p.RequesterName,
				&p.RequestedAt, &p.ReasonCategory,
			); err != nil {
				return fmt.Errorf("scan: %w", err)
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ResolvedForReview is one entry in the policy-owner history list.
// Like PendingForReview, this is metadata-only — body, justification,
// and decrypted notes never appear here.
type ResolvedForReview struct {
	RequestID          uuid.UUID
	SubjectID          uuid.UUID
	SubjectName        string
	AuthorID           uuid.UUID
	AuthorName         string
	RequestedBy        uuid.UUID
	RequesterName      string
	RequestedAt        time.Time
	ReasonCategory     string // what the lead claimed when submitting
	ResolvedBy         uuid.UUID
	ResolverName       string
	ResolvedAt         time.Time
	Outcome            string // 'redacted' or 'rejected'
	ResolutionCategory string // policy_owner's classification of the decision
}

// ListResolvedForReview returns the resolved redaction requests
// visible to the policy_owner actor — the history view that pairs
// with the pending queue. Most-recently-resolved first.
//
// Authorization parallels ListPendingForReview: tx-scoped purpose
// note_redact + role check. Same metadata-only contract: no body, no
// justification.
//
// No per-record audit on the list itself; the HTTP request log is
// sufficient at the prototype stage. Future iteration: per-entry
// audit if a "policy_owner read history of request X" event ever
// becomes operationally meaningful.
func ListResolvedForReview(
	ctx context.Context,
	pool *pgxpool.Pool,
	actorID uuid.UUID,
) ([]ResolvedForReview, error) {
	if actorID == uuid.Nil {
		return nil, errors.New("coaching: ListResolvedForReview requires actorID")
	}

	var out []ResolvedForReview
	err := runTx(ctx, pool, actorID, "note_redact", uuid.New(), func(tx pgx.Tx) error {
		if err := verifyPolicyOwner(ctx, tx, actorID); err != nil {
			return err
		}

		// notes_encrypted is intentionally NOT selected — the list view
		// is metadata only. Detail-fetch / dedicated audit-export is
		// the future path for surfacing decrypted notes.
		rows, err := tx.Query(ctx, `
			SELECT
			    rr.id,
			    te.subject_person_id, subject.display_name,
			    te.author_id, author.display_name,
			    rr.requested_by, requester.display_name,
			    rr.requested_at, rr.reason_category::text,
			    rrr.resolved_by, resolver.display_name,
			    rrr.resolved_at, rrr.outcome::text,
			    rrr.resolution_category::text
			FROM redaction_request_resolutions rrr
			JOIN redaction_requests rr  ON rr.id = rrr.request_id
			JOIN timeline_entries te    ON te.id = rr.timeline_entry_id
			JOIN people subject         ON subject.id = te.subject_person_id
			JOIN people author          ON author.id = te.author_id
			JOIN people requester       ON requester.id = rr.requested_by
			JOIN people resolver        ON resolver.id = rrr.resolved_by
			ORDER BY rrr.resolved_at DESC`,
		)
		if err != nil {
			return fmt.Errorf("query resolved: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var r ResolvedForReview
			if err := rows.Scan(
				&r.RequestID,
				&r.SubjectID, &r.SubjectName,
				&r.AuthorID, &r.AuthorName,
				&r.RequestedBy, &r.RequesterName,
				&r.RequestedAt, &r.ReasonCategory,
				&r.ResolvedBy, &r.ResolverName,
				&r.ResolvedAt, &r.Outcome,
				&r.ResolutionCategory,
			); err != nil {
				return fmt.Errorf("scan: %w", err)
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReadForReviewRequest is the input to ReadForRedactionReview. The
// RequestID here is the OPERATIONAL audit request id (one per HTTP
// request); RedactionRequestID identifies which queue entry is being
// reviewed.
type ReadForReviewRequest struct {
	ActorID            uuid.UUID
	RequestID          uuid.UUID
	RedactionRequestID uuid.UUID
	EncryptionKey      string
}

// ReadForReviewResult carries the decrypted note + justification plus
// everything the queue list already exposed. Justification is
// surfaced ONLY here, never on the list. On deny the caller receives
// ErrUniformNotFound (so a lead probing for a queue item gets the
// same shape as a missing record).
type ReadForReviewResult struct {
	Decision audit.Decision
	Outcome  audit.Outcome

	PendingForReview
	Body          string
	Justification string // empty if the request had no justification
}

// reviewPayload is what the audited fetcher returns as a single
// payload. JSON-encoded so a single audit row covers the policy
// owner's read of both body and justification (they're inseparable
// for the review purpose).
type reviewPayload struct {
	Body          string `json:"body"`
	Justification string `json:"justification,omitempty"`
}

// ReadForRedactionReview is the audited body+justification read the
// policy_owner uses to decide. Authorization mirrors the redaction
// path. Audit lands as record_type=coaching_note, purpose=note_redact;
// the matching audit rows let a future review-audit surface answer
// "who decrypted which justification, when?".
func ReadForRedactionReview(
	ctx context.Context,
	pool *pgxpool.Pool,
	req ReadForReviewRequest,
) (*ReadForReviewResult, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}

	var (
		pending      PendingForReview
		justCipher   []byte
		foundPending bool
	)

	decide := func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) {
		var decision audit.Decision
		err := runTx(ctx, pool, req.ActorID, "note_redact", req.RequestID, func(tx pgx.Tx) error {
			if err := verifyPolicyOwner(ctx, tx, req.ActorID); err != nil {
				// verifyPolicyOwner returns the right uniform-not-found
				// signal already; surface as DenyPolicyReviewRequired.
				if errors.Is(err, ErrUniformNotFound) {
					decision = audit.DenyPolicyReviewRequired
					return nil
				}
				return err
			}

			err := tx.QueryRow(ctx, `
				SELECT
				    rr.id, rr.timeline_entry_id,
				    te.created_at, cn.kind::text,
				    te.author_id, author.display_name,
				    te.subject_person_id, subject.display_name,
				    rr.requested_by, requester.display_name,
				    rr.requested_at, rr.reason_category::text,
				    rr.justification
				FROM redaction_requests rr
				LEFT JOIN redaction_request_resolutions rrr ON rrr.request_id = rr.id
				JOIN timeline_entries te ON te.id = rr.timeline_entry_id
				JOIN coaching_notes cn   ON cn.timeline_entry_id = te.id
				JOIN people author       ON author.id = te.author_id
				JOIN people subject      ON subject.id = te.subject_person_id
				JOIN people requester    ON requester.id = rr.requested_by
				WHERE rr.id = $1
				  AND rrr.id IS NULL
				  AND rr.redacted_at IS NULL
				  AND te.redacted_at IS NULL`, req.RedactionRequestID,
			).Scan(
				&pending.RequestID, &pending.TimelineEntryID,
				&pending.NoteCreatedAt, &pending.NoteKind,
				&pending.AuthorID, &pending.AuthorName,
				&pending.SubjectID, &pending.SubjectName,
				&pending.RequestedBy, &pending.RequesterName,
				&pending.RequestedAt, &pending.ReasonCategory,
				&justCipher,
			)
			if errors.Is(err, pgx.ErrNoRows) {
				// Request doesn't exist, already resolved, or its note is
				// already redacted. All collapse to the same shape.
				decision = audit.DenyNoGrant
				return nil
			}
			if err != nil {
				return fmt.Errorf("load pending request: %w", err)
			}
			foundPending = true
			decision = audit.Allow
			return nil
		})
		if err != nil {
			return "", audit.DeciderExtras{}, err
		}
		extras := audit.DeciderExtras{}
		if pending.SubjectID != uuid.Nil {
			extras.SubjectID = pending.SubjectID
		}
		// Override RecordID so the audit rows point at the underlying
		// coaching-note timeline_entry, not the redaction_request id
		// that the API hands us. The two are 1:1, but the timeline
		// entry is the canonical "thing the actor read."
		if pending.TimelineEntryID != uuid.Nil {
			extras.RecordID = pending.TimelineEntryID
		}
		return decision, extras, nil
	}

	fetch := func(ctx context.Context) (audit.Outcome, []byte, error) {
		if !foundPending {
			return audit.Failed, nil, errors.New("coaching: review fetcher invoked without pending data")
		}
		var (
			body          string
			justification string
		)
		err := runTx(ctx, pool, req.ActorID, "note_redact", req.RequestID, func(tx pgx.Tx) error {
			if err := audit.BindCoachingKey(ctx, tx, req.EncryptionKey); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `
				SELECT pgp_sym_decrypt(body, current_setting('app.coaching_key'))
				FROM coaching_notes
				WHERE timeline_entry_id = $1`,
				pending.TimelineEntryID,
			).Scan(&body); err != nil {
				return fmt.Errorf("decrypt body: %w", err)
			}
			if len(justCipher) > 0 {
				if err := tx.QueryRow(ctx,
					`SELECT pgp_sym_decrypt($1::bytea, current_setting('app.coaching_key'))`,
					justCipher,
				).Scan(&justification); err != nil {
					return fmt.Errorf("decrypt justification: %w", err)
				}
			}
			return nil
		})
		if err != nil {
			return audit.Failed, nil, err
		}
		payload, err := json.Marshal(reviewPayload{Body: body, Justification: justification})
		if err != nil {
			return audit.Failed, nil, fmt.Errorf("encode payload: %w", err)
		}
		return audit.Delivered, payload, nil
	}

	// RecordID is a placeholder here — the decider replaces it with
	// the underlying timeline_entry_id via DeciderExtras before any
	// audit row is written. audit.ReadRequest requires a non-nil
	// RecordID at validate time, so we seed it with the
	// redaction-request id we already know.
	auditReq := audit.ReadRequest{
		ActorID:     req.ActorID,
		PurposeName: "note_redact",
		RequestID:   req.RequestID,
		RecordType:  "coaching_note",
		RecordID:    req.RedactionRequestID,
	}

	result, err := audit.ReadRecord(ctx, pool, auditReq, decide, fetch)
	if err != nil && result == nil {
		return nil, err
	}

	out := &ReadForReviewResult{
		Decision:         result.Decision,
		Outcome:          result.Outcome,
		PendingForReview: pending,
	}
	if !result.Decision.IsAllow() {
		return out, ErrUniformNotFound
	}
	var p reviewPayload
	if err := json.Unmarshal(result.Payload, &p); err != nil {
		return out, fmt.Errorf("decode review payload: %w", err)
	}
	out.Body = p.Body
	out.Justification = p.Justification
	return out, err
}

func (r ReadForReviewRequest) validate() error {
	if r.ActorID == uuid.Nil {
		return errors.New("coaching: ReadForReviewRequest.ActorID required")
	}
	if r.RequestID == uuid.Nil {
		return errors.New("coaching: ReadForReviewRequest.RequestID required")
	}
	if r.RedactionRequestID == uuid.Nil {
		return errors.New("coaching: ReadForReviewRequest.RedactionRequestID required")
	}
	if r.EncryptionKey == "" {
		return errors.New("coaching: ReadForReviewRequest.EncryptionKey required")
	}
	return nil
}

// RejectRedactionRequestParams is the input to RejectRedactionRequest.
//
// Category is required and must be one of the resolution_category
// enum values (validated server-side at the API boundary; the DB
// enum is the final guard). Notes is optional and is encrypted at
// rest with EncryptionKey when present.
type RejectRedactionRequestParams struct {
	ActorID            uuid.UUID
	RequestID          uuid.UUID
	RedactionRequestID uuid.UUID
	Category           string // required; one of the resolution_category enum values
	Notes              string // optional; will be encrypted at rest
	EncryptionKey      string // required when Notes != ""
}

// RejectResult carries the audit decision. On deny RejectionID is
// uuid.Nil and the caller receives ErrUniformNotFound.
type RejectResult struct {
	Decision     audit.Decision
	ResolutionID uuid.UUID
}

// RejectRedactionRequest closes a pending redaction request with
// outcome='rejected'. The UNIQUE constraint on
// redaction_request_resolutions.request_id is the DB-layer guard
// against double-resolution; the decider also checks pending status
// for a sharper error message.
//
// Audit: one write_attempts row with purpose=note_redact, outcome
// 'rejected_request' (on allow) or 'denied' (on deny). record_type =
// 'coaching_note', record_id = the underlying timeline_entry_id.
// subject_person_id = the note's subject.
func RejectRedactionRequest(
	ctx context.Context,
	pool *pgxpool.Pool,
	req RejectRedactionRequestParams,
) (*RejectResult, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}

	var (
		timelineEntryID uuid.UUID
		subjectID       uuid.UUID
		decision        audit.Decision
	)
	err := runTx(ctx, pool, req.ActorID, "note_redact", req.RequestID, func(tx pgx.Tx) error {
		if err := verifyPolicyOwner(ctx, tx, req.ActorID); err != nil {
			if errors.Is(err, ErrUniformNotFound) {
				decision = audit.DenyPolicyReviewRequired
				return nil
			}
			return err
		}

		var requestedBy uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT te.id, te.subject_person_id, rr.requested_by
			FROM redaction_requests rr
			LEFT JOIN redaction_request_resolutions rrr ON rrr.request_id = rr.id
			JOIN timeline_entries te ON te.id = rr.timeline_entry_id
			WHERE rr.id = $1
			  AND rrr.id IS NULL
			  AND rr.redacted_at IS NULL
			  AND te.redacted_at IS NULL`, req.RedactionRequestID,
		).Scan(&timelineEntryID, &subjectID, &requestedBy)
		if errors.Is(err, pgx.ErrNoRows) {
			// Request doesn't exist, already resolved, or note is
			// already redacted. Uniform deny.
			decision = audit.DenyNoGrant
			return nil
		}
		if err != nil {
			return fmt.Errorf("load pending request: %w", err)
		}

		// M2.2a: a policy_owner cannot reject their own submitted
		// request. DB-level wall lives on the resolutions INSERT
		// policy (migration 013).
		if requestedBy == req.ActorID {
			decision = audit.DenyPolicyReviewRequired
			return nil
		}

		decision = audit.Allow
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("decide reject: %w", err)
	}

	if !decision.IsAllow() {
		if err := writeRejectAudit(ctx, pool, req, decision, timelineEntryID, subjectID, "denied"); err != nil {
			return nil, fmt.Errorf("audit denied reject: %w", err)
		}
		return &RejectResult{Decision: decision}, ErrUniformNotFound
	}

	var resolutionID uuid.UUID
	err = runTx(ctx, pool, req.ActorID, "note_redact", req.RequestID, func(tx pgx.Tx) error {
		if err := audit.BindCoachingKey(ctx, tx, req.EncryptionKey); err != nil {
			return err
		}
		resolutionID = uuid.New()
		// Notes are encrypted with pgp_sym_encrypt only when the
		// caller supplied a non-empty string; for the empty case we
		// pass a SQL NULL so the column stays NULL rather than
		// holding a ciphertext of the empty string.
		var notesArg any
		if req.Notes != "" {
			notesArg = req.Notes
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO redaction_request_resolutions
				(id, request_id, resolved_by, outcome,
				 resolution_category,
				 notes_encrypted)
			VALUES ($1, $2, $3, 'rejected',
			        $4,
			        CASE WHEN $5::text IS NULL THEN NULL
			             ELSE pgp_sym_encrypt($5::text, current_setting('app.coaching_key')) END)`,
			resolutionID, req.RedactionRequestID, req.ActorID,
			req.Category,
			notesArg,
		)
		if err != nil {
			return fmt.Errorf("insert resolution: %w", err)
		}
		// Audit detail mirrors the category so the audit trail is
		// browsable without joining back to the resolution row.
		_, err = tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type, record_id,
				 subject_person_id, decision, outcome, detail)
			VALUES ($1, $2, 'note_redact', 'coaching_note', $3, $4, $5, 'rejected_request', $6)`,
			req.RequestID, req.ActorID, timelineEntryID, subjectID, decision, req.Category,
		)
		if err != nil {
			return fmt.Errorf("insert audit.write_attempts: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("apply rejection: %w", err)
	}
	return &RejectResult{Decision: decision, ResolutionID: resolutionID}, nil
}

func (r RejectRedactionRequestParams) validate() error {
	if r.ActorID == uuid.Nil {
		return errors.New("coaching: RejectRedactionRequestParams.ActorID required")
	}
	if r.RequestID == uuid.Nil {
		return errors.New("coaching: RejectRedactionRequestParams.RequestID required")
	}
	if r.RedactionRequestID == uuid.Nil {
		return errors.New("coaching: RejectRedactionRequestParams.RedactionRequestID required")
	}
	if !IsValidResolutionCategory(r.Category) {
		return ErrInvalidCategory
	}
	if r.Notes != "" && r.EncryptionKey == "" {
		return errors.New("coaching: EncryptionKey required when Notes is set")
	}
	return nil
}

// ErrInvalidCategory is returned by RejectRedactionRequest /
// RedactCoachingNote (via resolution path) when the supplied category
// isn't a recognised value. API callers translate this to a 400.
var ErrInvalidCategory = errors.New("coaching: invalid resolution_category")

// validResolutionCategories is the set the DB enum recognises.
// Surfaced as a slice so the API layer can include it in the 400
// response and the UI can render it as a dropdown without
// duplicating the list.
var validResolutionCategories = []string{
	"record_inaccurate",
	"inappropriate_content",
	"insufficient_basis",
	"duplicate_request",
	"policy_not_met",
	"other",
}

// ResolutionCategories returns a copy of the valid category set.
// Callers must not mutate the returned slice.
func ResolutionCategories() []string {
	out := make([]string, len(validResolutionCategories))
	copy(out, validResolutionCategories)
	return out
}

// IsValidResolutionCategory reports whether s is one of the
// recognised resolution_category enum values.
func IsValidResolutionCategory(s string) bool {
	for _, c := range validResolutionCategories {
		if c == s {
			return true
		}
	}
	return false
}

// writeRejectAudit lands a single write_attempts row in its own
// committed tx for deny outcomes.
func writeRejectAudit(
	ctx context.Context,
	pool *pgxpool.Pool,
	req RejectRedactionRequestParams,
	decision audit.Decision,
	timelineEntryID, subjectID uuid.UUID,
	outcome string,
) error {
	return runTx(ctx, pool, req.ActorID, "note_redact", req.RequestID, func(tx pgx.Tx) error {
		var (
			recordArg  any
			subjectArg any
			detailArg  any
		)
		if timelineEntryID != uuid.Nil {
			recordArg = timelineEntryID
		}
		if subjectID != uuid.Nil {
			subjectArg = subjectID
		}
		if req.Category != "" {
			detailArg = req.Category
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type, record_id,
				 subject_person_id, decision, outcome, detail)
			VALUES ($1, $2, 'note_redact', 'coaching_note', $3, $4, $5, $6, $7)`,
			req.RequestID, req.ActorID, recordArg, subjectArg, decision, outcome, detailArg,
		)
		return err
	})
}

// verifyPolicyOwner is the tx-scoped role check used by every review-
// queue function. Returns ErrUniformNotFound if the actor isn't a
// live policy_owner (encompassing both "wrong role" and "auth not
// active"). Caller is in charge of mapping that to the appropriate
// audit decision code.
func verifyPolicyOwner(ctx context.Context, tx pgx.Tx, actorID uuid.UUID) error {
	var (
		authActive bool
		role       string
	)
	err := tx.QueryRow(ctx,
		`SELECT auth_active, role::text FROM people WHERE id = $1`, actorID,
	).Scan(&authActive, &role)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUniformNotFound
	}
	if err != nil {
		return fmt.Errorf("verify policy_owner: %w", err)
	}
	if !authActive || role != "policy_owner" {
		return ErrUniformNotFound
	}
	return nil
}
