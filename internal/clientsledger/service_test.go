package clientsledger_test

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/clientsledger"
	"offsite.com/hr-dashboard/internal/testharness"
)

// TestService_CreateClient_HappyPath covers the simplest path:
// "+ New client" with just a name (no primary contact yet).
// Asserts the row lands under the lead's actor id; the lead
// can read it back via ListClients.
func TestService_CreateClient_HappyPath(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	orgID, contactID, err := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID:   leadID,
		RequestID: uuid.New(),
		Name:      "PinewoodBio",
	})
	if err != nil {
		t.Fatalf("CreateClient: %v", err)
	}
	if orgID == uuid.Nil {
		t.Error("expected org ID, got nil")
	}
	if contactID != uuid.Nil {
		t.Errorf("no contact name supplied; expected uuid.Nil contact id, got %s", contactID)
	}
	items, err := clientsledger.ListClients(ctx, h.App, leadID, uuid.New())
	if err != nil {
		t.Fatalf("ListClients: %v", err)
	}
	var found bool
	for _, item := range items {
		if item.Org.ID == orgID {
			found = true
			if item.Org.Name != "PinewoodBio" {
				t.Errorf("Name: got %q, want PinewoodBio", item.Org.Name)
			}
			if item.PrimaryContact != nil {
				t.Errorf("expected no primary contact, got %+v", item.PrimaryContact)
			}
		}
	}
	if !found {
		t.Errorf("lead can't see their own newly-created client_org")
	}
}

// TestService_CreateClient_WithPrimaryContact: the optional
// primary-contact path. Same call inserts both rows atomically.
func TestService_CreateClient_WithPrimaryContact(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	orgID, contactID, err := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID:             leadID,
		RequestID:           uuid.New(),
		Name:                "APSM",
		PrimaryContactName:  "Tyson",
		PrimaryContactTitle: "Director of Sales / Co-owner",
	})
	if err != nil {
		t.Fatalf("CreateClient: %v", err)
	}
	if contactID == uuid.Nil {
		t.Fatal("expected contact ID when primary contact name set")
	}
	detail, err := clientsledger.ReadClient(ctx, h.App, leadID, uuid.New(), orgID)
	if err != nil {
		t.Fatalf("ReadClient: %v", err)
	}
	if len(detail.Contacts) != 1 {
		t.Fatalf("contacts: got %d, want 1", len(detail.Contacts))
	}
	c := detail.Contacts[0]
	if c.Name != "Tyson" || c.Title != "Director of Sales / Co-owner" || !c.IsPrimary {
		t.Errorf("contact shape: got %+v", c)
	}
}

// TestService_CreateClient_InputValidation: each required field
// missing → ErrInvalidInput, no DB round trip.
func TestService_CreateClient_InputValidation(t *testing.T) {
	cases := []struct {
		name string
		in   clientsledger.CreateClientInput
	}{
		{"missing actor", clientsledger.CreateClientInput{RequestID: uuid.New(), Name: "x"}},
		{"missing request", clientsledger.CreateClientInput{ActorID: uuid.New(), Name: "x"}},
		{"empty name", clientsledger.CreateClientInput{ActorID: uuid.New(), RequestID: uuid.New(), Name: " \t "}},
	}
	h := testharness.New(t)
	ctx := context.Background()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := clientsledger.CreateClient(ctx, h.App, c.in)
			if !errors.Is(err, clientsledger.ErrInvalidInput) {
				t.Errorf("expected ErrInvalidInput, got %v", err)
			}
		})
	}
}

