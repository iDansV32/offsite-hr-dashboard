package coaching

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
)

// SourceKind enumerates the v0.5 source types. File upload,
// transcript ranges, and other shapes are explicitly out of scope —
// the schema is shaped not to preclude them, but the service layer
// only knows about these three.
type SourceKind string

const (
	SourceKindLink        SourceKind = "link"
	SourceKindExcerpt     SourceKind = "excerpt"
	SourceKindObservation SourceKind = "observation"
)

// ErrSourceInvalidKind is returned when a caller supplies an
// unknown kind, or when the kind doesn't match the supplied
// columns (link without url, excerpt with url, etc.).
var ErrSourceInvalidKind = errors.New("coaching: source kind/columns mismatch")

// SourceMeta is the list-view shape. Body and url are deliberately
// absent — both go through the audited Read path. label is the only
// cleartext metadata the lead UI surfaces directly.
type SourceMeta struct {
	ID              uuid.UUID
	TimelineEntryID uuid.UUID
	Kind            SourceKind
	Label           string
	AuthorID        uuid.UUID
	AuthorName      string
	CreatedAt       time.Time
	Redacted        bool
	RedactedAt      time.Time
	RedactedByName  string
	RedactedReason  string
}

// AttachSourceParams is the input to AttachSource.
//
// For kind=link, URL must be set and Body left empty.
// For kind=excerpt / kind=observation, Body must be set and URL left
// empty. EncryptionKey is required for those two kinds; ignored for
// link.
type AttachSourceParams struct {
	ActorID         uuid.UUID
	TimelineEntryID uuid.UUID
	RequestID       uuid.UUID
	Kind            SourceKind
	Label           string
	URL             string
	Body            string
	EncryptionKey   string
}

// AttachSourceResult carries the new row's id + audit decision.
type AttachSourceResult struct {
	Decision audit.Decision
	SourceID uuid.UUID
}

