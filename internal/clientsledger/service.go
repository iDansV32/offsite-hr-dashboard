package clientsledger

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ---- Create flows (commit C) ----
//
// All four create flows run as the lead under purpose=client_write.
// The RLS policies in migration 026 gate every write to:
//   * actor.role = 'lead' AND actor.auth_active = true
//   * created_by / author_id matches the tx-bound actor
//   * for events under a client_org: org must exist and be
//     non-redacted (the FK guards existence; the events_lead_insert
//     policy's EXISTS doesn't gate on org's lead-scope because
//     orgs are shared across leads per §7)
//   * for offers under an event: the event must have been created
//     by the same lead (offers_lead_insert policy's EXISTS)

// CreateClient creates a client_orgs row. Optionally adds a
// primary contact in the same tx if PrimaryContactName is set.
// Returns the created org id + the contact id (uuid.Nil if no
// contact created).
func CreateClient(ctx context.Context, pool *pgxpool.Pool, in CreateClientInput) (uuid.UUID, uuid.UUID, error) {
	if err := validateCreateClient(in); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	var orgID, contactID uuid.UUID
	err := runTx(ctx, pool, in.ActorID, "client_write", in.RequestID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO client_orgs (name, created_by)
			VALUES ($1, $2)
			RETURNING id`,
			strings.TrimSpace(in.Name), in.ActorID,
		).Scan(&orgID); err != nil {
			return fmt.Errorf("clientsledger: insert client_org: %w", err)
		}
		if strings.TrimSpace(in.PrimaryContactName) != "" {
			if err := tx.QueryRow(ctx, `
				INSERT INTO client_contacts
					(client_org_id, name, title, email, is_primary, created_by)
				VALUES ($1, $2, NULLIF($3, ''), NULLIF($4, ''), true, $5)
				RETURNING id`,
				orgID,
				strings.TrimSpace(in.PrimaryContactName),
				strings.TrimSpace(in.PrimaryContactTitle),
				strings.TrimSpace(in.PrimaryContactEmail),
				in.ActorID,
			).Scan(&contactID); err != nil {
				return fmt.Errorf("clientsledger: insert primary contact: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	return orgID, contactID, nil
}

// AddContact adds a client_contacts row to an existing client_org.
// Sets is_primary=true on the new row and clears it on any other
// rows for the same org if AddContactInput.IsPrimary is set.
// Returns the new contact id.
func AddContact(ctx context.Context, pool *pgxpool.Pool, in AddContactInput) (uuid.UUID, error) {
	if err := validateAddContact(in); err != nil {
		return uuid.Nil, err
	}
	var contactID uuid.UUID
	err := runTx(ctx, pool, in.ActorID, "client_write", in.RequestID, func(tx pgx.Tx) error {
		if in.IsPrimary {
			// Clear is_primary on existing rows for this org so
			// only one contact is the primary at a time.
			if _, err := tx.Exec(ctx,
				`UPDATE client_contacts SET is_primary = false WHERE client_org_id = $1`,
				in.ClientOrgID); err != nil {
				return fmt.Errorf("clientsledger: clear previous primary: %w", err)
			}
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO client_contacts
				(client_org_id, name, title, email, contractor_visible, is_primary, created_by)
			VALUES ($1, $2, NULLIF($3, ''), NULLIF($4, ''), $5, $6, $7)
			RETURNING id`,
			in.ClientOrgID,
			strings.TrimSpace(in.Name),
			strings.TrimSpace(in.Title),
			strings.TrimSpace(in.Email),
			in.ContractorVisible,
			in.IsPrimary,
			in.ActorID,
		).Scan(&contactID); err != nil {
			return fmt.Errorf("clientsledger: insert contact: %w", err)
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	return contactID, nil
}

// CreateEvent creates an events row under the lead's actorship.
// The event inherits the lead via created_by; subsequent reads
// and writes via lead policies key on that column.
func CreateEvent(ctx context.Context, pool *pgxpool.Pool, in CreateEventInput) (uuid.UUID, error) {
	if err := validateCreateEvent(in); err != nil {
		return uuid.Nil, err
	}
	var eventID uuid.UUID
	err := runTx(ctx, pool, in.ActorID, "client_write", in.RequestID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO events (client_org_id, name, timing_text, created_by)
			VALUES ($1, $2, $3, $4)
			RETURNING id`,
			in.ClientOrgID,
			strings.TrimSpace(in.Name),
			strings.TrimSpace(in.TimingText),
			in.ActorID,
		).Scan(&eventID); err != nil {
			return fmt.Errorf("clientsledger: insert event: %w", err)
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	return eventID, nil
}

// CreateDraftOffer creates an offers row in the 'draft' state.
// The service computes original_total_cents server-side (A6
// binding: client display preview is permitted; persisted value
// is the server's computation). Overflow-safe multiplication;
// returns ErrMoneyMath on overflow.
//
// The DB CHECK constraint pins the same arithmetic invariant
// (A5); this service-layer check fails earlier with a clearer
// error class.
func CreateDraftOffer(ctx context.Context, pool *pgxpool.Pool, in CreateDraftOfferInput) (uuid.UUID, error) {
	totalCents, err := safeMultiplyCents(in.EstimatedHeadcount, in.RatePerPersonCents)
	if err != nil {
		return uuid.Nil, err
	}
	if err := validateCreateDraftOffer(in); err != nil {
		return uuid.Nil, err
	}
	currency := strings.TrimSpace(strings.ToUpper(in.CurrencyCode))
	if currency == "" {
		currency = "USD"
	}
	if len(currency) != 3 {
		return uuid.Nil, fmt.Errorf("%w: currency must be a 3-letter ISO code", ErrInvalidInput)
	}
	var offerID uuid.UUID
	err = runTx(ctx, pool, in.ActorID, "client_write", in.RequestID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO offers
				(event_id, client_contact_id, plan_type,
				 estimated_headcount, rate_per_person_cents, currency,
				 original_total_cents, notes, status, created_by)
			VALUES
				($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), 'draft', $9)
			RETURNING id`,
			in.EventID,
			in.ClientContactID,
			string(in.PlanType),
			in.EstimatedHeadcount,
			in.RatePerPersonCents,
			currency,
			totalCents,
			strings.TrimSpace(in.Notes),
			in.ActorID,
		).Scan(&offerID); err != nil {
			return fmt.Errorf("clientsledger: insert draft offer: %w", err)
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	return offerID, nil
}

// ---- State transitions (commit D) ----

// SendOfferInput is the lead's "Send offer" action payload. The
// service identifies the offer by (EventID, OfferID); both are
// path-bound so the route is naturally scoped.
type SendOfferInput struct {
	ActorID   uuid.UUID
	RequestID uuid.UUID
	EventID   uuid.UUID
	OfferID   uuid.UUID
}

// SendOffer flips a draft offer to sent and stamps sent_at.
//
// Authorization is delegated to RLS: the policy on offers permits
// UPDATE only for the lead who created the row. Cross-lead attempts
// see zero affected rows, which the service maps to the canonical
// uniform 404 (A9) — indistinguishable on the wire from "no such
// offer".
//
// Same-lead attempts against a non-draft offer return
// ErrOfferStateInvalid, which the HTTP layer maps to 409
// OFFER_FROZEN. The DB-side snapshot-immutable trigger from
// migration 026 is the backstop; we never reach it during a
// well-formed send because the UPDATE here only touches status
// and sent_at, both of which are mutable in every status (the
// trigger guards plan_type / headcount / rate / total / currency
// / notes / client_contact_id).
//
// The transition is atomic: we read the current status inside the
// same tx (so RLS scopes both the read and the write to the same
// actor) and only emit the UPDATE if status='draft'. This keeps
// the "draft → sent" promotion idempotent under retry — a second
// concurrent request that lost the race sees status='sent' on its
// pre-read and returns ErrOfferStateInvalid, not a generic 500.
func SendOffer(ctx context.Context, pool *pgxpool.Pool, in SendOfferInput) (*Offer, error) {
	if err := validateSendOffer(in); err != nil {
		return nil, err
	}
	var out *Offer
	err := runTx(ctx, pool, in.ActorID, "client_write", in.RequestID, func(tx pgx.Tx) error {
		// Step 1: locate the offer under the lead's RLS view. The
		// FOR UPDATE lock serialises concurrent sends so two
		// browser tabs can't both transition the same row.
		var currentStatus string
		err := tx.QueryRow(ctx, `
			SELECT status::text
			FROM offers
			WHERE id = $1 AND event_id = $2
			FOR UPDATE`,
			in.OfferID, in.EventID,
		).Scan(&currentStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			// Either the offer doesn't exist, the event id is
			// wrong, or RLS hid the row from this lead. All three
			// collapse to the uniform-404 envelope (A9).
			return ErrUniformNotFound
		}
		if err != nil {
			return fmt.Errorf("clientsledger: load offer for send: %w", err)
		}
		if currentStatus != string(OfferDraft) {
			// Idempotent-by-design: a second send on an already-
			// sent offer is the 409 OFFER_FROZEN class, not a
			// 404 (the caller demonstrably can see the row, so
			// hiding behind 404 would be dishonest).
			return ErrOfferStateInvalid
		}
		// Step 2: promote. Status and sent_at are mutable in any
		// status per the 026 trigger; the lifecycle_sent_consistency
		// CHECK requires both to be set together once status
		// leaves draft, which is exactly what this UPDATE does.
		if _, err := tx.Exec(ctx, `
			UPDATE offers
			   SET status = 'sent', sent_at = NOW()
			 WHERE id = $1 AND event_id = $2 AND status = 'draft'`,
			in.OfferID, in.EventID,
		); err != nil {
			return fmt.Errorf("clientsledger: send offer: %w", err)
		}
		// Step 3: re-fetch the row in the same tx so the caller
		// gets the canonical post-transition snapshot — same shape
		// as CreateDraftOffer-then-ReadEvent would produce, but
		// without a second round trip.
		offer, err := loadOfferByID(ctx, tx, in.OfferID)
		if err != nil {
			return err
		}
		out = offer
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// loadOfferByID reads a single offer row by id under the current
// tx's RLS view. Returns ErrUniformNotFound if the row is hidden
// or doesn't exist. Used by SendOffer to fetch the post-transition
// snapshot; intentionally private so the public API doesn't grow
// a "load any offer" surface that bypasses the event-scoped
// authorization that lives in handlers.
func loadOfferByID(ctx context.Context, tx pgx.Tx, offerID uuid.UUID) (*Offer, error) {
	var o Offer
	err := tx.QueryRow(ctx, `
		SELECT id, event_id, client_contact_id, plan_type::text,
		       estimated_headcount, rate_per_person_cents, currency,
		       original_total_cents, COALESCE(notes, ''), status::text,
		       sent_at, accepted_at, COALESCE(accepted_by_name, ''),
		       COALESCE(accepted_by_method, ''), declined_at, withdrawn_at,
		       prepaid_at, created_at, created_by
		FROM offers
		WHERE id = $1`, offerID,
	).Scan(
		&o.ID, &o.EventID, &o.ClientContactID, &o.PlanType,
		&o.EstimatedHeadcount, &o.RatePerPersonCents, &o.CurrencyCode,
		&o.OriginalTotalCents, &o.Notes, &o.Status,
		&o.SentAt, &o.AcceptedAt, &o.AcceptedByName,
		&o.AcceptedByMethod, &o.DeclinedAt, &o.WithdrawnAt,
		&o.PrepaidAt, &o.CreatedAt, &o.CreatedBy,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrUniformNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("clientsledger: load offer by id: %w", err)
	}
	return &o, nil
}

// ---- Read flows (commit C) ----

// ListClients returns the lead's full client list with per-row
// aggregate metadata (primary contact summary, event count,
// latest offer if any). Bulk-read surface; no audit row per A8.
func ListClients(ctx context.Context, pool *pgxpool.Pool, actorID, requestID uuid.UUID) ([]ClientListItem, error) {
	var items []ClientListItem
	err := runTx(ctx, pool, actorID, "client_view", requestID, func(tx pgx.Tx) error {
		// One round-trip with LATERAL joins for the per-org
		// aggregates. Latest offer ranked: accepted (3) > sent
		// (2) > the rest (1), tiebroken by created_at DESC.
		rows, err := tx.Query(ctx, `
			SELECT
				co.id, co.name, co.created_at, co.created_by,
				pc.id, pc.name, pc.title, COALESCE(pc.email, ''), pc.contractor_visible, pc.is_primary, pc.created_at, pc.created_by,
				ec.event_count,
				le.id, le.event_id, le.client_contact_id, le.plan_type,
				le.estimated_headcount, le.rate_per_person_cents, le.currency,
				le.original_total_cents, COALESCE(le.notes, ''), le.status,
				le.sent_at, le.accepted_at, COALESCE(le.accepted_by_name, ''),
				COALESCE(le.accepted_by_method, ''), le.declined_at, le.withdrawn_at,
				le.prepaid_at, le.created_at, le.created_by,
				le.event_name
			FROM client_orgs co
			LEFT JOIN LATERAL (
				SELECT * FROM client_contacts
				WHERE client_org_id = co.id AND is_primary = true AND redacted_at IS NULL
				LIMIT 1
			) pc ON TRUE
			LEFT JOIN LATERAL (
				SELECT count(*)::int AS event_count
				FROM events WHERE client_org_id = co.id AND redacted_at IS NULL
			) ec ON TRUE
			LEFT JOIN LATERAL (
				SELECT o.*, ev.name AS event_name
				FROM offers o
				JOIN events ev ON ev.id = o.event_id
				WHERE ev.client_org_id = co.id
				ORDER BY
					CASE o.status
						WHEN 'accepted' THEN 3
						WHEN 'sent' THEN 2
						ELSE 1
					END DESC,
					o.created_at DESC
				LIMIT 1
			) le ON TRUE
			WHERE co.redacted_at IS NULL
			ORDER BY co.created_at DESC`)
		if err != nil {
			return fmt.Errorf("clientsledger: list clients: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var item ClientListItem
			var contact ClientContact
			var contactID, contactCreatedBy *uuid.UUID
			var contactName, contactTitle, contactEmail *string
			var contactVisible, contactPrimary *bool
			var contactCreatedAt *time.Time
			var eventCount *int
			var offer Offer
			var offerID *uuid.UUID
			var offerEventID, offerContactID, offerCreatedBy *uuid.UUID
			var offerPlan, offerStatus, offerCurrency *string
			var offerEstHC, offerRate, offerTotal *int
			var offerNotes, offerAcceptedByName, offerAcceptedByMethod *string
			var offerSentAt, offerAcceptedAt, offerDeclinedAt, offerWithdrawnAt, offerPrepaidAt, offerCreatedAt *time.Time
			var offerEventName *string

			if err := rows.Scan(
				&item.Org.ID, &item.Org.Name, &item.Org.CreatedAt, &item.Org.CreatedBy,
				&contactID, &contactName, &contactTitle, &contactEmail, &contactVisible, &contactPrimary, &contactCreatedAt, &contactCreatedBy,
				&eventCount,
				&offerID, &offerEventID, &offerContactID, &offerPlan,
				&offerEstHC, &offerRate, &offerCurrency,
				&offerTotal, &offerNotes, &offerStatus,
				&offerSentAt, &offerAcceptedAt, &offerAcceptedByName,
				&offerAcceptedByMethod, &offerDeclinedAt, &offerWithdrawnAt,
				&offerPrepaidAt, &offerCreatedAt, &offerCreatedBy,
				&offerEventName,
			); err != nil {
				return fmt.Errorf("clientsledger: scan list row: %w", err)
			}
			if contactID != nil {
				contact = ClientContact{
					ID:                *contactID,
					ClientOrgID:       item.Org.ID,
					Name:              derefString(contactName),
					Title:             derefString(contactTitle),
					Email:             derefString(contactEmail),
					ContractorVisible: derefBool(contactVisible),
					IsPrimary:         derefBool(contactPrimary),
					CreatedAt:         derefTime(contactCreatedAt),
					CreatedBy:         derefUUID(contactCreatedBy),
				}
				item.PrimaryContact = &contact
			}
			if eventCount != nil {
				item.EventCount = *eventCount
			}
			if offerID != nil {
				offer = Offer{
					ID:                 *offerID,
					EventID:            derefUUID(offerEventID),
					ClientContactID:    derefUUID(offerContactID),
					PlanType:           PlanType(derefString(offerPlan)),
					EstimatedHeadcount: derefInt(offerEstHC),
					RatePerPersonCents: derefInt(offerRate),
					CurrencyCode:       derefString(offerCurrency),
					OriginalTotalCents: derefInt(offerTotal),
					Notes:              derefString(offerNotes),
					Status:             OfferStatus(derefString(offerStatus)),
					SentAt:             offerSentAt,
					AcceptedAt:         offerAcceptedAt,
					AcceptedByName:     derefString(offerAcceptedByName),
					AcceptedByMethod:   derefString(offerAcceptedByMethod),
					DeclinedAt:         offerDeclinedAt,
					WithdrawnAt:        offerWithdrawnAt,
					PrepaidAt:          offerPrepaidAt,
					CreatedAt:          derefTime(offerCreatedAt),
					CreatedBy:          derefUUID(offerCreatedBy),
				}
				item.LatestOffer = &offer
				item.LatestEventName = derefString(offerEventName)
			}
			items = append(items, item)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

// ReadClient returns the client + its active contacts + its
// active events with each event's latest offer summary.
// Bulk-shape read per A8 — no audit row at this layer.
func ReadClient(ctx context.Context, pool *pgxpool.Pool, actorID, requestID, clientOrgID uuid.UUID) (*ClientDetail, error) {
	var detail ClientDetail
	err := runTx(ctx, pool, actorID, "client_view", requestID, func(tx pgx.Tx) error {
		// Org row. ErrUniformNotFound if RLS denies or no row.
		row := tx.QueryRow(ctx, `
			SELECT id, name, created_at, created_by
			FROM client_orgs WHERE id = $1 AND redacted_at IS NULL`, clientOrgID)
		if err := row.Scan(&detail.Org.ID, &detail.Org.Name, &detail.Org.CreatedAt, &detail.Org.CreatedBy); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrUniformNotFound
			}
			return fmt.Errorf("clientsledger: load client_org: %w", err)
		}
		// Contacts.
		crows, err := tx.Query(ctx, `
			SELECT id, name, COALESCE(title, ''), COALESCE(email, ''),
			       contractor_visible, is_primary, created_at, created_by
			FROM client_contacts
			WHERE client_org_id = $1 AND redacted_at IS NULL
			ORDER BY is_primary DESC, created_at ASC`, clientOrgID)
		if err != nil {
			return fmt.Errorf("clientsledger: load contacts: %w", err)
		}
		defer crows.Close()
		for crows.Next() {
			var c ClientContact
			c.ClientOrgID = clientOrgID
			if err := crows.Scan(&c.ID, &c.Name, &c.Title, &c.Email,
				&c.ContractorVisible, &c.IsPrimary, &c.CreatedAt, &c.CreatedBy); err != nil {
				return fmt.Errorf("clientsledger: scan contact: %w", err)
			}
			detail.Contacts = append(detail.Contacts, c)
		}
		if err := crows.Err(); err != nil {
			return err
		}
		// Events + latest-offer summary per event. ORDER BY
		// created_at DESC so the newest event sits on top.
		erows, err := tx.Query(ctx, `
			SELECT
				ev.id, ev.name, ev.timing_text, ev.status, ev.actual_headcount,
				ev.created_at, ev.created_by,
				le.id, le.plan_type, le.estimated_headcount, le.rate_per_person_cents,
				le.currency, le.original_total_cents, COALESCE(le.notes, ''),
				le.status, le.sent_at, le.accepted_at,
				COALESCE(le.accepted_by_name, ''), COALESCE(le.accepted_by_method, ''),
				le.declined_at, le.withdrawn_at, le.prepaid_at, le.created_at,
				le.client_contact_id, le.created_by
			FROM events ev
			LEFT JOIN LATERAL (
				SELECT * FROM offers
				WHERE event_id = ev.id
				ORDER BY
					CASE status
						WHEN 'accepted' THEN 3
						WHEN 'sent' THEN 2
						ELSE 1
					END DESC,
					created_at DESC
				LIMIT 1
			) le ON TRUE
			WHERE ev.client_org_id = $1 AND ev.redacted_at IS NULL
			ORDER BY ev.created_at DESC`, clientOrgID)
		if err != nil {
			return fmt.Errorf("clientsledger: load events: %w", err)
		}
		defer erows.Close()
		for erows.Next() {
			var item EventListItem
			item.Event.ClientOrgID = clientOrgID
			var actualHC *int
			var offerID *uuid.UUID
			var offerPlan, offerStatus, offerCurrency, offerAcceptedByName, offerAcceptedByMethod, offerNotes *string
			var offerEstHC, offerRate, offerTotal *int
			var offerSentAt, offerAcceptedAt, offerDeclinedAt, offerWithdrawnAt, offerPrepaidAt, offerCreatedAt *time.Time
			var offerContactID, offerCreatedBy *uuid.UUID
			if err := erows.Scan(
				&item.Event.ID, &item.Event.Name, &item.Event.TimingText,
				&item.Event.Status, &actualHC,
				&item.Event.CreatedAt, &item.Event.CreatedBy,
				&offerID, &offerPlan, &offerEstHC, &offerRate,
				&offerCurrency, &offerTotal, &offerNotes,
				&offerStatus, &offerSentAt, &offerAcceptedAt,
				&offerAcceptedByName, &offerAcceptedByMethod,
				&offerDeclinedAt, &offerWithdrawnAt, &offerPrepaidAt, &offerCreatedAt,
				&offerContactID, &offerCreatedBy,
			); err != nil {
				return fmt.Errorf("clientsledger: scan event: %w", err)
			}
			item.Event.ActualHeadcount = actualHC
			if offerID != nil {
				item.LatestOffer = &Offer{
					ID:                 *offerID,
					EventID:            item.Event.ID,
					ClientContactID:    derefUUID(offerContactID),
					PlanType:           PlanType(derefString(offerPlan)),
					EstimatedHeadcount: derefInt(offerEstHC),
					RatePerPersonCents: derefInt(offerRate),
					CurrencyCode:       derefString(offerCurrency),
					OriginalTotalCents: derefInt(offerTotal),
					Notes:              derefString(offerNotes),
					Status:             OfferStatus(derefString(offerStatus)),
					SentAt:             offerSentAt,
					AcceptedAt:         offerAcceptedAt,
					AcceptedByName:     derefString(offerAcceptedByName),
					AcceptedByMethod:   derefString(offerAcceptedByMethod),
					DeclinedAt:         offerDeclinedAt,
					WithdrawnAt:        offerWithdrawnAt,
					PrepaidAt:          offerPrepaidAt,
					CreatedAt:          derefTime(offerCreatedAt),
					CreatedBy:          derefUUID(offerCreatedBy),
				}
			}
			detail.Events = append(detail.Events, item)
		}
		return erows.Err()
	})
	if err != nil {
		return nil, err
	}
	return &detail, nil
}

// ReadEvent returns one event with all its offers (drafts +
// post-draft). Commit C uses this for the lead-only event detail
// page. Per A8 this is an audited read in the API layer (the
// handler wraps it in audit.ReadRecord under client_view).
func ReadEvent(ctx context.Context, pool *pgxpool.Pool, actorID, requestID, eventID uuid.UUID) (*EventDetail, error) {
	var detail EventDetail
	err := runTx(ctx, pool, actorID, "client_view", requestID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT ev.id, ev.client_org_id, ev.name, ev.timing_text, ev.status,
			       ev.actual_headcount, ev.created_at, ev.created_by,
			       co.id, co.name, co.created_at, co.created_by
			FROM events ev
			JOIN client_orgs co ON co.id = ev.client_org_id
			WHERE ev.id = $1 AND ev.redacted_at IS NULL AND co.redacted_at IS NULL`,
			eventID)
		var actualHC *int
		if err := row.Scan(
			&detail.Event.ID, &detail.Event.ClientOrgID, &detail.Event.Name,
			&detail.Event.TimingText, &detail.Event.Status, &actualHC,
			&detail.Event.CreatedAt, &detail.Event.CreatedBy,
			&detail.Client.ID, &detail.Client.Name, &detail.Client.CreatedAt, &detail.Client.CreatedBy,
		); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrUniformNotFound
			}
			return fmt.Errorf("clientsledger: load event: %w", err)
		}
		detail.Event.ActualHeadcount = actualHC
		// Primary contact (one per org by convention).
		crow := tx.QueryRow(ctx, `
			SELECT id, name, COALESCE(title, ''), COALESCE(email, ''),
			       contractor_visible, is_primary, created_at, created_by
			FROM client_contacts
			WHERE client_org_id = $1 AND is_primary = true AND redacted_at IS NULL
			LIMIT 1`, detail.Client.ID)
		var c ClientContact
		c.ClientOrgID = detail.Client.ID
		if err := crow.Scan(&c.ID, &c.Name, &c.Title, &c.Email,
			&c.ContractorVisible, &c.IsPrimary, &c.CreatedAt, &c.CreatedBy); err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("clientsledger: load primary contact: %w", err)
			}
		} else {
			detail.Contact = &c
		}
		// All offers for the event, newest first.
		orows, err := tx.Query(ctx, `
			SELECT id, event_id, client_contact_id, plan_type,
			       estimated_headcount, rate_per_person_cents, currency,
			       original_total_cents, COALESCE(notes, ''), status,
			       sent_at, accepted_at, COALESCE(accepted_by_name, ''),
			       COALESCE(accepted_by_method, ''), declined_at, withdrawn_at,
			       prepaid_at, created_at, created_by
			FROM offers
			WHERE event_id = $1
			ORDER BY created_at DESC`, eventID)
		if err != nil {
			return fmt.Errorf("clientsledger: load offers: %w", err)
		}
		defer orows.Close()
		for orows.Next() {
			var o Offer
			if err := orows.Scan(&o.ID, &o.EventID, &o.ClientContactID, &o.PlanType,
				&o.EstimatedHeadcount, &o.RatePerPersonCents, &o.CurrencyCode,
				&o.OriginalTotalCents, &o.Notes, &o.Status,
				&o.SentAt, &o.AcceptedAt, &o.AcceptedByName,
				&o.AcceptedByMethod, &o.DeclinedAt, &o.WithdrawnAt,
				&o.PrepaidAt, &o.CreatedAt, &o.CreatedBy); err != nil {
				return fmt.Errorf("clientsledger: scan offer: %w", err)
			}
			detail.Offers = append(detail.Offers, o)
		}
		if err := orows.Err(); err != nil {
			return err
		}

		// E: active contractor assignments. Joined to people to
		// surface the contractor's display name in the lead UI.
		// The event_assignments_lead_select RLS policy gates this
		// to assignments under events the actor owns; cross-lead
		// rows are invisible.
		arows, err := tx.Query(ctx, `
			SELECT ea.event_id, ea.contractor_id, COALESCE(p.display_name, ''),
			       ea.assigned_by, ea.assigned_at, COALESCE(ea.role_label, ''),
			       ea.ended_at
			FROM event_assignments ea
			JOIN people p ON p.id = ea.contractor_id
			WHERE ea.event_id = $1 AND ea.ended_at IS NULL
			ORDER BY ea.assigned_at ASC`, eventID)
		if err != nil {
			return fmt.Errorf("clientsledger: load assignments: %w", err)
		}
		defer arows.Close()
		for arows.Next() {
			var a EventAssignment
			if err := arows.Scan(&a.EventID, &a.ContractorID, &a.ContractorName,
				&a.AssignedBy, &a.AssignedAt, &a.RoleLabel, &a.EndedAt); err != nil {
				return fmt.Errorf("clientsledger: scan assignment: %w", err)
			}
			detail.Assignments = append(detail.Assignments, a)
		}
		if err := arows.Err(); err != nil {
			return err
		}

		// F: ledger entries + invoice helper. loadLedgerEntries
		// returns rows visible under the actor's RLS view;
		// computeInvoiceHelper folds the latest applicable
		// entry into the projected total / signed delta.
		// The helper math runs over the live offer if one
		// exists — find it by scanning the offers slice we
		// already loaded. The "live" offer for the helper is
		// the one in sent/accepted; a draft-only event has no
		// helper math (CurrentProjectedTotalCents == 0).
		entries, err := loadLedgerEntries(ctx, tx, eventID)
		if err != nil {
			return err
		}
		detail.LedgerEntries = entries
		var live *Offer
		for i := range detail.Offers {
			if detail.Offers[i].Status == OfferSent || detail.Offers[i].Status == OfferAccepted {
				live = &detail.Offers[i]
				break
			}
		}
		if live != nil {
			detail.Invoice = computeInvoiceHelper(*live, entries)
		}
		// else: leave InvoiceHelper zero-valued. The handler
		// surfaces zeros as-is; the UI shows "—" placeholders.
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &detail, nil
}

// ---- input validators ----

func validateCreateClient(in CreateClientInput) error {
	if in.ActorID == uuid.Nil {
		return fmt.Errorf("%w: ActorID required", ErrInvalidInput)
	}
	if in.RequestID == uuid.Nil {
		return fmt.Errorf("%w: RequestID required", ErrInvalidInput)
	}
	if strings.TrimSpace(in.Name) == "" {
		return fmt.Errorf("%w: client name required", ErrInvalidInput)
	}
	if len(in.Name) > 200 {
		return fmt.Errorf("%w: client name too long (>200)", ErrInvalidInput)
	}
	return nil
}

func validateAddContact(in AddContactInput) error {
	if in.ActorID == uuid.Nil {
		return fmt.Errorf("%w: ActorID required", ErrInvalidInput)
	}
	if in.RequestID == uuid.Nil {
		return fmt.Errorf("%w: RequestID required", ErrInvalidInput)
	}
	if in.ClientOrgID == uuid.Nil {
		return fmt.Errorf("%w: ClientOrgID required", ErrInvalidInput)
	}
	if strings.TrimSpace(in.Name) == "" {
		return fmt.Errorf("%w: contact name required", ErrInvalidInput)
	}
	return nil
}

func validateCreateEvent(in CreateEventInput) error {
	if in.ActorID == uuid.Nil {
		return fmt.Errorf("%w: ActorID required", ErrInvalidInput)
	}
	if in.RequestID == uuid.Nil {
		return fmt.Errorf("%w: RequestID required", ErrInvalidInput)
	}
	if in.ClientOrgID == uuid.Nil {
		return fmt.Errorf("%w: ClientOrgID required", ErrInvalidInput)
	}
	if strings.TrimSpace(in.Name) == "" {
		return fmt.Errorf("%w: event name required", ErrInvalidInput)
	}
	if strings.TrimSpace(in.TimingText) == "" {
		return fmt.Errorf("%w: event timing required", ErrInvalidInput)
	}
	return nil
}

func validateCreateDraftOffer(in CreateDraftOfferInput) error {
	if in.ActorID == uuid.Nil {
		return fmt.Errorf("%w: ActorID required", ErrInvalidInput)
	}
	if in.RequestID == uuid.Nil {
		return fmt.Errorf("%w: RequestID required", ErrInvalidInput)
	}
	if in.EventID == uuid.Nil {
		return fmt.Errorf("%w: EventID required", ErrInvalidInput)
	}
	if in.ClientContactID == uuid.Nil {
		return fmt.Errorf("%w: ClientContactID required", ErrInvalidInput)
	}
	if !in.PlanType.IsValid() {
		return fmt.Errorf("%w: plan_type must be concierge or concierge_plus", ErrInvalidInput)
	}
	if in.EstimatedHeadcount <= 0 {
		return fmt.Errorf("%w: estimated_headcount must be > 0", ErrInvalidInput)
	}
	if in.RatePerPersonCents <= 0 {
		return fmt.Errorf("%w: rate_per_person_cents must be > 0", ErrInvalidInput)
	}
	return nil
}

func validateSendOffer(in SendOfferInput) error {
	if in.ActorID == uuid.Nil {
		return fmt.Errorf("%w: ActorID required", ErrInvalidInput)
	}
	if in.RequestID == uuid.Nil {
		return fmt.Errorf("%w: RequestID required", ErrInvalidInput)
	}
	if in.EventID == uuid.Nil {
		return fmt.Errorf("%w: EventID required", ErrInvalidInput)
	}
	if in.OfferID == uuid.Nil {
		return fmt.Errorf("%w: OfferID required", ErrInvalidInput)
	}
	return nil
}

// safeMultiplyCents multiplies headcount × rate with overflow
// detection. Returns ErrMoneyMath when the result would exceed
// INT32 (the DB column type is INT). Even huge realistic offers
// (10k headcount × $10,000/person = $100m = 10 billion cents)
// fit in int32 (max ~2.1 billion cents = $21m). So we cap at
// MaxInt32 and report overflow.
func safeMultiplyCents(headcount, rate int) (int, error) {
	if headcount <= 0 || rate <= 0 {
		return 0, fmt.Errorf("%w: headcount and rate must both be positive", ErrMoneyMath)
	}
	const maxInt32 = math.MaxInt32
	if rate > maxInt32/headcount {
		return 0, fmt.Errorf("%w: original_total_cents would overflow INT (hc=%d × rate=%d)",
			ErrMoneyMath, headcount, rate)
	}
	return headcount * rate, nil
}

// ---- scan helpers ----

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func derefBool(p *bool) bool {
	if p == nil {
		return false
	}
	return *p
}

func derefTime(p *time.Time) time.Time {
	if p == nil {
		return time.Time{}
	}
	return *p
}

func derefUUID(p *uuid.UUID) uuid.UUID {
	if p == nil {
		return uuid.Nil
	}
	return *p
}
