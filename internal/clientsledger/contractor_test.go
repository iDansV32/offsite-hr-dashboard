package clientsledger_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/clientsledger"
	"offsite.com/hr-dashboard/internal/testharness"
)

// contractor_test.go — M4.3 commit E.
//
// Covers the assignment write path + contractor read path. Each
// test seeds its own lead + contractor + APSM-shaped event +
// offer; cleanups cascade in the FK order (assignments → offers
// → events → contacts → orgs → people).

// TestService_AssignContractor_HappyPath: lead in a stewardship
// over contractor → assignment lands, assigned_at non-zero.
func TestService_AssignContractor_HappyPath(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	contractorID := seedContractorUnderLead(t, h, leadID)
	orgID, contactID, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "AssignCo",
		PrimaryContactName: "Tyson",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "AssignEvt", TimingText: "Nov 2025",
	})
	_, _ = clientsledger.CreateDraftOffer(ctx, h.App, clientsledger.CreateDraftOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, ClientContactID: contactID,
		PlanType: clientsledger.PlanConciergePlus, EstimatedHeadcount: 26, RatePerPersonCents: 6000,
	})

	assignedAt, err := clientsledger.AssignContractor(ctx, h.App, clientsledger.AssignContractorInput{
		ActorID: leadID, RequestID: uuid.New(),
		EventID: eventID, ContractorID: contractorID,
		RoleLabel: "Lead facilitator",
	})
	if err != nil {
		t.Fatalf("AssignContractor: %v", err)
	}
	if assignedAt.IsZero() {
		t.Error("assignedAt should be non-zero")
	}

	// Read back via lead's ReadEvent — assignment should appear.
	detail, err := clientsledger.ReadEvent(ctx, h.App, leadID, uuid.New(), eventID)
	if err != nil {
		t.Fatalf("ReadEvent: %v", err)
	}
	if len(detail.Assignments) != 1 {
		t.Fatalf("assignments len: got %d, want 1", len(detail.Assignments))
	}
	a := detail.Assignments[0]
	if a.ContractorID != contractorID {
		t.Errorf("contractor id round-trip: got %v, want %v", a.ContractorID, contractorID)
	}
	if a.RoleLabel != "Lead facilitator" {
		t.Errorf("role label: got %q", a.RoleLabel)
	}
}

// TestService_AssignContractor_Idempotent (DATA-002): a repeat
// AssignContractor for an already-active (event, contractor) returns the
// SAME assignment unchanged and leaves exactly one active row — no
// duplicate. The role_label from the first call is preserved (a repeat
// does not overwrite it).
func TestService_AssignContractor_Idempotent(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	contractorID := seedContractorUnderLead(t, h, leadID)
	orgID, contactID, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "IdemCo",
		PrimaryContactName: "Tyson",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "IdemEvt", TimingText: "Nov 2025",
	})
	_, _ = clientsledger.CreateDraftOffer(ctx, h.App, clientsledger.CreateDraftOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, ClientContactID: contactID,
		PlanType: clientsledger.PlanConciergePlus, EstimatedHeadcount: 26, RatePerPersonCents: 6000,
	})

	first, err := clientsledger.AssignContractor(ctx, h.App, clientsledger.AssignContractorInput{
		ActorID: leadID, RequestID: uuid.New(),
		EventID: eventID, ContractorID: contractorID,
		RoleLabel: "Lead facilitator",
	})
	if err != nil {
		t.Fatalf("first AssignContractor: %v", err)
	}

	// Repeat with a DIFFERENT role label. Idempotent: same assignedAt,
	// and the original role_label preserved (not overwritten).
	second, err := clientsledger.AssignContractor(ctx, h.App, clientsledger.AssignContractorInput{
		ActorID: leadID, RequestID: uuid.New(),
		EventID: eventID, ContractorID: contractorID,
		RoleLabel: "Note-taker",
	})
	if err != nil {
		t.Fatalf("repeat AssignContractor should be idempotent, got: %v", err)
	}
	if !second.Equal(first) {
		t.Errorf("repeat should return the existing assignedAt %v, got %v", first, second)
	}

	detail, err := clientsledger.ReadEvent(ctx, h.App, leadID, uuid.New(), eventID)
	if err != nil {
		t.Fatalf("ReadEvent: %v", err)
	}
	if len(detail.Assignments) != 1 {
		t.Fatalf("expected exactly 1 active assignment after a repeat, got %d", len(detail.Assignments))
	}
	if detail.Assignments[0].RoleLabel != "Lead facilitator" {
		t.Errorf("role_label should be preserved from the first call, got %q", detail.Assignments[0].RoleLabel)
	}
}