// TestService_CreateEvent_HappyPath: lead creates an event under
// an org they own; ReadEvent loads it back.
func TestService_CreateEvent_HappyPath(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	orgID, _, err := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "BuoyHealth",
	})
	if err != nil {
		t.Fatalf("seed org: %v", err)
	}
	eventID, err := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID:     leadID,
		RequestID:   uuid.New(),
		ClientOrgID: orgID,
		Name:        "Buoy Q1 offsite",
		TimingText:  "Targeting late January 2026",
	})
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}
	detail, err := clientsledger.ReadEvent(ctx, h.App, leadID, uuid.New(), eventID)
	if err != nil {
		t.Fatalf("ReadEvent: %v", err)
	}
	if detail.Event.Name != "Buoy Q1 offsite" {
		t.Errorf("Name: got %q", detail.Event.Name)
	}
	if detail.Event.Status != clientsledger.EventPlanning {
		t.Errorf("Status: got %q, want planning", detail.Event.Status)
	}
	if detail.Client.Name != "BuoyHealth" {
		t.Errorf("Client.Name: got %q", detail.Client.Name)
	}
	if len(detail.Offers) != 0 {
		t.Errorf("expected zero offers on new event, got %d", len(detail.Offers))
	}
}

// TestService_CreateDraftOffer_HappyPath: server computes total
// and persists draft. Original total = est_hc × rate (A5/A6).
func TestService_CreateDraftOffer_HappyPath(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	orgID, contactID, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "APSM-test",
		PrimaryContactName: "Tyson", PrimaryContactTitle: "Director of Sales",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "APSM 2025 Offsite", TimingText: "Nov 2025",
	})
	offerID, err := clientsledger.CreateDraftOffer(ctx, h.App, clientsledger.CreateDraftOfferInput{
		ActorID:            leadID,
		RequestID:          uuid.New(),
		EventID:            eventID,
		ClientContactID:    contactID,
		PlanType:           clientsledger.PlanConciergePlus,
		EstimatedHeadcount: 26,
		RatePerPersonCents: 6000,
		Notes:              "Includes venue scout, vendor coordination, day-of management.",
	})
	if err != nil {
		t.Fatalf("CreateDraftOffer: %v", err)
	}
	if offerID == uuid.Nil {
		t.Fatal("expected offer id")
	}
	detail, err := clientsledger.ReadEvent(ctx, h.App, leadID, uuid.New(), eventID)
	if err != nil {
		t.Fatalf("ReadEvent: %v", err)
	}
	if len(detail.Offers) != 1 {
		t.Fatalf("offers: got %d, want 1", len(detail.Offers))
	}
	o := detail.Offers[0]
	if o.PlanType != clientsledger.PlanConciergePlus {
		t.Errorf("PlanType: got %q", o.PlanType)
	}
	if o.EstimatedHeadcount != 26 {
		t.Errorf("EstimatedHeadcount: got %d", o.EstimatedHeadcount)
	}
	if o.RatePerPersonCents != 6000 {
		t.Errorf("RatePerPersonCents: got %d", o.RatePerPersonCents)
	}
	if o.OriginalTotalCents != 26*6000 {
		t.Errorf("OriginalTotalCents: got %d, want %d (A5 server-side computation)", o.OriginalTotalCents, 26*6000)
	}
	if o.Status != clientsledger.OfferDraft {
		t.Errorf("Status: got %q, want draft", o.Status)
	}
	if o.CurrencyCode != "USD" {
		t.Errorf("CurrencyCode: got %q, want USD (default)", o.CurrencyCode)
	}
}

// TestService_CreateDraftOffer_MoneyOverflow: A5 binding —
// money-math safety net catches an overflow case at the
// service layer BEFORE the DB CHECK.
func TestService_CreateDraftOffer_MoneyOverflow(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	orgID, contactID, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "OverflowCo",
		PrimaryContactName: "Manager",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "BigEvent", TimingText: "TBD",
	})
	// Pick a multiplication that overflows int32:
	// 100000 × MaxInt32/50000 = 100000 × 42949 = 4_294_900_000 > MaxInt32 (~2.1B).
	_, err := clientsledger.CreateDraftOffer(ctx, h.App, clientsledger.CreateDraftOfferInput{
		ActorID:            leadID,
		RequestID:          uuid.New(),
		EventID:            eventID,
		ClientContactID:    contactID,
		PlanType:           clientsledger.PlanConcierge,
		EstimatedHeadcount: 100000,
		RatePerPersonCents: math.MaxInt32 / 50000,
	})
	if !errors.Is(err, clientsledger.ErrMoneyMath) {
		t.Errorf("expected ErrMoneyMath on overflow, got %v", err)
	}
}

