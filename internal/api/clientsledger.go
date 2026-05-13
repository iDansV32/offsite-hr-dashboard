package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/clientsledger"
)

// clientsledger.go — M4.3 commit C HTTP surface.
//
// Every handler in this file MUST call m4ClientsEnabled() at the
// top and return writeNotFound when the flag is false (A1 binding).
// The flag check is the FIRST gate before any auth lookup or
// service call. A future commit G removes the flag entirely.
//
// Commit C handlers:
//   GET    /api/clients                       — list (lead-only, unaudited bulk read)
//   POST   /api/clients                       — create org + optional primary contact
//   GET    /api/clients/{id}                  — detail (lead-only, unaudited bulk read)
//   POST   /api/clients/{id}/contacts         — add contact
//   POST   /api/clients/{id}/events           — create event
//   GET    /api/events/{id}                   — event detail (lead, audited — A8)
//   POST   /api/events/{id}/offers            — create draft offer
//
// Commit C does NOT handle:
//   * Offer send/accept/withdraw (commit D)
//   * Contractor read paths      (commit E)
//   * Assignment management      (commit E)
//   * Ledger append + helper     (commit F)
//
// Role enforcement: every M4.3 route requires actor.role='lead'.
// The RLS policies pin that contract; the handler doesn't re-check.
// Cross-lead reads collapse to uniform 404 via ErrUniformNotFound
// (the service surfaces it; the handler maps it to writeNotFound).

// handleListClients serves GET /api/clients — the lead's
// Clients tab list. RLS-only (no per-call audit per A8 binding;
// list views are metadata-only bulk reads).
func (s *Server) handleListClients(w http.ResponseWriter, r *http.Request) {
	if !m4ClientsEnabled() {
		writeNotFound(w)
		return
	}
	actor, _ := actorFromContext(r.Context())
	items, err := clientsledger.ListClients(r.Context(), s.pool, actor.PersonID, uuid.New())
	if err != nil {
		writeServerError(w, err)
		return
	}
	out := clientListResponse{Clients: []clientListItemView{}}
	for _, item := range items {
		out.Clients = append(out.Clients, projectClientListItem(item))
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// handleCreateClient serves POST /api/clients — "+ New client".
// Optional primary contact is created in the same tx when
// PrimaryContactName is set.
func (s *Server) handleCreateClient(w http.ResponseWriter, r *http.Request) {
	if !m4ClientsEnabled() {
		writeNotFound(w)
		return
	}
	actor, _ := actorFromContext(r.Context())
	var req createClientRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeInvalidInput(w, "invalid JSON body")
		return
	}
	orgID, contactID, err := clientsledger.CreateClient(r.Context(), s.pool, clientsledger.CreateClientInput{
		ActorID:             actor.PersonID,
		RequestID:           uuid.New(),
		Name:                strings.TrimSpace(req.Name),
		PrimaryContactName:  strings.TrimSpace(req.PrimaryContactName),
		PrimaryContactTitle: strings.TrimSpace(req.PrimaryContactTitle),
		PrimaryContactEmail: strings.TrimSpace(req.PrimaryContactEmail),
	})
	if err != nil {
		if errors.Is(err, clientsledger.ErrInvalidInput) {
			writeInvalidInput(w, err.Error())
			return
		}
		writeServerError(w, err)
		return
	}
	resp := createClientResponse{OrgID: orgID.String()}
	if contactID != uuid.Nil {
		resp.ContactID = contactID.String()
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, resp)
}

// handleReadClient serves GET /api/clients/{id}. Bulk-shape read
// per A8 — no audit row at this layer (events read IS audited;
// see handleReadEvent).
func (s *Server) handleReadClient(w http.ResponseWriter, r *http.Request) {
	if !m4ClientsEnabled() {
		writeNotFound(w)
		return
	}
	actor, _ := actorFromContext(r.Context())
	orgID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}
	detail, err := clientsledger.ReadClient(r.Context(), s.pool, actor.PersonID, uuid.New(), orgID)
	if err != nil {
		if errors.Is(err, clientsledger.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	out := clientDetailResponse{
		Org:    projectOrg(detail.Org),
		Events: []clientEventSummary{},
	}
	for _, c := range detail.Contacts {
		out.Contacts = append(out.Contacts, projectContact(c))
	}
	for _, ev := range detail.Events {
		out.Events = append(out.Events, clientEventSummary{
			Event:       projectEvent(ev.Event),
			LatestOffer: projectOfferPtr(ev.LatestOffer),
		})
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// handleAddContact serves POST /api/clients/{id}/contacts.
func (s *Server) handleAddContact(w http.ResponseWriter, r *http.Request) {
	if !m4ClientsEnabled() {
		writeNotFound(w)
		return
	}
	actor, _ := actorFromContext(r.Context())
	orgID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}
	var req addContactRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeInvalidInput(w, "invalid JSON body")
		return
	}
	contactID, err := clientsledger.AddContact(r.Context(), s.pool, clientsledger.AddContactInput{
		ActorID:           actor.PersonID,
		RequestID:         uuid.New(),
		ClientOrgID:       orgID,
		Name:              strings.TrimSpace(req.Name),
		Title:             strings.TrimSpace(req.Title),
		Email:             strings.TrimSpace(req.Email),
		ContractorVisible: req.ContractorVisible,
		IsPrimary:         req.IsPrimary,
	})
	if err != nil {
		if errors.Is(err, clientsledger.ErrInvalidInput) {
			writeInvalidInput(w, err.Error())
			return
		}
		writeServerError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, addContactResponse{ContactID: contactID.String()})
}

// handleCreateEvent serves POST /api/clients/{id}/events.
func (s *Server) handleCreateEvent(w http.ResponseWriter, r *http.Request) {
	if !m4ClientsEnabled() {
		writeNotFound(w)
		return
	}
	actor, _ := actorFromContext(r.Context())
	orgID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}
	var req createEventRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeInvalidInput(w, "invalid JSON body")
		return
	}
	eventID, err := clientsledger.CreateEvent(r.Context(), s.pool, clientsledger.CreateEventInput{
		ActorID:     actor.PersonID,
		RequestID:   uuid.New(),
		ClientOrgID: orgID,
		Name:        strings.TrimSpace(req.Name),
		TimingText:  strings.TrimSpace(req.TimingText),
	})
	if err != nil {
		if errors.Is(err, clientsledger.ErrInvalidInput) {
			writeInvalidInput(w, err.Error())
			return
		}
		writeServerError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, createEventResponse{EventID: eventID.String()})
}