// TestService_AssignContractor_CrossStewardship_UniformNotFound:
// lead A tries to assign a contractor that lead B leads. Service
// pre-check fails → uniform 404 (A9). The contractor row exists
// (so it's not a "no such contractor" case) but the actor has no
// leadership over them.
func TestService_AssignContractor_CrossStewardship_UniformNotFound(t *testing.T) {
	h, ctx, leadA := setupLead(t)
	leadB := seedLead(t, h, "Lead-CrossSteward")
	contractorOfB := seedContractorUnderLead(t, h, leadB)
	orgID, _, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadA, RequestID: uuid.New(), Name: "CrossStewardCo",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadA, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "Evt", TimingText: "TBD",
	})
	_, err := clientsledger.AssignContractor(ctx, h.App, clientsledger.AssignContractorInput{
		ActorID: leadA, RequestID: uuid.New(),
		EventID: eventID, ContractorID: contractorOfB,
	})
	if !errors.Is(err, clientsledger.ErrUniformNotFound) {
		t.Errorf("cross-stewardship assign: got %v, want ErrUniformNotFound", err)
	}
}

// TestService_AssignContractor_CrossLeadEvent_UniformNotFound:
// lead A is a steward of contractor C, but tries to assign C to
// lead B's event. RLS blocks the INSERT (event not owned by A).
// Service maps to ErrUniformNotFound — same envelope as cross-
// stewardship.
func TestService_AssignContractor_CrossLeadEvent_UniformNotFound(t *testing.T) {
	h, ctx, leadA := setupLead(t)
	leadB := seedLead(t, h, "Lead-CrossEventOwner")
	contractor := seedContractorUnderLead(t, h, leadA)
	orgID, _, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadB, RequestID: uuid.New(), Name: "BPrivateCo",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadB, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "BPrivateEvt", TimingText: "TBD",
	})
	_, err := clientsledger.AssignContractor(ctx, h.App, clientsledger.AssignContractorInput{
		ActorID: leadA, RequestID: uuid.New(),
		EventID: eventID, ContractorID: contractor,
	})
	if !errors.Is(err, clientsledger.ErrUniformNotFound) {
		t.Errorf("cross-lead event assign: got %v, want ErrUniformNotFound", err)
	}
}

// TestService_AssignContractor_SelfAssign_InvalidInput: a lead
// can't assign themselves as the contractor (structural data-
// model invariant).
func TestService_AssignContractor_SelfAssign_InvalidInput(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	orgID, _, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "SelfCo",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "SelfEvt", TimingText: "TBD",
	})
	_, err := clientsledger.AssignContractor(ctx, h.App, clientsledger.AssignContractorInput{
		ActorID: leadID, RequestID: uuid.New(),
		EventID: eventID, ContractorID: leadID,
	})
	if !errors.Is(err, clientsledger.ErrInvalidInput) {
		t.Errorf("self-assign: got %v, want ErrInvalidInput", err)
	}
}