// TestService_CreateDraftOffer_InputValidation: each required
// field missing → ErrInvalidInput.
func TestService_CreateDraftOffer_InputValidation(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	base := clientsledger.CreateDraftOfferInput{
		ActorID:            uuid.New(),
		RequestID:          uuid.New(),
		EventID:            uuid.New(),
		ClientContactID:    uuid.New(),
		PlanType:           clientsledger.PlanConcierge,
		EstimatedHeadcount: 10,
		RatePerPersonCents: 1000,
	}
	cases := []struct {
		name   string
		mutate func(*clientsledger.CreateDraftOfferInput)
	}{
		{"missing actor", func(in *clientsledger.CreateDraftOfferInput) { in.ActorID = uuid.Nil }},
		{"missing event", func(in *clientsledger.CreateDraftOfferInput) { in.EventID = uuid.Nil }},
		{"missing contact", func(in *clientsledger.CreateDraftOfferInput) { in.ClientContactID = uuid.Nil }},
		{"invalid plan", func(in *clientsledger.CreateDraftOfferInput) { in.PlanType = "premium" }},
		{"zero headcount", func(in *clientsledger.CreateDraftOfferInput) { in.EstimatedHeadcount = 0 }},
		{"zero rate", func(in *clientsledger.CreateDraftOfferInput) { in.RatePerPersonCents = 0 }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := base
			c.mutate(&in)
			_, err := clientsledger.CreateDraftOffer(ctx, h.App, in)
			// Some failures might be ErrInvalidInput or
			// ErrMoneyMath (zero values). Both are acceptable
			// rejections at the service layer.
			if !errors.Is(err, clientsledger.ErrInvalidInput) && !errors.Is(err, clientsledger.ErrMoneyMath) {
				t.Errorf("expected ErrInvalidInput or ErrMoneyMath, got %v", err)
			}
		})
	}
}

// TestService_AddContact: lead adds an extra contact; is_primary
// toggle reassigns the primary correctly.
func TestService_AddContact(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	orgID, _, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "AddContactCo",
		PrimaryContactName: "FirstPrimary",
	})
	_, err := clientsledger.AddContact(ctx, h.App, clientsledger.AddContactInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "SecondContact", Title: "VP People",
	})
	if err != nil {
		t.Fatalf("AddContact: %v", err)
	}
	detail, err := clientsledger.ReadClient(ctx, h.App, leadID, uuid.New(), orgID)
	if err != nil {
		t.Fatalf("ReadClient: %v", err)
	}
	if len(detail.Contacts) != 2 {
		t.Fatalf("contacts: got %d, want 2", len(detail.Contacts))
	}
	// Now toggle the new contact to primary; expect old primary cleared.
	_, err = clientsledger.AddContact(ctx, h.App, clientsledger.AddContactInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "ThirdContact", IsPrimary: true,
	})
	if err != nil {
		t.Fatalf("AddContact primary: %v", err)
	}
	detail, _ = clientsledger.ReadClient(ctx, h.App, leadID, uuid.New(), orgID)
	primaryCount := 0
	for _, c := range detail.Contacts {
		if c.IsPrimary {
			primaryCount++
			if c.Name != "ThirdContact" {
				t.Errorf("primary contact: got %q, want ThirdContact", c.Name)
			}
		}
	}
	if primaryCount != 1 {
		t.Errorf("primary count: got %d, want exactly 1", primaryCount)
	}
}

// TestService_ListClients_CrossLeadDeny: lead L1 creates a
// client; lead L2 lists clients; the org is not in L2's list.
// Confirms the RLS contract: client_orgs are NOT lead-scoped
// at the SELECT layer per §7 (any lead under client_view sees
// all), so this test should INCLUDE the L1 org in L2's list.
// (Per the design table: "Create client_org — Lead (other
// lead's data) — allow (orgs are not scoped)".)
//
// This test verifies the inverse pin: that we do NOT
// accidentally scope orgs to a lead by created_by. If a future
// refactor adds that scope, this test would fail.
func TestService_ListClients_OrgsAreNotLeadScoped(t *testing.T) {
	h, ctx, leadA := setupLead(t)
	leadB := seedLead(t, h, "Lead-CrossB")
	orgID, _, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadA, RequestID: uuid.New(), Name: "SharedOrgCo",
	})
	// Lead B lists clients — should see the org L1 created.
	items, err := clientsledger.ListClients(ctx, h.App, leadB, uuid.New())
	if err != nil {
		t.Fatalf("ListClients(leadB): %v", err)
	}
	var found bool
	for _, item := range items {
		if item.Org.ID == orgID {
			found = true
		}
	}
	if !found {
		t.Errorf("§7 binding: lead B should see lead A's client_org (orgs are not lead-scoped)")
	}
}

