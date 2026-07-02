package clientsledger

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
)

// contractor.go — M4.3 commit E.
//
// Two surfaces live here:
//
//   1. Lead-side assignment writes (AssignContractor). Lead can
//      assign a contractor to an event they own, provided the
//      contractor is one they currently lead (active row in the
//      relationships table). The stewardship gate is service-
//      enforced — RLS alone doesn't see across relationships.
//
//   2. Contractor-side reads (ListContractorEvents and
//      ReadContractorEventDetail). RLS scopes the rows to
//      assignment-visible events; the service projects them into
//      the contractor-safe shapes defined in types.go. The
//      detail read is audited via audit.ReadRecord at the
//      handler layer (A8 binding); the list is unaudited bulk
//      read (§10.3).
//
// Every function in this file participates in the M4_CLIENTS_ENABLED
// flag gate via the HTTP handlers (clientsledger.go in package
// api).

// ---- assignment ----

// AssignContractor inserts an event_assignments row.
//
// Authorization stack:
//
//   - Service pre-check: the actor must currently lead the
//     target contractor (relationships.ended_at IS NULL). This
//     gate cannot live in RLS because the relationships table
//     is the stewardship axis, not the events axis. Cross-
//     stewardship attempts return ErrUniformNotFound to keep the
//     deny envelope identical to "no such contractor" (A9).
//
//   - RLS layer: event_assignments_lead_insert (migration 026)
//     requires assigned_by == app.actor_id AND the event must be
//     owned by the same lead. Cross-lead event tampering is
//     denied at the row level; the service maps the resulting
//     zero-rows-affected to ErrUniformNotFound as well.
//
// Idempotency (DATA-002): at most one ACTIVE (ended_at IS NULL)
// assignment exists per (event, contractor), enforced by the
// partial unique index in migration 043. This call reads the
// active row first and returns it UNCHANGED on a repeat (role_label
// is not overwritten); a concurrent double-submit is caught by the
// ON CONFLICT backstop and re-read. Ending an assignment and
// re-assigning still works — only simultaneous active rows are
// forbidden, so migration 026's assign/end/reassign history is
// intact. The external response stays 201 on a repeat (the
// assignment is ensured), keeping Doc 3's canonical codes unchanged.
func AssignContractor(ctx context.Context, pool *pgxpool.Pool, in AssignContractorInput) (time.Time, error) {
	if err := validateAssignContractor(in); err != nil {
		return time.Time{}, err
	}
	var assignedAt time.Time
	err := runTx(ctx, pool, in.ActorID, "client_write", in.RequestID, func(tx pgx.Tx) error {
		// Stewardship gate. We query relationships under the
		// app role so any future RLS on relationships still
		// applies; the existing migration 025 has open SELECT
		// for hr_dashboard_app so this is functionally just a
		// FK check, but it's the right shape if relationships
		// ever tightens.
		var stewardshipExists bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM relationships
				WHERE lead_id       = $1
				  AND contractor_id = $2
				  AND ended_at IS NULL
				  AND redacted_at IS NULL
			)`,
			in.ActorID, in.ContractorID,
		).Scan(&stewardshipExists); err != nil {
			return fmt.Errorf("clientsledger: stewardship check: %w", err)
		}
		if !stewardshipExists {
			// Uniform deny — same envelope as cross-lead event
			// tampering or unknown-contractor probing. The
			// caller can demonstrably name a contractor id but
			// has no leadership over them; A9 collapses this
			// to 404 rather than 403.
			return ErrUniformNotFound
		}

		// DATA-002 idempotency: if an active assignment already exists,
		// return it unchanged (do NOT overwrite role_label). The partial
		// unique index (migration 043) guarantees at most one.
		switch err := tx.QueryRow(ctx, `
			SELECT assigned_at FROM event_assignments
			WHERE event_id = $1 AND contractor_id = $2 AND ended_at IS NULL`,
			in.EventID, in.ContractorID,
		).Scan(&assignedAt); {
		case err == nil:
			return nil // already actively assigned — idempotent no-op
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("clientsledger: check existing assignment: %w", err)
		}

		// Insert the sole active row. role_label is NULLed when blank so
		// the column honestly reflects "unset" instead of "empty string".
		// ON CONFLICT against the partial unique index is the concurrency
		// backstop: if a racing call inserted the active row between our
		// read and here, DO NOTHING yields no RETURNING row and we re-read
		// the winner rather than erroring.
		err := tx.QueryRow(ctx, `
			INSERT INTO event_assignments (event_id, contractor_id, assigned_by, role_label)
			VALUES ($1, $2, $3, NULLIF($4, ''))
			ON CONFLICT (event_id, contractor_id) WHERE ended_at IS NULL DO NOTHING
			RETURNING assigned_at`,
			in.EventID, in.ContractorID, in.ActorID, strings.TrimSpace(in.RoleLabel),
		).Scan(&assignedAt)
		switch {
		case err == nil:
			return nil // inserted the sole active row
		case errors.Is(err, pgx.ErrNoRows):
			// Concurrent insert won the race (ON CONFLICT DO NOTHING →
			// empty RETURNING). Re-read the now-existing active row.
			if err := tx.QueryRow(ctx, `
				SELECT assigned_at FROM event_assignments
				WHERE event_id = $1 AND contractor_id = $2 AND ended_at IS NULL`,
				in.EventID, in.ContractorID,
			).Scan(&assignedAt); err != nil {
				return fmt.Errorf("clientsledger: re-read assignment after conflict: %w", err)
			}
			return nil
		case isRLSDenialError(err):
			// Cross-lead event tampering surfaces as an RLS denial;
			// collapse to the uniform 404 envelope (A9).
			return ErrUniformNotFound
		default:
			return fmt.Errorf("clientsledger: insert assignment: %w", err)
		}
	})
	if err != nil {
		return time.Time{}, err
	}
	return assignedAt, nil
}

// isRLSDenialError pattern-matches the canonical PG error message
// emitted when a WITH CHECK / USING clause refuses an INSERT or
// UPDATE. The pgconn.PgError code for this case is 42501
// ("insufficient_privilege"), but the message text is the most
// stable identifier across PG versions.
func isRLSDenialError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "row-level security policy") ||
		strings.Contains(msg, "permission denied")
}

// ---- contractor reads ----

// ListContractorEvents returns the contractor's assignments,
// scoped by the contractor-side RLS policies in migration 026.
// One row per visible event; the live offer is joined in.
//
// Per A8 + §10.3, this is the unaudited bulk-read surface —
// equivalent shape to ListClients on the lead side. The atomic
// audited unit is the per-event detail fetch.
func ListContractorEvents(ctx context.Context, pool *pgxpool.Pool, contractorID, requestID uuid.UUID) ([]ContractorEventListItem, error) {
	var items []ContractorEventListItem
	err := runTx(ctx, pool, contractorID, "client_view", requestID, func(tx pgx.Tx) error {
		// LATERAL join picks the single live offer per event —
		// `accepted` ranks above `sent`, then created_at DESC
		// breaks ties. Same shape as the lead's
		// ListClients latest-offer selector, but scoped to
		// status IN ('sent','accepted') because A3 hides drafts
		// from contractors (already enforced by RLS, repeated
		// here for clarity-of-intent in the query).
		rows, err := tx.Query(ctx, `
			SELECT ev.id, ev.client_org_id, ev.name, ev.timing_text, ev.status,
			       ev.actual_headcount, ev.created_at, ev.created_by,
			       co.name AS org_name,
			       lo.id, lo.event_id, lo.client_contact_id, lo.plan_type::text,
			       lo.estimated_headcount, lo.rate_per_person_cents, lo.currency,
			       lo.original_total_cents, COALESCE(lo.notes, ''), lo.status::text,
			       lo.sent_at, lo.accepted_at, COALESCE(lo.accepted_by_name, ''),
			       COALESCE(lo.accepted_by_method, ''), lo.declined_at, lo.withdrawn_at,
			       lo.prepaid_at, lo.created_at, lo.created_by
			FROM events ev
			JOIN client_orgs co ON co.id = ev.client_org_id
			LEFT JOIN LATERAL (
				SELECT * FROM offers o
				WHERE o.event_id = ev.id AND o.status IN ('sent','accepted')
				ORDER BY
					CASE o.status WHEN 'accepted' THEN 2 WHEN 'sent' THEN 1 ELSE 0 END DESC,
					o.created_at DESC
				LIMIT 1
			) lo ON TRUE
			WHERE ev.redacted_at IS NULL AND co.redacted_at IS NULL
			ORDER BY ev.created_at DESC`)
		if err != nil {
			return fmt.Errorf("clientsledger: list contractor events: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var (
				item            ContractorEventListItem
				actualHC        *int
				offerID         *uuid.UUID
				offerEventID    *uuid.UUID
				offerContactID  *uuid.UUID
				offerPlan       *string
				offerHC         *int
				offerRate       *int
				offerCurrency   *string
				offerTotal      *int
				offerNotes      *string
				offerStatus     *string
				offerSentAt     *time.Time
				offerAcceptedAt *time.Time
				offerByName     *string
				offerByMethod   *string
				offerDeclined   *time.Time
				offerWithdrawn  *time.Time
				offerPrepaid    *time.Time
				offerCreatedAt  *time.Time
				offerCreatedBy  *uuid.UUID
			)
			if err := rows.Scan(
				&item.Event.ID, &item.Event.ClientOrgID, &item.Event.Name,
				&item.Event.TimingText, &item.Event.Status, &actualHC,
				&item.Event.CreatedAt, &item.Event.CreatedBy,
				&item.OrgName,
				&offerID, &offerEventID, &offerContactID, &offerPlan,
				&offerHC, &offerRate, &offerCurrency, &offerTotal,
				&offerNotes, &offerStatus, &offerSentAt, &offerAcceptedAt,
				&offerByName, &offerByMethod, &offerDeclined, &offerWithdrawn,
				&offerPrepaid, &offerCreatedAt, &offerCreatedBy,
			); err != nil {
				return fmt.Errorf("clientsledger: scan contractor event row: %w", err)
			}
			if actualHC != nil {
				item.Event.ActualHeadcount = actualHC
			}
			if offerID != nil {
				item.LatestOffer = &Offer{
					ID: *offerID, EventID: *offerEventID, ClientContactID: derefUUID(offerContactID),
					PlanType:           PlanType(derefString(offerPlan)),
					EstimatedHeadcount: derefInt(offerHC),
					RatePerPersonCents: derefInt(offerRate),
					CurrencyCode:       derefString(offerCurrency),
					OriginalTotalCents: derefInt(offerTotal),
					Notes:              derefString(offerNotes),
					Status:             OfferStatus(derefString(offerStatus)),
					SentAt:             offerSentAt,
					AcceptedAt:         offerAcceptedAt,
					AcceptedByName:     derefString(offerByName),
					AcceptedByMethod:   derefString(offerByMethod),
					DeclinedAt:         offerDeclined,
					WithdrawnAt:        offerWithdrawn,
					PrepaidAt:          offerPrepaid,
					CreatedAt:          derefTime(offerCreatedAt),
					CreatedBy:          derefUUID(offerCreatedBy),
				}
			}
			items = append(items, item)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if items == nil {
		items = []ContractorEventListItem{}
	}
	return items, nil
}

// ReadContractorEventDetail returns the read-only event detail
// for a contractor, scoped by RLS. Per A8 the handler wraps this
// in audit.ReadRecord under purpose=client_view, record_type=
// client_event, record_id=eventID. The service itself does not
// emit the audit row — that lives at the boundary so the
// authorization decision and the fetch outcome are recorded in
// distinct short transactions per Doc 3.
//
// Visibility rules (enforced by RLS, repeated here for clarity):
//   - assignment must be active (ea.ended_at IS NULL)
//   - offer status IN ('sent','accepted') (A3)
//   - event not redacted, not cancelled
//   - contractor must be auth_active
//
// Returns ErrUniformNotFound for every deny class.
//
// Commercial computation:
//   - OriginalTotalCents = offer.OriginalTotalCents
//   - ProjectedTotalCents = OriginalTotalCents (E; F adds Σ ledger.delta_cents)
//   - SignedDeltaCents = ProjectedTotalCents - OriginalTotalCents = 0 (E)
//   - LedgerEntries = []  (E; F populates)
func ReadContractorEventDetail(ctx context.Context, pool *pgxpool.Pool, contractorID, requestID, eventID uuid.UUID) (*ContractorEventDetail, error) {
	if contractorID == uuid.Nil || requestID == uuid.Nil || eventID == uuid.Nil {
		return nil, fmt.Errorf("%w: ContractorID / RequestID / EventID required", ErrInvalidInput)
	}
	var detail *ContractorEventDetail
	err := runTx(ctx, pool, contractorID, "client_view", requestID, func(tx pgx.Tx) error {
		// Event + org snapshot.
		var ev Event
		var orgName string
		var actualHC *int
		err := tx.QueryRow(ctx, `
			SELECT ev.id, ev.client_org_id, ev.name, ev.timing_text, ev.status,
			       ev.actual_headcount, ev.created_at, ev.created_by,
			       co.name
			FROM events ev
			JOIN client_orgs co ON co.id = ev.client_org_id
			WHERE ev.id = $1
			  AND ev.redacted_at IS NULL
			  AND co.redacted_at IS NULL`, eventID,
		).Scan(
			&ev.ID, &ev.ClientOrgID, &ev.Name, &ev.TimingText, &ev.Status, &actualHC,
			&ev.CreatedAt, &ev.CreatedBy, &orgName,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUniformNotFound
		}
		if err != nil {
			return fmt.Errorf("clientsledger: contractor event scan: %w", err)
		}
		if actualHC != nil {
			ev.ActualHeadcount = actualHC
		}

		// Live offer (status IN sent,accepted). RLS already
		// pinned this; we ORDER + LIMIT 1 so the response is
		// the single canonical commercial snapshot.
		var o Offer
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
			LIMIT 1`, eventID,
		).Scan(
			&o.ID, &o.EventID, &o.ClientContactID, &o.PlanType,
			&o.EstimatedHeadcount, &o.RatePerPersonCents, &o.CurrencyCode,
			&o.OriginalTotalCents, &o.Notes, &o.Status,
			&o.SentAt, &o.AcceptedAt, &o.AcceptedByName, &o.AcceptedByMethod,
			&o.DeclinedAt, &o.WithdrawnAt, &o.PrepaidAt, &o.CreatedAt, &o.CreatedBy,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			// Should not happen — m4_event_visible_to_contractor
			// requires a sent/accepted offer to make the event
			// visible. But defense in depth: if we see this,
			// fall through to uniform 404.
			return ErrUniformNotFound
		}
		if err != nil {
			return fmt.Errorf("clientsledger: contractor offer scan: %w", err)
		}

		// Primary contact (name + title only — A10 v1 hides
		// email regardless of contractor_visible). Optional;
		// RLS-scoped to contractor's visible org.
		var contact *ContractorContactView
		var cID uuid.UUID
		var cName, cTitle string
		err = tx.QueryRow(ctx, `
			SELECT id, name, COALESCE(title, '')
			FROM client_contacts
			WHERE client_org_id = $1 AND is_primary = true AND redacted_at IS NULL
			LIMIT 1`, ev.ClientOrgID,
		).Scan(&cID, &cName, &cTitle)
		if err == nil {
			contact = &ContractorContactView{ID: cID, Name: cName, Title: cTitle}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("clientsledger: contractor contact scan: %w", err)
		}

		// F: fold ledger entries into the projected total.
		// loadLedgerEntries returns the chronological list
		// (newest first) under the contractor's RLS view, and
		// computeInvoiceHelper derives the four invoice fields
		// server-side from the offer snapshot + the latest
		// headcount entry (if any). Both helpers are shared
		// with the lead-side ReadEvent path.
		entries, err := loadLedgerEntries(ctx, tx, eventID)
		if err != nil {
			return err
		}
		invoice := computeInvoiceHelper(o, entries)
		detail = &ContractorEventDetail{
			Event:         ev,
			OrgName:       orgName,
			Contact:       contact,
			Offer:         o,
			Invoice:       invoice,
			LedgerEntries: entries,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if detail == nil {
		return nil, ErrUniformNotFound
	}
	return detail, nil
}

// ReadContractorEventDetailAudited wraps ReadContractorEventDetail
// in the audit.ReadRecord two-event protocol (A8 binding).
//
// Audit shape:
//   - purpose = "client_view"
//   - record_type = "client_event" (migration 028)
//   - record_id = eventID
//   - decision = Allow on successful read; DenyNoGrant on
//     ErrUniformNotFound (which conflates "no such event" with
//     "RLS hid it from you" — A9 keeps the audit row honest by
//     emitting the same DenyNoGrant code for both).
//   - outcome on allow = Delivered
//
// The detail payload is loaded inside the decider closure so it
// survives into the function's return without a second round
// trip. The audit framework writes the authorization row first
// (synchronous), then invokes the fetcher which signals
// Delivered (no bytes flow through audit — the payload is the
// detail struct, already in memory).
//
// Returns:
//   - On allow: (*ContractorEventDetail, nil)
//   - On deny: (nil, ErrUniformNotFound)
//   - On input error: (nil, ErrInvalidInput-wrapped)
//   - On infra error: (nil, wrapped error from audit/db layer)
func ReadContractorEventDetailAudited(ctx context.Context, pool *pgxpool.Pool, contractorID, requestID, eventID uuid.UUID) (*ContractorEventDetail, error) {
	if contractorID == uuid.Nil || requestID == uuid.Nil || eventID == uuid.Nil {
		return nil, fmt.Errorf("%w: ContractorID / RequestID / EventID required", ErrInvalidInput)
	}

	var loaded *ContractorEventDetail
	var loadErr error
	decide := func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) {
		// Reuse the request id passed into the wrapper so the
		// pure-read's tx-bound app.request_id matches the audit
		// row's request_id. Audit's authorization-row writer
		// commits under its own short tx so this doesn't share
		// the read tx, but keeping the request_id aligned makes
		// log correlation trivial.
		d, err := ReadContractorEventDetail(ctx, pool, contractorID, requestID, eventID)
		if err != nil {
			if errors.Is(err, ErrUniformNotFound) {
				return audit.DenyNoGrant, audit.DeciderExtras{}, nil
			}
			// Infrastructure error — propagate up. The audit
			// framework will NOT write the authorization row
			// when the decider errors (its contract).
			loadErr = err
			return "", audit.DeciderExtras{}, err
		}
		loaded = d
		return audit.Allow, audit.DeciderExtras{}, nil
	}

	fetch := func(_ context.Context) (audit.Outcome, []byte, error) {
		// Payload bytes are not channelled through audit — the
		// detail is already in the closure. The fetch event
		// simply records that the authorised read was
		// delivered.
		return audit.Delivered, nil, nil
	}

	req := audit.ReadRequest{
		ActorID:     contractorID,
		PurposeName: "client_view",
		RequestID:   requestID,
		RecordType:  "client_event",
		RecordID:    eventID,
	}
	res, err := audit.ReadRecord(ctx, pool, req, decide, fetch)
	if loadErr != nil {
		return nil, loadErr
	}
	if err != nil {
		return nil, fmt.Errorf("clientsledger: audited contractor read: %w", err)
	}
	if res == nil || !res.Decision.IsAllow() {
		return nil, ErrUniformNotFound
	}
	if loaded == nil {
		// Should be unreachable: Allow decision implies the
		// decider populated `loaded`. Treat as a hard failure
		// so the caller knows the contract was violated.
		return nil, fmt.Errorf("clientsledger: audited read: allow without payload")
	}
	return loaded, nil
}

// ---- validation ----

func validateAssignContractor(in AssignContractorInput) error {
	if in.ActorID == uuid.Nil {
		return fmt.Errorf("%w: ActorID required", ErrInvalidInput)
	}
	if in.RequestID == uuid.Nil {
		return fmt.Errorf("%w: RequestID required", ErrInvalidInput)
	}
	if in.EventID == uuid.Nil {
		return fmt.Errorf("%w: EventID required", ErrInvalidInput)
	}
	if in.ContractorID == uuid.Nil {
		return fmt.Errorf("%w: ContractorID required", ErrInvalidInput)
	}
	if in.ActorID == in.ContractorID {
		// A lead can't assign themselves to an event. This is
		// a structural invariant: an assignment is between two
		// distinct people (the lead who assigns, and the
		// contractor who is assigned). Self-assignment doesn't
		// fit the data model.
		return fmt.Errorf("%w: actor cannot be the contractor", ErrInvalidInput)
	}
	return nil
}

// scan helpers `derefUUID`, `derefInt`, `derefTime`,
// `derefString` are defined in service.go and reused here.
