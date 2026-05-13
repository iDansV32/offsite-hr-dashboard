package clientsledger

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ledger.go — M4.3 commit F.
//
// Append-only ledger writes plus the server-side invoice
// helper. The ledger is the audit trail of state changes on an
// event (headcount adjustments, plan revisions, status moves,
// etc.); the invoice helper folds the latest applicable entry
// into a projected total + signed delta surfaced on both lead
// and contractor event-detail pages.
//
// Bindings honoured here:
//   - A7 append-only: the app role has INSERT only on event_ledger
//     at the GRANT level. The service never UPDATEs or DELETEs
//     entries; "edits" are recorded as new entries with the
//     same field name and a fresh new_value, preserving history.
//   - A5 integer cents: rate and totals stay in INT cents end-
//     to-end. The TEXT new_value column carries the value's
//     printable form (e.g. "30" for a headcount).
//   - A6 server-side projected total: ComputeInvoiceHelper is
//     the single source of truth for CurrentProjectedTotalCents.
//     The client may preview a value during form entry but the
//     persisted / displayed value is whatever this function
//     returns.

// AppendLedgerEntryInput is the lead's ledger-append payload.
// RoleLabel-shaped: optional Reason is free-form, NewValue is
// required and validated by the LedgerField-specific parser
// (e.g. estimated_headcount must parse as a positive int).
type AppendLedgerEntryInput struct {
	ActorID   uuid.UUID
	RequestID uuid.UUID
	EventID   uuid.UUID
	Field     LedgerField
	NewValue  string // raw user input; field-specific parsing happens in validateAppend
	Reason    string // optional
}