// AttachSource inserts a source attached to a coaching note. The
// caller must be the author of the parent timeline_entry (enforced
// by RLS WITH CHECK) and the parent note must not be redacted.
//
// Audit row: purpose=manual_coaching_note, record_type=source,
// outcome='created' on allow / 'denied' on deny. The audit row's
// record_id is the new source UUID; subject_person_id is the
// underlying note's subject (the contractor).
func AttachSource(
	ctx context.Context,
	pool *pgxpool.Pool,
	req AttachSourceParams,
) (*AttachSourceResult, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}

	// Decide: actor.auth_active + actor is the parent note's author +
	// note not redacted. Mirrors the RLS WITH CHECK to give a clean
	// deny audit row before the INSERT is attempted.
	var (
		decision  audit.Decision
		subjectID uuid.UUID
	)
	err := runTx(ctx, pool, req.ActorID, "manual_coaching_note", req.RequestID, func(tx pgx.Tx) error {
		var authActive bool
		err := tx.QueryRow(ctx,
			`SELECT auth_active FROM people WHERE id = $1`, req.ActorID,
		).Scan(&authActive)
		if errors.Is(err, pgx.ErrNoRows) {
			decision = audit.DenyInactiveAuth
			return nil
		}
		if err != nil {
			return fmt.Errorf("check actor: %w", err)
		}
		if !authActive {
			decision = audit.DenyInactiveAuth
			return nil
		}

		var (
			noteAuthorID    uuid.UUID
			noteSubjectID   uuid.UUID
			noteRedactedAtN *time.Time
		)
		err = tx.QueryRow(ctx, `
			SELECT author_id, subject_person_id, redacted_at
			FROM timeline_entries
			WHERE id = $1`, req.TimelineEntryID,
		).Scan(&noteAuthorID, &noteSubjectID, &noteRedactedAtN)
		if errors.Is(err, pgx.ErrNoRows) {
			decision = audit.DenyNoGrant
			return nil
		}
		if err != nil {
			return fmt.Errorf("load parent note: %w", err)
		}
		if noteAuthorID != req.ActorID {
			// Non-author trying to attach a source. Same uniform shape
			// the lead-write path uses for "not your contractor."
			decision = audit.DenyNoGrant
			return nil
		}
		if noteRedactedAtN != nil {
			// Don't accept new sources on a tombstoned note.
			decision = audit.DenyPolicyReviewRequired
			return nil
		}
		subjectID = noteSubjectID
		decision = audit.Allow
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("decide attach: %w", err)
	}

	if !decision.IsAllow() {
		if auditErr := writeAttachAudit(ctx, pool, req, decision, uuid.Nil, subjectID, "denied"); auditErr != nil {
			return nil, fmt.Errorf("audit denied attach: %w", auditErr)
		}
		return &AttachSourceResult{Decision: decision}, ErrUniformNotFound
	}

	// Insert + audit in a single tx. RLS still applies (defence in
	// depth) — if the WITH CHECK rejects we roll back.
	sourceID := uuid.New()
	err = runTx(ctx, pool, req.ActorID, "manual_coaching_note", req.RequestID, func(tx pgx.Tx) error {
		// Bind the encryption key for any pgp_sym_encrypt call below.
		// Link sources don't encrypt anything but binding here is
		// cheap and means later refactors can't forget the binding.
		if err := audit.BindCoachingKey(ctx, tx, req.EncryptionKey); err != nil {
			return err
		}
		var labelArg any
		if req.Label != "" {
			labelArg = req.Label
		}
		switch req.Kind {
		case SourceKindLink:
			_, err := tx.Exec(ctx, `
				INSERT INTO sources
					(id, timeline_entry_id, kind, label, url, author_id)
				VALUES ($1, $2, 'link', $3, $4, $5)`,
				sourceID, req.TimelineEntryID, labelArg, req.URL, req.ActorID,
			)
			if err != nil {
				return fmt.Errorf("insert source (link): %w", err)
			}
		case SourceKindExcerpt, SourceKindObservation:
			_, err := tx.Exec(ctx, `
				INSERT INTO sources
					(id, timeline_entry_id, kind, label, body, author_id)
				VALUES ($1, $2, $3, $4, pgp_sym_encrypt($5, current_setting('app.coaching_key')), $6)`,
				sourceID, req.TimelineEntryID, string(req.Kind), labelArg,
				req.Body, req.ActorID,
			)
			if err != nil {
				return fmt.Errorf("insert source (%s): %w", req.Kind, err)
			}
		default:
			return ErrSourceInvalidKind
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type, record_id,
				 subject_person_id, decision, outcome)
			VALUES ($1, $2, 'manual_coaching_note', 'source', $3, $4, $5, 'created')`,
			req.RequestID, req.ActorID, sourceID, subjectID, decision,
		)
		if err != nil {
			return fmt.Errorf("insert audit.write_attempts: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("apply attach: %w", err)
	}
	return &AttachSourceResult{Decision: decision, SourceID: sourceID}, nil
}

func (r AttachSourceParams) validate() error {
	if r.ActorID == uuid.Nil {
		return errors.New("coaching: AttachSourceParams.ActorID required")
	}
	if r.TimelineEntryID == uuid.Nil {
		return errors.New("coaching: AttachSourceParams.TimelineEntryID required")
	}
	if r.RequestID == uuid.Nil {
		return errors.New("coaching: AttachSourceParams.RequestID required")
	}
	switch r.Kind {
	case SourceKindLink:
		if r.URL == "" {
			return fmt.Errorf("%w: kind=link requires URL", ErrSourceInvalidKind)
		}
		if r.Body != "" {
			return fmt.Errorf("%w: kind=link must not carry body", ErrSourceInvalidKind)
		}
	case SourceKindExcerpt, SourceKindObservation:
		if r.Body == "" {
			return fmt.Errorf("%w: kind=%s requires body", ErrSourceInvalidKind, r.Kind)
		}
		if r.URL != "" {
			return fmt.Errorf("%w: kind=%s must not carry url", ErrSourceInvalidKind, r.Kind)
		}
		if r.EncryptionKey == "" {
			return errors.New("coaching: EncryptionKey required for excerpt/observation")
		}
	default:
		return fmt.Errorf("%w: unknown kind %q", ErrSourceInvalidKind, r.Kind)
	}
	return nil
}

// writeAttachAudit lands a standalone write_attempts row for the
// deny case — mirrors recordDeniedWrite for notes.
func writeAttachAudit(
	ctx context.Context,
	pool *pgxpool.Pool,
	req AttachSourceParams,
	decision audit.Decision,
	sourceID, subjectID uuid.UUID,
	outcome string,
) error {
	return runTx(ctx, pool, req.ActorID, "manual_coaching_note", req.RequestID, func(tx pgx.Tx) error {
		var recordArg, subjectArg any
		if sourceID != uuid.Nil {
			recordArg = sourceID
		}
		if subjectID != uuid.Nil {
			subjectArg = subjectID
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type, record_id,
				 subject_person_id, decision, outcome)
			VALUES ($1, $2, 'manual_coaching_note', 'source', $3, $4, $5, $6)`,
			req.RequestID, req.ActorID, recordArg, subjectArg, decision, outcome,
		)
		return err
	})
}