// TestService_ReadEvent_CrossLeadDeny: lead L1 creates an
// event; lead L2 tries to read it; ErrUniformNotFound. Events
// ARE lead-scoped (created_by), unlike client_orgs.
func TestService_ReadEvent_CrossLeadDeny(t *testing.T) {
	h, ctx, leadA := setupLead(t)
	leadB := seedLead(t, h, "Lead-CrossEventDeny")
	orgID, _, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadA, RequestID: uuid.New(), Name: "EventDenyCo",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadA, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "PrivateEvent", TimingText: "TBD",
	})
	_, err := clientsledger.ReadEvent(ctx, h.App, leadB, uuid.New(), eventID)
	if !errors.Is(err, clientsledger.ErrUniformNotFound) {
		t.Errorf("expected ErrUniformNotFound for cross-lead event read, got %v", err)
	}
}

// TestService_APSMFixture: the binding A12 fixture seeds + reads
// back with the exact shape the design specifies. Doubles as a
// golden-output assertion for the fixture seeder.
func TestService_APSMFixture(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	ids, err := clientsledger.SeedAPSMFixture(ctx, h.App, leadID)
	if err != nil {
		t.Fatalf("SeedAPSMFixture: %v", err)
	}
	detail, err := clientsledger.ReadEvent(ctx, h.App, leadID, uuid.New(), ids.EventID)
	if err != nil {
		t.Fatalf("ReadEvent: %v", err)
	}
	if detail.Event.Name != clientsledger.APSMEventName {
		t.Errorf("event name: got %q, want %q", detail.Event.Name, clientsledger.APSMEventName)
	}
	if detail.Event.TimingText != clientsledger.APSMEventTiming {
		t.Errorf("timing: got %q, want %q", detail.Event.TimingText, clientsledger.APSMEventTiming)
	}
	if detail.Client.Name != clientsledger.APSMOrgName {
		t.Errorf("client name: got %q, want %q", detail.Client.Name, clientsledger.APSMOrgName)
	}
	if detail.Contact == nil || detail.Contact.Name != clientsledger.APSMContactName {
		t.Errorf("primary contact: got %+v, want %s", detail.Contact, clientsledger.APSMContactName)
	}
	if len(detail.Offers) != 1 {
		t.Fatalf("offers: got %d, want 1", len(detail.Offers))
	}
	o := detail.Offers[0]
	if o.PlanType != clientsledger.APSMPlanType {
		t.Errorf("plan: got %q, want %q", o.PlanType, clientsledger.APSMPlanType)
	}
	if o.EstimatedHeadcount != clientsledger.APSMEstimatedHeadcount {
		t.Errorf("est_hc: got %d, want %d", o.EstimatedHeadcount, clientsledger.APSMEstimatedHeadcount)
	}
	if o.RatePerPersonCents != clientsledger.APSMRatePerPersonCents {
		t.Errorf("rate: got %d, want %d", o.RatePerPersonCents, clientsledger.APSMRatePerPersonCents)
	}
	if o.OriginalTotalCents != clientsledger.APSMOriginalTotalCents {
		t.Errorf("total: got %d, want %d (A5)", o.OriginalTotalCents, clientsledger.APSMOriginalTotalCents)
	}
	if o.Status != clientsledger.OfferDraft {
		t.Errorf("status: got %q, want draft", o.Status)
	}
}

// ---- M4.3 commit D — offer send/freeze ----