// AppendLedgerEntry records a state-change entry on the event.
//
// Authorization:
//   - tx purpose = "ledger_append" (the dedicated purpose
//     registered in migration 026's seed). The RLS INSERT policy
//     on event_ledger requires author_id = actor + lead-owns-
//     event + non-draft offer present + event not cancelled.
//     All deny classes collapse to ErrUniformNotFound (A9).
//   - Service additionally validates the field is a known enum
//     value and the new value parses cleanly for that field.
//
// "Old value" semantics:
//
// For the FIRST entry on a given field, old_value is computed
// from the live snapshot (e.g. the offer's estimated_headcount).
// For SUBSEQUENT entries, old_value is the most recent prior
// entry's new_value. This makes each row read self-contained:
// "field X went from <old> to <new>" without the reader needing
// to traverse the history.
//
// We resolve old_value INSIDE the same tx so a concurrent append
// against the same field can't sneak in between read and write.
// The chrono index on (event_id, created_at DESC) makes the
// "latest by field" lookup cheap.
func AppendLedgerEntry(ctx context.Context, pool *pgxpool.Pool, in AppendLedgerEntryInput) (uuid.UUID, error) {
	if err := validateAppendLedger(in); err != nil {
		return uuid.Nil, err
	}
	var entryID uuid.UUID
	err := runTx(ctx, pool, in.ActorID, "ledger_append", in.RequestID, func(tx pgx.Tx) error {
		// First: resolve old_value. We need this BEFORE the
		// INSERT so the row is self-describing on read.
		oldValue, err := resolveOldValueForField(ctx, tx, in.EventID, in.Field)
		if err != nil {
			return err
		}

		// Trim the reason to nothing on whitespace-only.
		var reasonArg interface{}
		reason := strings.TrimSpace(in.Reason)
		if reason == "" {
			reasonArg = nil
		} else {
			reasonArg = reason
		}

		// Insert. RLS gates on lead-owns-event + sent/accepted
		// offer present + event not cancelled. Cross-lead and
		// stale-event cases surface as "new row violates row-
		// level security policy" — mapped to ErrUniformNotFound.
		err = tx.QueryRow(ctx, `
			INSERT INTO event_ledger
				(event_id, field, old_value, new_value, reason, author_id)
			VALUES ($1, $2, NULLIF($3, ''), $4, $5, $6)
			RETURNING id`,
			in.EventID, string(in.Field), oldValue,
			strings.TrimSpace(in.NewValue), reasonArg, in.ActorID,
		).Scan(&entryID)
		if err != nil {
			if isRLSDenialError(err) {
				return ErrUniformNotFound
			}
			return fmt.Errorf("clientsledger: insert ledger entry: %w", err)
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	return entryID, nil
}

// resolveOldValueForField returns the previous value for the
// given (event, field) pair. Looks at the most recent matching
// ledger row first; falls back to the offer / event snapshot
// when no prior entry exists. Empty string means "no prior
// value" (rendered as NULL in old_value).
//
// Currently implemented for the fields the F slice cares about
// (headcount). Other fields default to falling back through the
// ledger; the snapshot fallback for them is a follow-up — the
// design says ledger entries can be appended for any enum field,
// but only headcount drives invoice-helper math in F.
func resolveOldValueForField(ctx context.Context, tx pgx.Tx, eventID uuid.UUID, field LedgerField) (string, error) {
	// Most recent prior entry, if any.
	var prev string
	err := tx.QueryRow(ctx, `
		SELECT new_value
		FROM event_ledger
		WHERE event_id = $1 AND field = $2
		ORDER BY created_at DESC LIMIT 1`,
		eventID, string(field),
	).Scan(&prev)
	if err == nil {
		return prev, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("clientsledger: read prior ledger value: %w", err)
	}
	// No prior entry — fall back to the live snapshot for
	// fields the F slice tracks.
	switch field {
	case LedgerFieldEstimatedHeadcount:
		var hc int
		err := tx.QueryRow(ctx, `
			SELECT estimated_headcount
			FROM offers
			WHERE event_id = $1 AND status IN ('sent','accepted')
			ORDER BY
				CASE status WHEN 'accepted' THEN 2 WHEN 'sent' THEN 1 ELSE 0 END DESC,
				created_at DESC
			LIMIT 1`, eventID,
		).Scan(&hc)
		if errors.Is(err, pgx.ErrNoRows) {
			// No live offer to snapshot from. The RLS INSERT
			// policy will reject anyway (the gate requires a
			// sent/accepted offer), but if it didn't, "" is
			// the honest old-value.
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("clientsledger: snapshot headcount fallback: %w", err)
		}
		return strconv.Itoa(hc), nil
	}
	// Other fields: no snapshot fallback in F.
	return "", nil
}

// loadLedgerEntries returns the event's ledger rows under the
// caller's RLS view, newest first. Joined to people for the
// author's display name so the UI doesn't need a per-row author
// fetch. Empty slice (never nil) when no rows are visible.
//
// Used by both ReadEvent (lead) and ReadContractorEventDetail.
// The contractor RLS policy on event_ledger is keyed on the
// same visibility helper that gates the parent event, so a
// contractor never sees ledger rows for an event they can't
// already see.
func loadLedgerEntries(ctx context.Context, tx pgx.Tx, eventID uuid.UUID) ([]LedgerEntry, error) {
	rows, err := tx.Query(ctx, `
		SELECT el.id, el.event_id, el.field::text,
		       COALESCE(el.old_value, ''), el.new_value,
		       COALESCE(el.reason, ''),
		       el.created_at, el.author_id, COALESCE(p.display_name, '')
		FROM event_ledger el
		JOIN people p ON p.id = el.author_id
		WHERE el.event_id = $1
		ORDER BY el.created_at DESC`, eventID)
	if err != nil {
		return nil, fmt.Errorf("clientsledger: list ledger: %w", err)
	}
	defer rows.Close()
	out := []LedgerEntry{}
	for rows.Next() {
		var e LedgerEntry
		if err := rows.Scan(&e.ID, &e.EventID, &e.Field,
			&e.OldValue, &e.NewValue, &e.Reason,
			&e.CreatedAt, &e.AuthorID, &e.AuthorName); err != nil {
			return nil, fmt.Errorf("clientsledger: scan ledger row: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// computeInvoiceHelper derives the four invoice fields from the
// frozen offer snapshot + the ledger entries.
//
// Single source of truth for CurrentProjectedTotalCents (A6).
// The function takes the entries list as a parameter (rather
// than re-querying) so callers can both read and project from
// the same in-memory list, keeping the tx round-trip count low.
//
// The entries are expected newest-first (the canonical
// loadLedgerEntries output). We walk in order looking for the
// first estimated_headcount row — that's the "latest" entry on
// that field and the value the helper uses.
//
// Math invariants:
//   - hc × rate fits in int (A5 cap enforced at offer-creation
//     time via safeMultiplyCents; F's headcount changes use the
//     same arithmetic, but we don't refuse here — the DB CHECK
//     is the floor for arithmetic safety).
//   - All values are integer cents; no float operations anywhere.
func computeInvoiceHelper(offer Offer, entries []LedgerEntry) InvoiceHelper {
	helper := InvoiceHelper{
		OriginalTotalCents:         offer.OriginalTotalCents,
		CurrentProjectedTotalCents: offer.OriginalTotalCents,
		SignedDeltaCents:           0,
		CurrentHeadcountValue:      offer.EstimatedHeadcount,
		CurrentHeadcountSource:     "offer_estimate",
	}
	// Find the newest estimated_headcount entry, if any.
	for _, e := range entries {
		if e.Field != LedgerFieldEstimatedHeadcount {
			continue
		}
		parsed, err := strconv.Atoi(strings.TrimSpace(e.NewValue))
		if err != nil || parsed <= 0 {
			// Malformed entry — defensively skip. The
			// validator at append time refuses non-positive
			// integers, so this is defense in depth.
			continue
		}
		helper.CurrentHeadcountValue = parsed
		helper.CurrentHeadcountSource = "ledger"
		helper.CurrentProjectedTotalCents = parsed * offer.RatePerPersonCents
		helper.SignedDeltaCents = helper.CurrentProjectedTotalCents - helper.OriginalTotalCents
		break
	}
	return helper
}

// validateAppendLedger performs every check that doesn't need a
// DB round trip. The field-specific NewValue parser is the
// interesting one: integer fields refuse non-positive parses,
// text fields refuse empty strings (the DB CHECK enforces a
// floor, but raising ErrInvalidInput at the service layer gives
// the API a clean 400 instead of a 500 from a CHECK violation).
func validateAppendLedger(in AppendLedgerEntryInput) error {
	if in.ActorID == uuid.Nil {
		return fmt.Errorf("%w: ActorID required", ErrInvalidInput)
	}
	if in.RequestID == uuid.Nil {
		return fmt.Errorf("%w: RequestID required", ErrInvalidInput)
	}
	if in.EventID == uuid.Nil {
		return fmt.Errorf("%w: EventID required", ErrInvalidInput)
	}
	if !in.Field.IsValid() {
		return fmt.Errorf("%w: field %q is not a known ledger_field", ErrInvalidInput, in.Field)
	}
	v := strings.TrimSpace(in.NewValue)
	if v == "" {
		return fmt.Errorf("%w: newValue required (DB CHECK: length(new_value) > 0)", ErrInvalidInput)
	}
	// Per-field parse guards. Other enum values land in the
	// DB as opaque text — the design says future fields may add
	// their own parsing rules; F only needs headcount.
	switch in.Field {
	case LedgerFieldEstimatedHeadcount, LedgerFieldActualHeadcount:
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("%w: %s must be an integer", ErrInvalidInput, in.Field)
		}
		if n <= 0 {
			return fmt.Errorf("%w: %s must be > 0", ErrInvalidInput, in.Field)
		}
	case LedgerFieldRatePerPersonCents:
		// Allowed by the enum but A4 freezes rate post-send,
		// so the use case is exotic. Service still refuses
		// non-positive parses; the DB CHECK on offers.rate is
		// not directly applied to ledger TEXT values, so the
		// guard lives at this layer.
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("%w: rate_per_person_cents must be an integer", ErrInvalidInput)
		}
		if n <= 0 {
			return fmt.Errorf("%w: rate_per_person_cents must be > 0", ErrInvalidInput)
		}
	}
	return nil
}

// AppendLedgerEntryOutput surfaces the inserted row + the
// post-append InvoiceHelper so the UI can re-render the
// commercial summary off the same response, avoiding a second
// GET. The fresh entry is returned with author_name resolved.
type AppendLedgerEntryOutput struct {
	Entry   LedgerEntry
	Invoice InvoiceHelper
}

// AppendLedgerEntryAndProject is the lead-facing convenience
// wrapper: appends the entry and returns the post-state +
// updated invoice helper in one round trip. Used by the API
// handler so a successful POST gives the UI everything it
// needs to repaint without an extra GET.
//
// Two queries inside one tx: the append + a subsequent re-
// fetch of (entry+author_name) and the live offer. Acceptable
// — both rows are small and the tx is short. Alternative
// (computing the helper from the in-memory entry list)
// requires also fetching the offer for the rate, so the
// round-trip cost is the same either way.
func AppendLedgerEntryAndProject(ctx context.Context, pool *pgxpool.Pool, in AppendLedgerEntryInput) (*AppendLedgerEntryOutput, error) {
	if err := validateAppendLedger(in); err != nil {
		return nil, err
	}
	var out AppendLedgerEntryOutput
	err := runTx(ctx, pool, in.ActorID, "ledger_append", in.RequestID, func(tx pgx.Tx) error {
		oldValue, err := resolveOldValueForField(ctx, tx, in.EventID, in.Field)
		if err != nil {
			return err
		}
		var reasonArg interface{}
		reason := strings.TrimSpace(in.Reason)
		if reason == "" {
			reasonArg = nil
		} else {
			reasonArg = reason
		}
		var newEntryID uuid.UUID
		err = tx.QueryRow(ctx, `
			INSERT INTO event_ledger
				(event_id, field, old_value, new_value, reason, author_id)
			VALUES ($1, $2, NULLIF($3, ''), $4, $5, $6)
			RETURNING id`,
			in.EventID, string(in.Field), oldValue,
			strings.TrimSpace(in.NewValue), reasonArg, in.ActorID,
		).Scan(&newEntryID)
		if err != nil {
			if isRLSDenialError(err) {
				return ErrUniformNotFound
			}
			return fmt.Errorf("clientsledger: append ledger: %w", err)
		}

		// Re-load all entries under the ledger_append purpose's
		// RLS view (which permits SELECT on event_ledger for
		// the lead). Same shape as loadLedgerEntries above.
		entries, err := loadLedgerEntries(ctx, tx, in.EventID)
		if err != nil {
			return err
		}
		// Project the helper from the offer snapshot.
		var offer Offer
		err = tx.QueryRow(ctx, `
			SELECT id, event_id, client_contact_id, plan_type::text,
			       estimated_headcount, rate_per_person_cents, currency,
			       original_total_cents, COALESCE(notes, ''), status::text,
			       sent_at, accepted_at, COALESCE(accepted_by_name, ''),
			       COALESCE(accepted_by_method, ''), declined_at, withdrawn_at,
			       prepaid_at, created_at, created_by
			FROM offers
			WHERE event_id = $1 AND status IN ('sent','accepted')
			ORDER BY
				CASE status WHEN 'accepted' THEN 2 WHEN 'sent' THEN 1 ELSE 0 END DESC,
				created_at DESC
			LIMIT 1`, in.EventID,
		).Scan(
			&offer.ID, &offer.EventID, &offer.ClientContactID, &offer.PlanType,
			&offer.EstimatedHeadcount, &offer.RatePerPersonCents, &offer.CurrencyCode,
			&offer.OriginalTotalCents, &offer.Notes, &offer.Status,
			&offer.SentAt, &offer.AcceptedAt, &offer.AcceptedByName, &offer.AcceptedByMethod,
			&offer.DeclinedAt, &offer.WithdrawnAt, &offer.PrepaidAt, &offer.CreatedAt, &offer.CreatedBy,
		)
		if err != nil {
			return fmt.Errorf("clientsledger: post-append offer fetch: %w", err)
		}
		out.Invoice = computeInvoiceHelper(offer, entries)

		// Find the freshly-appended entry in the projection.
		for _, e := range entries {
			if e.ID == newEntryID {
				out.Entry = e
				break
			}
		}
		if out.Entry.ID == uuid.Nil {
			// Should be unreachable — we just inserted it.
			// Treat as infra failure rather than uniform 404.
			return fmt.Errorf("clientsledger: appended row not found in projection")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