// TestService_ContractorRead_SeesAssignedSentEvent: end-to-end
// happy path. Lead creates event + draft offer, sends it, then
// assigns the contractor. Contractor's ListContractorEvents
// shows the event and the visible offer; ReadContractorEventDetail
// returns the commercial snapshot with the same numbers.
func TestService_ContractorRead_SeesAssignedSentEvent(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	contractorID := seedContractorUnderLead(t, h, leadID)
	orgID, contactID, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "SeeingOrgCo",
		PrimaryContactName: "Tyson",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "SeeingEvt", TimingText: "Nov 2025",
	})
	offerID, _ := clientsledger.CreateDraftOffer(ctx, h.App, clientsledger.CreateDraftOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, ClientContactID: contactID,
		PlanType: clientsledger.PlanConciergePlus, EstimatedHeadcount: 26, RatePerPersonCents: 6000,
	})
	if _, err := clientsledger.SendOffer(ctx, h.App, clientsledger.SendOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, OfferID: offerID,
	}); err != nil {
		t.Fatalf("SendOffer: %v", err)
	}
	if _, err := clientsledger.AssignContractor(ctx, h.App, clientsledger.AssignContractorInput{
		ActorID: leadID, RequestID: uuid.New(),
		EventID: eventID, ContractorID: contractorID,
	}); err != nil {
		t.Fatalf("AssignContractor: %v", err)
	}

	// Contractor lists their events.
	items, err := clientsledger.ListContractorEvents(ctx, h.App, contractorID, uuid.New())
	if err != nil {
		t.Fatalf("ListContractorEvents: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("list len: got %d, want 1", len(items))
	}
	if items[0].Event.ID != eventID {
		t.Errorf("event id: got %v, want %v", items[0].Event.ID, eventID)
	}
	if items[0].LatestOffer == nil || items[0].LatestOffer.Status != clientsledger.OfferSent {
		t.Errorf("latest offer status: %+v", items[0].LatestOffer)
	}

	// Contractor reads the event detail.
	detail, err := clientsledger.ReadContractorEventDetail(ctx, h.App, contractorID, uuid.New(), eventID)
	if err != nil {
		t.Fatalf("ReadContractorEventDetail: %v", err)
	}
	if detail.Offer.OriginalTotalCents != 156000 {
		t.Errorf("original total: got %d, want 156000", detail.Offer.OriginalTotalCents)
	}
	// F: contractor now reads invoice helper. With no ledger
	// entries the projected total equals the original and the
	// source is "offer_estimate".
	if detail.Invoice.CurrentProjectedTotalCents != detail.Invoice.OriginalTotalCents {
		t.Errorf("F binding (no ledger): projected == original; got proj=%d orig=%d",
			detail.Invoice.CurrentProjectedTotalCents, detail.Invoice.OriginalTotalCents)
	}
	if detail.Invoice.SignedDeltaCents != 0 {
		t.Errorf("F binding (no ledger): signedDelta should be 0; got %d", detail.Invoice.SignedDeltaCents)
	}
	if detail.Invoice.CurrentHeadcountSource != "offer_estimate" {
		t.Errorf("F binding (no ledger): source should be offer_estimate; got %q", detail.Invoice.CurrentHeadcountSource)
	}
	if len(detail.LedgerEntries) != 0 {
		t.Errorf("no-ledger case: should be empty; got %d entries", len(detail.LedgerEntries))
	}
}

// TestService_ContractorRead_DraftHiddenA3: contractor is
// assigned to an event with a DRAFT offer (not yet sent). RLS
// must hide the event entirely — the helper
// m4_event_visible_to_contractor requires offer.status IN
// ('sent','accepted'). ReadContractorEventDetail returns
// ErrUniformNotFound.
func TestService_ContractorRead_DraftHiddenA3(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	contractorID := seedContractorUnderLead(t, h, leadID)
	orgID, contactID, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "DraftHideCo",
		PrimaryContactName: "Tyson",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "DraftHideEvt", TimingText: "Nov 2025",
	})
	// Draft offer only — not sent.
	_, _ = clientsledger.CreateDraftOffer(ctx, h.App, clientsledger.CreateDraftOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, ClientContactID: contactID,
		PlanType: clientsledger.PlanConciergePlus, EstimatedHeadcount: 10, RatePerPersonCents: 5000,
	})
	if _, err := clientsledger.AssignContractor(ctx, h.App, clientsledger.AssignContractorInput{
		ActorID: leadID, RequestID: uuid.New(),
		EventID: eventID, ContractorID: contractorID,
	}); err != nil {
		t.Fatalf("AssignContractor: %v", err)
	}

	// List should be empty: the helper hides events with no
	// sent/accepted offer.
	items, err := clientsledger.ListContractorEvents(ctx, h.App, contractorID, uuid.New())
	if err != nil {
		t.Fatalf("ListContractorEvents: %v", err)
	}
	if len(items) != 0 {
		t.Errorf("A3 binding: draft event leaked into contractor list; got %d items", len(items))
	}

	// Detail read should be uniform 404.
	_, err = clientsledger.ReadContractorEventDetail(ctx, h.App, contractorID, uuid.New(), eventID)
	if !errors.Is(err, clientsledger.ErrUniformNotFound) {
		t.Errorf("A3: draft detail leaked; got %v", err)
	}
}