// ----------------------------------------------------------------------------
// List
// ----------------------------------------------------------------------------

// ListSourcesForEntry returns the sources attached to a timeline
// entry that are visible to the actor. RLS on sources defers to
// timeline_entries' visibility, so the returned set is automatically
// scoped — leads see sources on their grants, policy_owner sees
// everything under note_redact.
//
// Each row carries metadata only. Bodies, URLs, and decrypted notes
// stay behind ReadSource so every content surface is audited.
//
// No per-list audit: pure metadata listing, same shape as the
// pending redaction list. Logging captures that the policy_owner /
// lead browsed the entry; per-source-content reads remain audited.
func ListSourcesForEntry(
	ctx context.Context,
	pool *pgxpool.Pool,
	actorID, timelineEntryID uuid.UUID,
	purpose string,
) ([]SourceMeta, error) {
	if actorID == uuid.Nil {
		return nil, errors.New("coaching: ListSourcesForEntry requires actorID")
	}
	if timelineEntryID == uuid.Nil {
		return nil, errors.New("coaching: ListSourcesForEntry requires timelineEntryID")
	}
	if purpose == "" {
		// Default to timeline_view (the lead read path). Policy_owner
		// callers pass note_redact explicitly.
		purpose = "timeline_view"
	}

	var out []SourceMeta
	err := runTx(ctx, pool, actorID, purpose, uuid.New(), func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT s.id, s.timeline_entry_id, s.kind::text, COALESCE(s.label, ''),
			       s.author_id, author.display_name, s.created_at,
			       s.redacted_at, redactor.display_name, s.redacted_reason
			FROM sources s
			JOIN people author ON author.id = s.author_id
			LEFT JOIN people redactor ON redactor.id = s.redacted_by
			WHERE s.timeline_entry_id = $1
			ORDER BY s.created_at ASC`,
			timelineEntryID,
		)
		if err != nil {
			return fmt.Errorf("query sources: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var (
				m            SourceMeta
				redactedAtN  *time.Time
				redactorN    *string
				redactedRsnN *string
			)
			if err := rows.Scan(&m.ID, &m.TimelineEntryID, &m.Kind, &m.Label,
				&m.AuthorID, &m.AuthorName, &m.CreatedAt,
				&redactedAtN, &redactorN, &redactedRsnN,
			); err != nil {
				return fmt.Errorf("scan: %w", err)
			}
			if redactedAtN != nil {
				m.Redacted = true
				m.RedactedAt = *redactedAtN
				if redactorN != nil {
					m.RedactedByName = *redactorN
				}
				if redactedRsnN != nil {
					m.RedactedReason = *redactedRsnN
				}
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ----------------------------------------------------------------------------
// Read
// ----------------------------------------------------------------------------

// ReadSourceRequest is the input to ReadSource.
type ReadSourceRequest struct {
	ActorID       uuid.UUID
	SourceID      uuid.UUID
	RequestID     uuid.UUID
	EncryptionKey string // required only for excerpt/observation
}

// ReadSourceResult is the audited-read shape. Body is populated for
// excerpt/observation when not redacted. URL is populated for link
// when not redacted. When Redacted is true, neither body nor URL is
// returned — only the tombstone metadata.
type ReadSourceResult struct {
	Decision audit.Decision
	Outcome  audit.Outcome

	SourceMeta
	URL  string // populated only for kind=link, non-redacted
	Body string // populated only for kind in (excerpt, observation), non-redacted
}

// ReadSource performs a single audited read of a source. Goes
// through audit.ReadRecord so the two-event (authorization +
// delivery) model lands. Purpose: source_view.
//
// Decider logic:
//  1. Actor.auth_active = true                 else DenyInactiveAuth
//  2. Source row exists and visible under RLS   else DenyNoGrant
//     (which already enforces "parent note is visible to actor")
//  3. Record is redacted                         → AllowRedacted
//  4. otherwise                                  → Allow
func ReadSource(
	ctx context.Context,
	pool *pgxpool.Pool,
	req ReadSourceRequest,
) (*ReadSourceResult, error) {
	if req.ActorID == uuid.Nil {
		return nil, errors.New("coaching: ReadSourceRequest.ActorID required")
	}
	if req.SourceID == uuid.Nil {
		return nil, errors.New("coaching: ReadSourceRequest.SourceID required")
	}
	if req.RequestID == uuid.Nil {
		return nil, errors.New("coaching: ReadSourceRequest.RequestID required")
	}

	var (
		meta            SourceMeta
		urlValue        string
		bodyCipherFound bool
		timelineEntryID uuid.UUID
		subjectID       uuid.UUID
		kind            string
		redacted        bool
		found           bool
	)

	decide := func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) {
		var decision audit.Decision
		err := runTx(ctx, pool, req.ActorID, "source_view", req.RequestID, func(tx pgx.Tx) error {
			var authActive bool
			err := tx.QueryRow(ctx,
				`SELECT auth_active FROM people WHERE id = $1`, req.ActorID,
			).Scan(&authActive)
			if errors.Is(err, pgx.ErrNoRows) {
				decision = audit.DenyInactiveAuth
				return nil
			}
			if err != nil {
				return fmt.Errorf("check actor: %w", err)
			}
			if !authActive {
				decision = audit.DenyInactiveAuth
				return nil
			}

			// SELECT the source via RLS — visibility is gated on the
			// parent timeline_entry being visible to the actor.
			var (
				urlN            *string
				bodyCipher      []byte
				redactedAtN     *time.Time
				redactorNameN   *string
				redactedReasonN *string
				labelN          *string
			)
			err = tx.QueryRow(ctx, `
				SELECT s.id, s.timeline_entry_id, s.kind::text, s.label,
				       s.url, s.body, s.author_id, author.display_name,
				       s.created_at, s.redacted_at, redactor.display_name,
				       s.redacted_reason, te.subject_person_id
				FROM sources s
				JOIN timeline_entries te ON te.id = s.timeline_entry_id
				JOIN people author       ON author.id = s.author_id
				LEFT JOIN people redactor ON redactor.id = s.redacted_by
				WHERE s.id = $1`, req.SourceID,
			).Scan(&meta.ID, &meta.TimelineEntryID, &kind, &labelN,
				&urlN, &bodyCipher, &meta.AuthorID, &meta.AuthorName,
				&meta.CreatedAt, &redactedAtN, &redactorNameN,
				&redactedReasonN, &subjectID)
			if errors.Is(err, pgx.ErrNoRows) {
				decision = audit.DenyNoGrant
				return nil
			}
			if err != nil {
				return fmt.Errorf("load source: %w", err)
			}
			found = true
			meta.Kind = SourceKind(kind)
			if labelN != nil {
				meta.Label = *labelN
			}
			if urlN != nil {
				urlValue = *urlN
			}
			if len(bodyCipher) > 0 {
				bodyCipherFound = true
			}
			timelineEntryID = meta.TimelineEntryID
			if redactedAtN != nil {
				redacted = true
				meta.Redacted = true
				meta.RedactedAt = *redactedAtN
				if redactorNameN != nil {
					meta.RedactedByName = *redactorNameN
				}
				if redactedReasonN != nil {
					meta.RedactedReason = *redactedReasonN
				}
			}

			if redacted {
				decision = audit.AllowRedacted
				return nil
			}
			decision = audit.Allow
			return nil
		})
		if err != nil {
			return "", audit.DeciderExtras{}, err
		}
		extras := audit.DeciderExtras{}
		if subjectID != uuid.Nil {
			extras.SubjectID = subjectID
		}
		// audit row's record_id stays the source id (the canonical
		// target of a source_view read), so no RecordID override.
		_ = timelineEntryID
		return decision, extras, nil
	}

	fetch := func(ctx context.Context) (audit.Outcome, []byte, error) {
		if !found {
			return audit.Failed, nil, errors.New("coaching: source fetcher invoked without metadata")
		}
		if redacted {
			return audit.Delivered, []byte(""), nil
		}
		// link: payload is the URL bytes; no decryption.
		if meta.Kind == SourceKindLink {
			return audit.Delivered, []byte(urlValue), nil
		}
		// excerpt/observation: decrypt.
		if !bodyCipherFound {
			return audit.Failed, nil, errors.New("coaching: body cipher missing for excerpt/observation")
		}
		if req.EncryptionKey == "" {
			return audit.Failed, nil, errors.New("coaching: EncryptionKey required to read excerpt/observation")
		}
		var body string
		err := runTx(ctx, pool, req.ActorID, "source_view", req.RequestID, func(tx pgx.Tx) error {
			if err := audit.BindCoachingKey(ctx, tx, req.EncryptionKey); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `
				SELECT pgp_sym_decrypt(body, current_setting('app.coaching_key'))
				FROM sources WHERE id = $1`,
				req.SourceID,
			).Scan(&body)
		})
		if err != nil {
			return audit.Failed, nil, fmt.Errorf("decrypt source body: %w", err)
		}
		return audit.Delivered, []byte(body), nil
	}

	auditReq := audit.ReadRequest{
		ActorID:     req.ActorID,
		PurposeName: "source_view",
		RequestID:   req.RequestID,
		RecordType:  "source",
		RecordID:    req.SourceID,
	}
	result, err := audit.ReadRecord(ctx, pool, auditReq, decide, fetch)
	if err != nil && result == nil {
		return nil, err
	}

	out := &ReadSourceResult{
		Decision:   result.Decision,
		Outcome:    result.Outcome,
		SourceMeta: meta,
	}
	if !result.Decision.IsAllow() {
		return out, ErrUniformNotFound
	}
	if !redacted {
		if meta.Kind == SourceKindLink {
			out.URL = string(result.Payload)
		} else {
			out.Body = string(result.Payload)
		}
	}
	return out, err
}

// ----------------------------------------------------------------------------
// Redact
// ----------------------------------------------------------------------------

// RedactSourceParams is the input to RedactSource.
type RedactSourceParams struct {
	ActorID   uuid.UUID
	SourceID  uuid.UUID
	RequestID uuid.UUID
	Reason    string // optional; lands on audit detail + redacted_reason
}

// RedactSourceResult carries the audit decision.
type RedactSourceResult struct {
	Decision audit.Decision
}

// RedactSource tombstones a source. Policy_owner only; the SELECT
// policy on sources transitively allows policy_owner-under-note_redact
// to find the row, and the UPDATE policy on sources matches the same
// purpose+role.
//
// Source redaction is INDEPENDENT of the parent note's redaction:
// the note's tombstone state is unchanged, and a redacted source on
// an active note renders as a per-source tombstone in the lead's
// timeline view. The reverse also holds — redacting a note doesn't
// auto-redact its sources (they become unreachable via the note's
// tombstone-only view, but the rows persist for retention/audit).
func RedactSource(
	ctx context.Context,
	pool *pgxpool.Pool,
	req RedactSourceParams,
) (*RedactSourceResult, error) {
	if req.ActorID == uuid.Nil {
		return nil, errors.New("coaching: RedactSourceParams.ActorID required")
	}
	if req.SourceID == uuid.Nil {
		return nil, errors.New("coaching: RedactSourceParams.SourceID required")
	}
	if req.RequestID == uuid.Nil {
		return nil, errors.New("coaching: RedactSourceParams.RequestID required")
	}

	var (
		decision  audit.Decision
		subjectID uuid.UUID
	)
	err := runTx(ctx, pool, req.ActorID, "note_redact", req.RequestID, func(tx pgx.Tx) error {
		var (
			authActive bool
			role       string
		)
		err := tx.QueryRow(ctx,
			`SELECT auth_active, role::text FROM people WHERE id = $1`, req.ActorID,
		).Scan(&authActive, &role)
		if errors.Is(err, pgx.ErrNoRows) {
			decision = audit.DenyInactiveAuth
			return nil
		}
		if err != nil {
			return fmt.Errorf("check actor: %w", err)
		}
		if !authActive {
			decision = audit.DenyInactiveAuth
			return nil
		}
		if role != "policy_owner" {
			decision = audit.DenyPolicyReviewRequired
			return nil
		}

		var alreadyRedacted bool
		err = tx.QueryRow(ctx, `
			SELECT te.subject_person_id, (s.redacted_at IS NOT NULL)
			FROM sources s
			JOIN timeline_entries te ON te.id = s.timeline_entry_id
			WHERE s.id = $1`, req.SourceID,
		).Scan(&subjectID, &alreadyRedacted)
		if errors.Is(err, pgx.ErrNoRows) {
			decision = audit.DenyNoGrant
			return nil
		}
		if err != nil {
			return fmt.Errorf("load source: %w", err)
		}
		if alreadyRedacted {
			decision = audit.DenyPolicyReviewRequired
			return nil
		}
		decision = audit.Allow
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("decide redact source: %w", err)
	}

	if !decision.IsAllow() {
		if auditErr := writeRedactSourceAudit(ctx, pool, req, decision, subjectID, "denied"); auditErr != nil {
			return nil, fmt.Errorf("audit denied redact source: %w", auditErr)
		}
		return &RedactSourceResult{Decision: decision}, ErrUniformNotFound
	}

	err = runTx(ctx, pool, req.ActorID, "note_redact", req.RequestID, func(tx pgx.Tx) error {
		var reasonArg any
		if req.Reason != "" {
			reasonArg = req.Reason
		}
		ct, err := tx.Exec(ctx, `
			UPDATE sources
			SET redacted_at = NOW(), redacted_by = $2, redacted_reason = $3
			WHERE id = $1`,
			req.SourceID, req.ActorID, reasonArg,
		)
		if err != nil {
			return fmt.Errorf("redact UPDATE: %w", err)
		}
		if ct.RowsAffected() != 1 {
			return fmt.Errorf("redact UPDATE affected %d rows; want 1", ct.RowsAffected())
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type, record_id,
				 subject_person_id, decision, outcome, detail)
			VALUES ($1, $2, 'note_redact', 'source', $3, $4, $5, 'redacted', $6)`,
			req.RequestID, req.ActorID, req.SourceID, subjectID, decision, reasonArg,
		)
		if err != nil {
			return fmt.Errorf("insert audit.write_attempts: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("apply redact source: %w", err)
	}
	return &RedactSourceResult{Decision: decision}, nil
}

func writeRedactSourceAudit(
	ctx context.Context,
	pool *pgxpool.Pool,
	req RedactSourceParams,
	decision audit.Decision,
	subjectID uuid.UUID,
	outcome string,
) error {
	return runTx(ctx, pool, req.ActorID, "note_redact", req.RequestID, func(tx pgx.Tx) error {
		var subjectArg, reasonArg any
		if subjectID != uuid.Nil {
			subjectArg = subjectID
		}
		if req.Reason != "" {
			reasonArg = req.Reason
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type, record_id,
				 subject_person_id, decision, outcome, detail)
			VALUES ($1, $2, 'note_redact', 'source', $3, $4, $5, $6, $7)`,
			req.RequestID, req.ActorID, req.SourceID, subjectArg, decision, outcome, reasonArg,
		)
		return err
	})
}