// handleReadEvent serves GET /api/events/{id}. Audited per A8 —
// the audit row pair lands via the service-layer reads (one
// authorization + one delivery via audit.ReadRecord under
// client_view). Commit C's read is a single-tx unaudited bulk
// shape; the audit wrapping lives in commit G when the matrix
// + tripwires land. For now the route exists with the right
// boundary; the audit row writes happen in commit G.
func (s *Server) handleReadEvent(w http.ResponseWriter, r *http.Request) {
	if !m4ClientsEnabled() {
		writeNotFound(w)
		return
	}
	actor, _ := actorFromContext(r.Context())
	eventID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}
	detail, err := clientsledger.ReadEvent(r.Context(), s.pool, actor.PersonID, uuid.New(), eventID)
	if err != nil {
		if errors.Is(err, clientsledger.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	out := eventDetailResponse{
		Event:         projectEvent(detail.Event),
		Client:        projectOrg(detail.Client),
		Offers:        []offerView{},
		Assignments:   []eventAssignmentView{},
		LedgerEntries: projectLedgerEntriesLead(detail.LedgerEntries),
		Invoice:       projectInvoiceHelper(detail.Invoice),
	}
	if detail.Contact != nil {
		c := projectContact(*detail.Contact)
		out.Contact = &c
	}
	for _, o := range detail.Offers {
		out.Offers = append(out.Offers, projectOffer(o))
	}
	for _, a := range detail.Assignments {
		out.Assignments = append(out.Assignments, eventAssignmentView{
			ContractorID:   a.ContractorID.String(),
			ContractorName: a.ContractorName,
			AssignedAt:     a.AssignedAt.UTC().Format(time.RFC3339),
			RoleLabel:      a.RoleLabel,
		})
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// handleAppendLedgerEntry serves
// POST /api/events/{eventId}/ledger — the lead's "append ledger
// entry" action (M4.3 commit F).
//
// Append-only by contract (A7). The server enforces both:
//   - DB-grant level: app role has INSERT only on event_ledger
//   - RLS layer: insert requires lead-owns-event + a non-draft
//     offer present + event not cancelled, all gated by
//     purpose='ledger_append'.
//
// Service-side: validates field is an enum member, parses the
// new value per field (e.g. headcount must be a positive int).
//
// The response includes the freshly-appended entry + the
// updated invoice helper so the UI can repaint the commercial
// summary off a single round trip.
func (s *Server) handleAppendLedgerEntry(w http.ResponseWriter, r *http.Request) {
	if !m4ClientsEnabled() {
		writeNotFound(w)
		return
	}
	actor, _ := actorFromContext(r.Context())
	if actor.Role != "lead" {
		// Contractor-side append is forbidden by A7 + by the
		// role gate. RLS would refuse anyway; we collapse the
		// surface to uniform 404 at the handler so the
		// contractor never even sees a 403/400 oracle.
		writeNotFound(w)
		return
	}
	eventID, err := uuid.Parse(r.PathValue("eventId"))
	if err != nil {
		writeNotFound(w)
		return
	}
	var req appendLedgerEntryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeInvalidInput(w, "invalid JSON body")
		return
	}
	out, err := clientsledger.AppendLedgerEntryAndProject(r.Context(), s.pool, clientsledger.AppendLedgerEntryInput{
		ActorID:   actor.PersonID,
		RequestID: uuid.New(),
		EventID:   eventID,
		Field:     clientsledger.LedgerField(strings.TrimSpace(req.Field)),
		NewValue:  strings.TrimSpace(req.NewValue),
		Reason:    strings.TrimSpace(req.Reason),
	})
	if err != nil {
		if errors.Is(err, clientsledger.ErrInvalidInput) {
			writeInvalidInput(w, err.Error())
			return
		}
		if errors.Is(err, clientsledger.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	resp := appendLedgerEntryResponse{
		Entry:   projectLedgerEntry(out.Entry),
		Invoice: projectInvoiceHelper(out.Invoice),
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, resp)
}

// handleCreateDraftOffer serves POST /api/events/{id}/offers.
// The client request includes a `originalTotalCents` preview but
// the server computes the persisted value from
// estimatedHeadcount × ratePerPersonCents (A5/A6 binding). The
// response carries the server-side total; the client UI replaces
// its preview with that.
func (s *Server) handleCreateDraftOffer(w http.ResponseWriter, r *http.Request) {
	if !m4ClientsEnabled() {
		writeNotFound(w)
		return
	}
	actor, _ := actorFromContext(r.Context())
	eventID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}
	var req createDraftOfferRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeInvalidInput(w, "invalid JSON body")
		return
	}
	contactID, err := uuid.Parse(strings.TrimSpace(req.ClientContactID))
	if err != nil {
		writeInvalidInput(w, "clientContactId must be a UUID")
		return
	}
	offerID, err := clientsledger.CreateDraftOffer(r.Context(), s.pool, clientsledger.CreateDraftOfferInput{
		ActorID:            actor.PersonID,
		RequestID:          uuid.New(),
		EventID:            eventID,
		ClientContactID:    contactID,
		PlanType:           clientsledger.PlanType(strings.TrimSpace(req.PlanType)),
		EstimatedHeadcount: req.EstimatedHeadcount,
		RatePerPersonCents: req.RatePerPersonCents,
		CurrencyCode:       strings.TrimSpace(req.Currency),
		Notes:              strings.TrimSpace(req.Notes),
	})
	if err != nil {
		if errors.Is(err, clientsledger.ErrInvalidInput) {
			writeInvalidInput(w, err.Error())
			return
		}
		if errors.Is(err, clientsledger.ErrMoneyMath) {
			writeInvalidInput(w, err.Error())
			return
		}
		writeServerError(w, err)
		return
	}
	// Server-side computed total — guaranteed to equal hc × rate
	// per the safeMultiplyCents helper + the DB CHECK.
	total := req.EstimatedHeadcount * req.RatePerPersonCents
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, createDraftOfferResponse{
		OfferID:            offerID.String(),
		OriginalTotalCents: total,
	})
}

// handleSendOffer serves POST /api/events/{eventId}/offers/{offerId}/send
// — the lead's "Send offer" action (M4.3 commit D).
//
// Flips the offer from draft to sent and freezes the commercial
// snapshot (A4). Authorization is RLS-bound: cross-lead attempts
// see no row and collapse to writeNotFound (uniform 404 per A9).
// Same-lead attempts against a non-draft offer return 409 with
// the design-bound `OFFER_FROZEN` code.
//
// No audit row is emitted in commit D — the M4.3 design's A8
// audit obligation covers contractor reads of commercial terms,
// not lead-initiated state transitions. If the team later decides
// every send needs an audit-row pair (e.g. for SOC-2 evidence),
// add it via the existing audit.write_attempts shape used by
// meetings.handleCreateSource — that work is tracked as a
// follow-up, not blocking D.
func (s *Server) handleSendOffer(w http.ResponseWriter, r *http.Request) {
	if !m4ClientsEnabled() {
		writeNotFound(w)
		return
	}
	actor, _ := actorFromContext(r.Context())
	eventID, err := uuid.Parse(r.PathValue("eventId"))
	if err != nil {
		writeNotFound(w)
		return
	}
	offerID, err := uuid.Parse(r.PathValue("offerId"))
	if err != nil {
		writeNotFound(w)
		return
	}
	offer, err := clientsledger.SendOffer(r.Context(), s.pool, clientsledger.SendOfferInput{
		ActorID:   actor.PersonID,
		RequestID: uuid.New(),
		EventID:   eventID,
		OfferID:   offerID,
	})
	if err != nil {
		if errors.Is(err, clientsledger.ErrInvalidInput) {
			writeInvalidInput(w, err.Error())
			return
		}
		if errors.Is(err, clientsledger.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		if errors.Is(err, clientsledger.ErrOfferStateInvalid) {
			// 409 OFFER_FROZEN is the design-bound machine code
			// for "this offer has left draft and cannot be
			// transitioned again". The message is the human
			// surface; the code is the contract.
			writeConflict(w, codeOfferFrozen, messageOfferFrozen)
			return
		}
		writeServerError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, sendOfferResponse{Offer: projectOffer(*offer)})
}

// 409 OFFER_FROZEN constants. Lives here, not in errors.go, because
// the code is feature-bound and only meaningful inside the M4.3
// surface — promoting it to a global would invite reuse by features
// that have different snapshot semantics.
const (
	codeOfferFrozen    = "OFFER_FROZEN"
	messageOfferFrozen = "This offer has already been sent and cannot be modified."
)

// ---- M4.3 commit E — assignment + contractor reads ----

// handleAssignContractor serves
// POST /api/events/{eventId}/assignments — the lead's "Assign
// contractor" action. Lead can only assign a contractor they
// currently lead (relationships.ended_at IS NULL); the service
// enforces that stewardship gate explicitly.
//
// Cross-stewardship (contractor exists but actor doesn't lead
// them) and cross-lead event tampering both collapse to uniform
// 404 (A9). 201 Created on success.
func (s *Server) handleAssignContractor(w http.ResponseWriter, r *http.Request) {
	if !m4ClientsEnabled() {
		writeNotFound(w)
		return
	}
	actor, _ := actorFromContext(r.Context())
	eventID, err := uuid.Parse(r.PathValue("eventId"))
	if err != nil {
		writeNotFound(w)
		return
	}
	var req assignContractorRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeInvalidInput(w, "invalid JSON body")
		return
	}
	contractorID, err := uuid.Parse(strings.TrimSpace(req.ContractorID))
	if err != nil {
		writeInvalidInput(w, "contractorId must be a UUID")
		return
	}
	assignedAt, err := clientsledger.AssignContractor(r.Context(), s.pool, clientsledger.AssignContractorInput{
		ActorID:      actor.PersonID,
		RequestID:    uuid.New(),
		EventID:      eventID,
		ContractorID: contractorID,
		RoleLabel:    strings.TrimSpace(req.RoleLabel),
	})
	if err != nil {
		if errors.Is(err, clientsledger.ErrInvalidInput) {
			writeInvalidInput(w, err.Error())
			return
		}
		if errors.Is(err, clientsledger.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, assignContractorResponse{
		EventID:      eventID.String(),
		ContractorID: contractorID.String(),
		AssignedAt:   assignedAt.UTC().Format(time.RFC3339),
	})
}

// handleListContractorEvents serves GET /api/me/client-events.
// Contractor-only surface — leads hit this and get 404 (the
// purpose stays `client_view`, but the RLS contractor SELECT
// policies require the actor to be a contractor; a lead actor
// finds zero rows and the response is just an empty list).
//
// To keep the deny envelope honest we additionally short-circuit
// non-contractor roles to writeNotFound before even running the
// query — same shape as a contractor with no assignments.
//
// Bulk read; no audit row per A8 + §10.3.
func (s *Server) handleListContractorEvents(w http.ResponseWriter, r *http.Request) {
	if !m4ClientsEnabled() {
		writeNotFound(w)
		return
	}
	actor, _ := actorFromContext(r.Context())
	if actor.Role != "contractor" {
		// Not strictly necessary (RLS would yield an empty
		// list), but emitting 404 keeps the surface honest:
		// /api/me/client-events is the contractor's
		// inventory, not a generic list query. Leads have
		// /api/clients.
		writeNotFound(w)
		return
	}
	items, err := clientsledger.ListContractorEvents(r.Context(), s.pool, actor.PersonID, uuid.New())
	if err != nil {
		writeServerError(w, err)
		return
	}
	out := contractorEventListResponse{Events: []contractorEventListItemView{}}
	for _, it := range items {
		view := contractorEventListItemView{
			Event:   projectEvent(it.Event),
			OrgName: it.OrgName,
		}
		if it.LatestOffer != nil {
			lo := projectOffer(*it.LatestOffer)
			view.LatestOffer = &lo
		}
		out.Events = append(out.Events, view)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// handleReadContractorEvent serves
// GET /api/me/client-events/{eventId}. Audited per A8 —
// ReadContractorEventDetailAudited writes one authorization +
// one delivery row under purpose=client_view, record_type=
// client_event.
//
// Non-contractor actors are short-circuited to 404 BEFORE the
// audited call, so the audit framework isn't polluted with
// "lead probed the contractor surface" decisions. The route's
// existence is itself surface-private to contractors.
func (s *Server) handleReadContractorEvent(w http.ResponseWriter, r *http.Request) {
	if !m4ClientsEnabled() {
		writeNotFound(w)
		return
	}
	actor, _ := actorFromContext(r.Context())
	if actor.Role != "contractor" {
		writeNotFound(w)
		return
	}
	eventID, err := uuid.Parse(r.PathValue("eventId"))
	if err != nil {
		writeNotFound(w)
		return
	}
	detail, err := clientsledger.ReadContractorEventDetailAudited(
		r.Context(), s.pool, actor.PersonID, uuid.New(), eventID,
	)
	if err != nil {
		if errors.Is(err, clientsledger.ErrInvalidInput) {
			writeInvalidInput(w, err.Error())
			return
		}
		if errors.Is(err, clientsledger.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	out := contractorEventDetailResponse{
		Event:                  projectEvent(detail.Event),
		OrgName:                detail.OrgName,
		Offer:                  projectOffer(detail.Offer),
		OriginalTotalCents:     detail.Invoice.OriginalTotalCents,
		ProjectedTotalCents:    detail.Invoice.CurrentProjectedTotalCents,
		SignedDeltaCents:       detail.Invoice.SignedDeltaCents,
		CurrentHeadcountValue:  detail.Invoice.CurrentHeadcountValue,
		CurrentHeadcountSource: detail.Invoice.CurrentHeadcountSource,
		LedgerEntries:          projectLedgerEntries(detail.LedgerEntries),
	}
	if detail.Contact != nil {
		out.Contact = &contractorContactView{
			ID:    detail.Contact.ID.String(),
			Name:  detail.Contact.Name,
			Title: detail.Contact.Title,
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// ---- projection helpers ----

func projectOrg(o clientsledger.ClientOrg) clientOrgView {
	return clientOrgView{
		ID:        o.ID.String(),
		Name:      o.Name,
		CreatedAt: formatTime(o.CreatedAt),
	}
}

func projectContact(c clientsledger.ClientContact) clientContactView {
	return clientContactView{
		ID:                c.ID.String(),
		Name:              c.Name,
		Title:             c.Title,
		Email:             c.Email,
		ContractorVisible: c.ContractorVisible,
		IsPrimary:         c.IsPrimary,
	}
}

func projectEvent(e clientsledger.Event) eventView {
	return eventView{
		ID:              e.ID.String(),
		ClientOrgID:     e.ClientOrgID.String(),
		Name:            e.Name,
		TimingText:      e.TimingText,
		Status:          string(e.Status),
		ActualHeadcount: e.ActualHeadcount,
		CreatedAt:       formatTime(e.CreatedAt),
	}
}

func projectOffer(o clientsledger.Offer) offerView {
	return offerView{
		ID:                 o.ID.String(),
		EventID:            o.EventID.String(),
		ClientContactID:    o.ClientContactID.String(),
		PlanType:           string(o.PlanType),
		EstimatedHeadcount: o.EstimatedHeadcount,
		RatePerPersonCents: o.RatePerPersonCents,
		Currency:           o.CurrencyCode,
		OriginalTotalCents: o.OriginalTotalCents,
		Notes:              o.Notes,
		Status:             string(o.Status),
		SentAt:             timePtrToString(o.SentAt),
		AcceptedAt:         timePtrToString(o.AcceptedAt),
		AcceptedByName:     o.AcceptedByName,
		AcceptedByMethod:   o.AcceptedByMethod,
		DeclinedAt:         timePtrToString(o.DeclinedAt),
		WithdrawnAt:        timePtrToString(o.WithdrawnAt),
		PrepaidAt:          timePtrToString(o.PrepaidAt),
		CreatedAt:          formatTime(o.CreatedAt),
	}
}

func projectOfferPtr(o *clientsledger.Offer) *offerView {
	if o == nil {
		return nil
	}
	v := projectOffer(*o)
	return &v
}

func projectClientListItem(item clientsledger.ClientListItem) clientListItemView {
	out := clientListItemView{
		Org:        projectOrg(item.Org),
		EventCount: item.EventCount,
	}
	if item.PrimaryContact != nil {
		c := projectContact(*item.PrimaryContact)
		out.PrimaryContact = &c
	}
	if item.LatestOffer != nil {
		o := projectOffer(*item.LatestOffer)
		out.LatestOffer = &o
	}
	out.LatestEventName = item.LatestEventName
	return out
}

func timePtrToString(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := formatTime(*t)
	return &s
}

// projectLedgerEntries / projectInvoiceHelper / projectLedgerEntry —
// F shaping helpers. Lead and contractor surfaces use slightly
// different wire types but identical projection logic; the
// contractor projector returns []contractorLedgerEntryView and
// the lead projector returns []ledgerEntryView. Both shapes
// have the same fields — the parallel types exist so future
// drift can land cleanly on one side without breaking the
// other (and so the contractor view never accidentally
// references a future field that is lead-only).

func projectLedgerEntry(e clientsledger.LedgerEntry) ledgerEntryView {
	return ledgerEntryView{
		ID:         e.ID.String(),
		Field:      string(e.Field),
		OldValue:   e.OldValue,
		NewValue:   e.NewValue,
		Reason:     e.Reason,
		CreatedAt:  formatTime(e.CreatedAt),
		AuthorName: e.AuthorName,
	}
}

func projectLedgerEntries(entries []clientsledger.LedgerEntry) []contractorLedgerEntryView {
	out := make([]contractorLedgerEntryView, 0, len(entries))
	for _, e := range entries {
		out = append(out, contractorLedgerEntryView{
			ID:         e.ID.String(),
			Field:      string(e.Field),
			OldValue:   e.OldValue,
			NewValue:   e.NewValue,
			Reason:     e.Reason,
			CreatedAt:  formatTime(e.CreatedAt),
			AuthorName: e.AuthorName,
		})
	}
	return out
}

func projectLedgerEntriesLead(entries []clientsledger.LedgerEntry) []ledgerEntryView {
	out := make([]ledgerEntryView, 0, len(entries))
	for _, e := range entries {
		out = append(out, projectLedgerEntry(e))
	}
	return out
}

func projectInvoiceHelper(h clientsledger.InvoiceHelper) invoiceHelperView {
	return invoiceHelperView{
		OriginalTotalCents:     h.OriginalTotalCents,
		ProjectedTotalCents:    h.CurrentProjectedTotalCents,
		SignedDeltaCents:       h.SignedDeltaCents,
		CurrentHeadcountValue:  h.CurrentHeadcountValue,
		CurrentHeadcountSource: h.CurrentHeadcountSource,
	}
}