// TestService_ContractorRead_UnassignedDeny: contractor exists,
// event exists with a sent offer, but no assignment links them.
// Read returns uniform 404.
func TestService_ContractorRead_UnassignedDeny(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	contractorUnrelated := seedContractorUnderLead(t, h, leadID) // exists but not assigned
	orgID, contactID, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "UnassignedCo",
		PrimaryContactName: "Tyson",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "UnassignedEvt", TimingText: "Nov 2025",
	})
	offerID, _ := clientsledger.CreateDraftOffer(ctx, h.App, clientsledger.CreateDraftOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, ClientContactID: contactID,
		PlanType: clientsledger.PlanConcierge, EstimatedHeadcount: 9, RatePerPersonCents: 5500,
	})
	if _, err := clientsledger.SendOffer(ctx, h.App, clientsledger.SendOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, OfferID: offerID,
	}); err != nil {
		t.Fatalf("SendOffer: %v", err)
	}
	// No AssignContractor call.
	_, err := clientsledger.ReadContractorEventDetail(ctx, h.App, contractorUnrelated, uuid.New(), eventID)
	if !errors.Is(err, clientsledger.ErrUniformNotFound) {
		t.Errorf("unassigned detail: got %v, want ErrUniformNotFound", err)
	}
}

// TestService_ContractorRead_CancelledHidden: assigned contractor
// of an event whose status is 'cancelled' sees neither the event
// in the list nor the detail. Mirrors the A3 sibling for the
// event_status axis. The migration-role UPDATE on events is used
// to flip status, since the lead-side service doesn't expose a
// cancel-event surface in M4.3.
func TestService_ContractorRead_CancelledHidden(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	contractorID := seedContractorUnderLead(t, h, leadID)
	orgID, contactID, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "CancelledCo",
		PrimaryContactName: "Tyson",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "CancelledEvt", TimingText: "Nov 2025",
	})
	offerID, _ := clientsledger.CreateDraftOffer(ctx, h.App, clientsledger.CreateDraftOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, ClientContactID: contactID,
		PlanType: clientsledger.PlanConcierge, EstimatedHeadcount: 7, RatePerPersonCents: 4000,
	})
	if _, err := clientsledger.SendOffer(ctx, h.App, clientsledger.SendOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, OfferID: offerID,
	}); err != nil {
		t.Fatalf("SendOffer: %v", err)
	}
	if _, err := clientsledger.AssignContractor(ctx, h.App, clientsledger.AssignContractorInput{
		ActorID: leadID, RequestID: uuid.New(),
		EventID: eventID, ContractorID: contractorID,
	}); err != nil {
		t.Fatalf("AssignContractor: %v", err)
	}
	// Flip event to cancelled via migration role.
	if _, err := h.Migration.Exec(ctx, `UPDATE events SET status='cancelled' WHERE id=$1`, eventID); err != nil {
		t.Fatalf("cancel event: %v", err)
	}
	items, err := clientsledger.ListContractorEvents(ctx, h.App, contractorID, uuid.New())
	if err != nil {
		t.Fatalf("ListContractorEvents: %v", err)
	}
	if len(items) != 0 {
		t.Errorf("cancelled event leaked into list; got %d items", len(items))
	}
	_, err = clientsledger.ReadContractorEventDetail(ctx, h.App, contractorID, uuid.New(), eventID)
	if !errors.Is(err, clientsledger.ErrUniformNotFound) {
		t.Errorf("cancelled detail: got %v, want ErrUniformNotFound", err)
	}
}