// TestService_SendOffer_HappyPath: draft → sent. Verifies status
// flips, sent_at populates, and the snapshot quartet is unchanged
// (proving the state transition didn't touch protected fields).
func TestService_SendOffer_HappyPath(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	orgID, contactID, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "SendOrgCo",
		PrimaryContactName: "Tyson",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "SendEvt", TimingText: "Nov 2025",
	})
	offerID, _ := clientsledger.CreateDraftOffer(ctx, h.App, clientsledger.CreateDraftOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, ClientContactID: contactID,
		PlanType: clientsledger.PlanConciergePlus, EstimatedHeadcount: 26, RatePerPersonCents: 6000,
	})

	out, err := clientsledger.SendOffer(ctx, h.App, clientsledger.SendOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, OfferID: offerID,
	})
	if err != nil {
		t.Fatalf("SendOffer: %v", err)
	}
	if out == nil {
		t.Fatal("SendOffer returned nil offer on success")
	}
	if out.Status != clientsledger.OfferSent {
		t.Errorf("Status: got %q, want sent", out.Status)
	}
	if out.SentAt == nil {
		t.Error("SentAt: got nil, want populated timestamp")
	}
	// Snapshot quartet unchanged.
	if out.PlanType != clientsledger.PlanConciergePlus {
		t.Errorf("PlanType drifted: got %q", out.PlanType)
	}
	if out.EstimatedHeadcount != 26 {
		t.Errorf("EstimatedHeadcount drifted: got %d", out.EstimatedHeadcount)
	}
	if out.RatePerPersonCents != 6000 {
		t.Errorf("RatePerPersonCents drifted: got %d", out.RatePerPersonCents)
	}
	if out.OriginalTotalCents != 26*6000 {
		t.Errorf("OriginalTotalCents drifted: got %d", out.OriginalTotalCents)
	}
}

// TestService_SendOffer_DoubleSend_OfferFrozen: second send on a
// sent offer returns ErrOfferStateInvalid. This is the 409
// OFFER_FROZEN path at the service layer.
func TestService_SendOffer_DoubleSend_OfferFrozen(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	orgID, contactID, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "DoubleSendCo",
		PrimaryContactName: "Tyson",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "Evt", TimingText: "TBD",
	})
	offerID, _ := clientsledger.CreateDraftOffer(ctx, h.App, clientsledger.CreateDraftOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, ClientContactID: contactID,
		PlanType: clientsledger.PlanConcierge, EstimatedHeadcount: 10, RatePerPersonCents: 5000,
	})
	if _, err := clientsledger.SendOffer(ctx, h.App, clientsledger.SendOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, OfferID: offerID,
	}); err != nil {
		t.Fatalf("first send: %v", err)
	}
	_, err := clientsledger.SendOffer(ctx, h.App, clientsledger.SendOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, OfferID: offerID,
	})
	if !errors.Is(err, clientsledger.ErrOfferStateInvalid) {
		t.Errorf("double-send: got %v, want ErrOfferStateInvalid", err)
	}
}

// TestService_SendOffer_CrossLeadDeny_UniformNotFound: lead B
// tries to send lead A's draft offer. RLS hides the row; the
// service surfaces uniform 404 (A9), not 409 — leakage of the
// 409 code would tell an outsider the offer exists.
func TestService_SendOffer_CrossLeadDeny_UniformNotFound(t *testing.T) {
	h, ctx, leadA := setupLead(t)
	leadB := seedLead(t, h, "Lead-SendDenyB")
	orgID, contactID, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadA, RequestID: uuid.New(), Name: "CrossSendCo",
		PrimaryContactName: "Tyson",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadA, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "PrivateEvt", TimingText: "TBD",
	})
	offerID, _ := clientsledger.CreateDraftOffer(ctx, h.App, clientsledger.CreateDraftOfferInput{
		ActorID: leadA, RequestID: uuid.New(), EventID: eventID, ClientContactID: contactID,
		PlanType: clientsledger.PlanConcierge, EstimatedHeadcount: 8, RatePerPersonCents: 5500,
	})
	_, err := clientsledger.SendOffer(ctx, h.App, clientsledger.SendOfferInput{
		ActorID: leadB, RequestID: uuid.New(), EventID: eventID, OfferID: offerID,
	})
	if !errors.Is(err, clientsledger.ErrUniformNotFound) {
		t.Errorf("cross-lead send: got %v, want ErrUniformNotFound (A9 uniform deny)", err)
	}
}

