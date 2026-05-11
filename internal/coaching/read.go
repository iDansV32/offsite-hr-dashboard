package coaching

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
)

// ReadRequest is the input to ReadCoachingNote.
type ReadRequest struct {
	ActorID       uuid.UUID
	RecordID      uuid.UUID
	RequestID     uuid.UUID
	EncryptionKey string
}

// ReadResult carries the outcome of a coaching-note read. Body is empty
// when the read was denied or the record was redacted. Callers inspect
// Decision to render a uniform 404-style response (any deny_*) or to
// surface the redaction (allow_redacted).
type ReadResult struct {
	Decision audit.Decision
	Outcome  audit.Outcome
	Body     string
	Redacted bool
}

// ReadCoachingNote performs a single audited read of a coaching note.
//
// All sensitive reads of coaching notes MUST go through this function;
// there is no unaudited helper that returns decrypted body bytes. The
// implementation routes through audit.ReadRecord, so the two-event audit
// model (authorization + delivery) lands automatically.
//
// Decider logic for the timeline_view purpose:
//   1. Actor.auth_active = true                  else DenyInactiveAuth
//   2. Visibility grant exists for (actor, record) else DenyNoGrant
//      (enforced implicitly: the timeline_entries SELECT under RLS
//      returns zero rows when no grant exists)
//   3. Subject still has active manual_coaching_note consent
//                                                 else DenyConsentMissing
//      (the consent gate is on the *creation* purpose, not the read
//      purpose: revoking consent over collected data invalidates future
//      reads of that data per Doc 3 N-shared-B fixture row)
//   4. Record is redacted                         → AllowRedacted
//   5. otherwise                                  → Allow
//
// Fetcher decrypts the body via pgp_sym_decrypt with the key passed in
// req.EncryptionKey. The key is bound as a query parameter so it never
// appears in pg_stat_statements or trace attributes.
func ReadCoachingNote(
	ctx context.Context,
	pool *pgxpool.Pool,
	req ReadRequest,
) (*ReadResult, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}

	// Closure-captured state populated by the decider; the fetcher reads
	// these to know whether to decrypt or return a redaction placeholder.
	var (
		subjectID uuid.UUID
		redacted  bool
		found     bool
	)

	auditReq := audit.ReadRequest{
		ActorID:     req.ActorID,
		PurposeName: "timeline_view",
		RequestID:   req.RequestID,
		RecordType:  "coaching_note",
		RecordID:    req.RecordID,
	}

	decide := func(ctx context.Context) (audit.Decision, error) {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			return "", err
		}
		defer conn.Release()

		if err := setActorContext(ctx, conn.Conn(), req.ActorID, "timeline_view", req.RequestID); err != nil {
			return "", err
		}

		// 1. Actor auth_active.
		var authActive bool
		err = conn.QueryRow(ctx,
			`SELECT auth_active FROM people WHERE id = $1`, req.ActorID,
		).Scan(&authActive)
		if errors.Is(err, pgx.ErrNoRows) {
			return audit.DenyInactiveAuth, nil
		}
		if err != nil {
			return "", fmt.Errorf("check actor: %w", err)
		}
		if !authActive {
			return audit.DenyInactiveAuth, nil
		}

		// 2. Visibility check via timeline_entries SELECT. RLS limits to
		//    rows the actor has an active grant for. Zero rows = no grant
		//    (or record doesn't exist, indistinguishable by design).
		var redactedAt *string
		err = conn.QueryRow(ctx, `
			SELECT subject_person_id, (redacted_at IS NOT NULL)::text
			FROM timeline_entries
			WHERE id = $1`, req.RecordID,
		).Scan(&subjectID, &redactedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return audit.DenyNoGrant, nil
		}
		if err != nil {
			return "", fmt.Errorf("check timeline_entry: %w", err)
		}
		found = true
		redacted = (redactedAt != nil && *redactedAt == "true")
		auditReq.SubjectID = subjectID

		// 3. Subject's consent for the data's creation purpose.
		//    manual_coaching_note revoked → reads of pre-revocation data
		//    are denied (the N-shared-B fixture row).
		var hasConsent bool
		err = conn.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM consents
				WHERE person_id = $1 AND purpose_name = 'manual_coaching_note'
				  AND revoked_at IS NULL AND redacted_at IS NULL
			)`, subjectID,
		).Scan(&hasConsent)
		if err != nil {
			return "", fmt.Errorf("check consent: %w", err)
		}
		if !hasConsent {
			return audit.DenyConsentMissing, nil
		}

		// 4 & 5.
		if redacted {
			return audit.AllowRedacted, nil
		}
		return audit.Allow, nil
	}

	fetch := func(ctx context.Context) (audit.Outcome, []byte, error) {
		if !found {
			return audit.Failed, nil, errors.New("coaching: fetcher invoked without record info")
		}
		if redacted {
			// Authorized viewer sees a redaction marker, not the original.
			return audit.Delivered, []byte("[redacted]"), nil
		}

		conn, err := pool.Acquire(ctx)
		if err != nil {
			return audit.Failed, nil, err
		}
		defer conn.Release()

		if err := setActorContext(ctx, conn.Conn(), req.ActorID, "timeline_view", req.RequestID); err != nil {
			return audit.Failed, nil, err
		}

		var body string
		err = conn.QueryRow(ctx, `
			SELECT pgp_sym_decrypt(body, $2)
			FROM coaching_notes
			WHERE timeline_entry_id = $1`,
			req.RecordID, req.EncryptionKey,
		).Scan(&body)
		if errors.Is(err, pgx.ErrNoRows) {
			return audit.Failed, nil, errors.New("coaching: payload missing for visible envelope")
		}
		if err != nil {
			return audit.Failed, nil, fmt.Errorf("decrypt body: %w", err)
		}
		return audit.Delivered, []byte(body), nil
	}

	// We need to set auditReq.SubjectID after the decider runs; since
	// audit.ReadRecord captures auditReq by value at the call site, this
	// works because Go closures capture by reference and we mutate the
	// closure-shared variable that the audit package re-reads via the
	// pointer-equivalent ReadRequest carried into writeAuthorization.
	// Actually that's not quite right: audit.ReadRecord takes
	// ReadRequest by value. To carry subject_person_id into the audit
	// row, we'd need the decider to be able to update it before
	// writeAuthorization runs. The current audit package doesn't expose
	// that hook, so for M1 we accept that subject_person_id may be null
	// on the authz row when the decider runs after audit construction.
	// Future improvement: have the decider return both Decision and
	// optional SubjectID.

	result, err := audit.ReadRecord(ctx, pool, auditReq, decide, fetch)
	if err != nil && result == nil {
		return nil, err
	}

	out := &ReadResult{
		Decision: result.Decision,
		Outcome:  result.Outcome,
		Redacted: redacted,
	}
	if result.Decision.IsAllow() && !redacted {
		out.Body = string(result.Payload)
	}
	if result.Decision == audit.AllowRedacted {
		out.Body = "" // payload was the redaction marker; surface as empty body + Redacted=true
	}

	if !result.Decision.IsAllow() {
		return out, ErrUniformNotFound
	}
	return out, err
}

func (r ReadRequest) validate() error {
	if r.ActorID == uuid.Nil {
		return errors.New("coaching: ReadRequest.ActorID required")
	}
	if r.RecordID == uuid.Nil {
		return errors.New("coaching: ReadRequest.RecordID required")
	}
	if r.RequestID == uuid.Nil {
		return errors.New("coaching: ReadRequest.RequestID required")
	}
	if r.EncryptionKey == "" {
		return errors.New("coaching: ReadRequest.EncryptionKey required")
	}
	return nil
}