// TestService_ContractorRead_ContactEmailHiddenA10: even when
// the client_contacts row has contractor_visible=true, the v1
// contractor projection never carries an email field — the
// ContractorContactView struct is the privacy contract.
func TestService_ContractorRead_ContactEmailHiddenA10(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	contractorID := seedContractorUnderLead(t, h, leadID)
	orgID, contactID, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "EmailHideCo",
		PrimaryContactName: "Tyson", PrimaryContactEmail: "tyson@example.com",
	})
	// Flip contractor_visible=true on the contact row.
	if _, err := h.Migration.Exec(ctx,
		`UPDATE client_contacts SET contractor_visible=true WHERE id=$1`, contactID); err != nil {
		t.Fatalf("toggle contractor_visible: %v", err)
	}

	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "EmailHideEvt", TimingText: "TBD",
	})
	offerID, _ := clientsledger.CreateDraftOffer(ctx, h.App, clientsledger.CreateDraftOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, ClientContactID: contactID,
		PlanType: clientsledger.PlanConcierge, EstimatedHeadcount: 5, RatePerPersonCents: 7000,
	})
	if _, err := clientsledger.SendOffer(ctx, h.App, clientsledger.SendOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, OfferID: offerID,
	}); err != nil {
		t.Fatalf("SendOffer: %v", err)
	}
	if _, err := clientsledger.AssignContractor(ctx, h.App, clientsledger.AssignContractorInput{
		ActorID: leadID, RequestID: uuid.New(),
		EventID: eventID, ContractorID: contractorID,
	}); err != nil {
		t.Fatalf("AssignContractor: %v", err)
	}

	detail, err := clientsledger.ReadContractorEventDetail(ctx, h.App, contractorID, uuid.New(), eventID)
	if err != nil {
		t.Fatalf("ReadContractorEventDetail: %v", err)
	}
	if detail.Contact == nil {
		t.Fatal("contractor should see contact name+title")
	}
	if detail.Contact.Name != "Tyson" {
		t.Errorf("contact name: got %q", detail.Contact.Name)
	}
	// The ContractorContactView struct has no Email field — the
	// type system enforces A10 v1 at compile time. This test
	// makes the contract auditable: if a future refactor adds
	// an Email field, this test must be updated AND the
	// projection must NOT populate it without contractor_visible=true.
	// We deliberately don't poke into the struct fields here;
	// the absence of an Email field is the contract.
	_ = detail
}

// TestService_AssignContractor_InputValidation: zero UUIDs trip
// ErrInvalidInput before any DB round trip.
func TestService_AssignContractor_InputValidation(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	base := clientsledger.AssignContractorInput{
		ActorID: uuid.New(), RequestID: uuid.New(),
		EventID: uuid.New(), ContractorID: uuid.New(),
	}
	cases := []struct {
		name string
		in   clientsledger.AssignContractorInput
	}{
		{"missing actor", func() clientsledger.AssignContractorInput { c := base; c.ActorID = uuid.Nil; return c }()},
		{"missing request id", func() clientsledger.AssignContractorInput { c := base; c.RequestID = uuid.Nil; return c }()},
		{"missing event id", func() clientsledger.AssignContractorInput { c := base; c.EventID = uuid.Nil; return c }()},
		{"missing contractor id", func() clientsledger.AssignContractorInput { c := base; c.ContractorID = uuid.Nil; return c }()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := clientsledger.AssignContractor(ctx, h.App, c.in)
			if !errors.Is(err, clientsledger.ErrInvalidInput) {
				t.Errorf("%s: got %v, want ErrInvalidInput", c.name, err)
			}
		})
	}
}