// TestService_SendOffer_WrongEventScope_UniformNotFound: send
// with a valid offer id but a different event id. The (id,
// event_id) compound WHERE forces a 404 even if the offer
// exists — defense against URL-tampering that pairs a known
// offer id with a sibling event id.
func TestService_SendOffer_WrongEventScope_UniformNotFound(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	orgID, contactID, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "WrongScopeCo",
		PrimaryContactName: "Tyson",
	})
	eventA, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "A", TimingText: "T1",
	})
	eventB, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "B", TimingText: "T2",
	})
	offerID, _ := clientsledger.CreateDraftOffer(ctx, h.App, clientsledger.CreateDraftOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventA, ClientContactID: contactID,
		PlanType: clientsledger.PlanConcierge, EstimatedHeadcount: 9, RatePerPersonCents: 4500,
	})
	// Tamper: pair eventB with offerID-from-eventA.
	_, err := clientsledger.SendOffer(ctx, h.App, clientsledger.SendOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventB, OfferID: offerID,
	})
	if !errors.Is(err, clientsledger.ErrUniformNotFound) {
		t.Errorf("wrong-event send: got %v, want ErrUniformNotFound", err)
	}
}

// TestService_SendOffer_InputValidation: zero UUIDs trip
// ErrInvalidInput before any DB round trip.
func TestService_SendOffer_InputValidation(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	base := clientsledger.SendOfferInput{
		ActorID: uuid.New(), RequestID: uuid.New(),
		EventID: uuid.New(), OfferID: uuid.New(),
	}
	cases := []struct {
		name string
		in   clientsledger.SendOfferInput
	}{
		{"missing actor", func() clientsledger.SendOfferInput { c := base; c.ActorID = uuid.Nil; return c }()},
		{"missing request id", func() clientsledger.SendOfferInput { c := base; c.RequestID = uuid.Nil; return c }()},
		{"missing event id", func() clientsledger.SendOfferInput { c := base; c.EventID = uuid.Nil; return c }()},
		{"missing offer id", func() clientsledger.SendOfferInput { c := base; c.OfferID = uuid.Nil; return c }()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := clientsledger.SendOffer(ctx, h.App, c.in)
			if !errors.Is(err, clientsledger.ErrInvalidInput) {
				t.Errorf("%s: got %v, want ErrInvalidInput", c.name, err)
			}
		})
	}
}

// ---- test helpers ----

func setupLead(t *testing.T) (*testharness.Harness, context.Context, uuid.UUID) {
	t.Helper()
	h := testharness.New(t)
	ctx := context.Background()
	leadID := seedLead(t, h, "Lead-"+uuid.New().String()[:8])
	return h, ctx, leadID
}

func seedLead(t *testing.T, h *testharness.Harness, name string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := h.Migration.QueryRow(context.Background(),
		`INSERT INTO people (role, display_name, identity_source)
		 VALUES ('lead', $1, 'magic_link') RETURNING id`, name).Scan(&id)
	if err != nil {
		t.Fatalf("seed lead %q: %v", name, err)
	}
	t.Cleanup(func() {
		// Best-effort cleanup. The personnel + clients fixtures
		// are not aggressively isolated across tests; subsequent
		// runs of these specific tests rebuild fresh rows.
		// Deletions cascade in the FK order: offers → events →
		// contacts → orgs → people.
		_ = cleanupLead(context.Background(), h.Migration, id)
	})
	return id
}

func cleanupLead(ctx context.Context, pool *pgxpool.Pool, leadID uuid.UUID) error {
	if _, err := pool.Exec(ctx,
		`DELETE FROM offers WHERE created_by = $1`, leadID); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx,
		`DELETE FROM events WHERE created_by = $1`, leadID); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx,
		`DELETE FROM client_contacts WHERE created_by = $1`, leadID); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx,
		`DELETE FROM client_orgs WHERE created_by = $1`, leadID); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx,
		`DELETE FROM people WHERE id = $1`, leadID); err != nil {
		return err
	}
	return nil
}