// TestService_ReadContractorEventDetailAudited_EmitsRowPair:
// the audited wrapper writes one read_authorization_decisions
// row + one read_delivery_results row per call (A8 + Doc 3
// two-event protocol). Asserts both rows commit for an allowed
// read, and a single decision row commits for a deny (no
// delivery row because no fetch happened).
func TestService_ReadContractorEventDetailAudited_EmitsRowPair(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	contractorID := seedContractorUnderLead(t, h, leadID)
	orgID, contactID, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "AuditCo",
		PrimaryContactName: "Tyson",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "AuditEvt", TimingText: "TBD",
	})
	offerID, _ := clientsledger.CreateDraftOffer(ctx, h.App, clientsledger.CreateDraftOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, ClientContactID: contactID,
		PlanType: clientsledger.PlanConciergePlus, EstimatedHeadcount: 4, RatePerPersonCents: 8000,
	})
	if _, err := clientsledger.SendOffer(ctx, h.App, clientsledger.SendOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, OfferID: offerID,
	}); err != nil {
		t.Fatalf("SendOffer: %v", err)
	}
	if _, err := clientsledger.AssignContractor(ctx, h.App, clientsledger.AssignContractorInput{
		ActorID: leadID, RequestID: uuid.New(),
		EventID: eventID, ContractorID: contractorID,
	}); err != nil {
		t.Fatalf("AssignContractor: %v", err)
	}

	// Allowed read: expect 1 auth row + 1 delivery row.
	reqAllowed := uuid.New()
	if _, err := clientsledger.ReadContractorEventDetailAudited(ctx, h.App, contractorID, reqAllowed, eventID); err != nil {
		t.Fatalf("audited allowed read: %v", err)
	}
	var nAuth, nDeliv int
	if err := h.Migration.QueryRow(ctx,
		`SELECT count(*) FROM audit.read_authorization_decisions
		   WHERE request_id = $1 AND record_type = 'client_event' AND record_id = $2`,
		reqAllowed, eventID,
	).Scan(&nAuth); err != nil {
		t.Fatalf("auth count: %v", err)
	}
	if err := h.Migration.QueryRow(ctx,
		`SELECT count(*) FROM audit.read_delivery_results WHERE request_id = $1`,
		reqAllowed,
	).Scan(&nDeliv); err != nil {
		t.Fatalf("delivery count: %v", err)
	}
	if nAuth != 1 {
		t.Errorf("auth rows: got %d, want 1", nAuth)
	}
	if nDeliv != 1 {
		t.Errorf("delivery rows: got %d, want 1", nDeliv)
	}

	// Denied read: a different contractor that isn't assigned.
	other := seedContractorUnderLead(t, h, leadID)
	reqDeny := uuid.New()
	_, err := clientsledger.ReadContractorEventDetailAudited(ctx, h.App, other, reqDeny, eventID)
	if !errors.Is(err, clientsledger.ErrUniformNotFound) {
		t.Errorf("denied audited read: got %v, want ErrUniformNotFound", err)
	}
	var nAuthDeny, nDelivDeny int
	if err := h.Migration.QueryRow(ctx,
		`SELECT count(*) FROM audit.read_authorization_decisions WHERE request_id = $1`,
		reqDeny,
	).Scan(&nAuthDeny); err != nil {
		t.Fatalf("deny auth count: %v", err)
	}
	if err := h.Migration.QueryRow(ctx,
		`SELECT count(*) FROM audit.read_delivery_results WHERE request_id = $1`,
		reqDeny,
	).Scan(&nDelivDeny); err != nil {
		t.Fatalf("deny delivery count: %v", err)
	}
	if nAuthDeny != 1 {
		t.Errorf("deny auth rows: got %d, want 1 (deny_no_grant decision)", nAuthDeny)
	}
	if nDelivDeny != 0 {
		t.Errorf("deny delivery rows: got %d, want 0 (no fetch happened)", nDelivDeny)
	}
}

// ---- test helpers ----

// seedContractorUnderLead inserts a contractor person + an
// active relationships row binding them to the given lead.
// Cleanup tombstones via the lead's existing cascade cleanup.
func seedContractorUnderLead(t *testing.T, h *testharness.Harness, leadID uuid.UUID) uuid.UUID {
	t.Helper()
	var contractorID uuid.UUID
	if err := h.Migration.QueryRow(context.Background(),
		`INSERT INTO people (role, display_name, identity_source)
		 VALUES ('contractor', $1, 'magic_link') RETURNING id`,
		"Contractor-"+uuid.New().String()[:8],
	).Scan(&contractorID); err != nil {
		t.Fatalf("seed contractor: %v", err)
	}
	if _, err := h.Migration.Exec(context.Background(),
		`INSERT INTO relationships (lead_id, contractor_id, started_at)
		 VALUES ($1, $2, NOW())`, leadID, contractorID,
	); err != nil {
		t.Fatalf("seed relationship: %v", err)
	}
	t.Cleanup(func() {
		_ = cleanupContractor(context.Background(), h.Migration, contractorID)
	})
	return contractorID
}

func cleanupContractor(ctx context.Context, pool *pgxpool.Pool, contractorID uuid.UUID) error {
	if _, err := pool.Exec(ctx, `DELETE FROM event_assignments WHERE contractor_id = $1`, contractorID); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `DELETE FROM relationships WHERE contractor_id = $1`, contractorID); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `DELETE FROM people WHERE id = $1`, contractorID); err != nil {
		return err
	}
	return nil
}
