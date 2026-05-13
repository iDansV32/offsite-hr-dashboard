package clientsledger_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/clientsledger"
	"offsite.com/hr-dashboard/internal/testharness"
)

// ledger_test.go — M4.3 commit F.
//
// Covers AppendLedgerEntry's authz / validation contract, the
// invoice-helper math (including the APSM 26 → 30 fixture from
// the binding), and the append-only A7 enforcement.

// seedSentAPSM returns a fresh lead + APSM-shaped org + event +
// sent offer (Concierge Plus, 26 × $60 = $1,560). Used by every
// F test that needs a "ready to append a ledger entry" state.
func seedSentAPSM(t *testing.T) (h *testharness.Harness, ctx context.Context, leadID, eventID, contactID uuid.UUID) {
	t.Helper()
	h2, ctx2, leadID2 := setupLead(t)
	orgID, contactID2, _ := clientsledger.CreateClient(ctx2, h2.App, clientsledger.CreateClientInput{
		ActorID: leadID2, RequestID: uuid.New(), Name: "APSM-F",
		PrimaryContactName: "Tyson",
	})
	eventID2, _ := clientsledger.CreateEvent(ctx2, h2.App, clientsledger.CreateEventInput{
		ActorID: leadID2, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "APSM 2025 Offsite", TimingText: "Nov 2025",
	})
	offerID, _ := clientsledger.CreateDraftOffer(ctx2, h2.App, clientsledger.CreateDraftOfferInput{
		ActorID: leadID2, RequestID: uuid.New(), EventID: eventID2, ClientContactID: contactID2,
		PlanType: clientsledger.PlanConciergePlus, EstimatedHeadcount: 26, RatePerPersonCents: 6000,
	})
	if _, err := clientsledger.SendOffer(ctx2, h2.App, clientsledger.SendOfferInput{
		ActorID: leadID2, RequestID: uuid.New(), EventID: eventID2, OfferID: offerID,
	}); err != nil {
		t.Fatalf("send offer: %v", err)
	}
	return h2, ctx2, leadID2, eventID2, contactID2
}

// TestService_AppendLedger_HappyPath: lead appends a headcount
// entry; ReadEvent surfaces both the entry and the post-state
// invoice helper. APSM 26 → 30 with rate $60 produces:
//   - currentProjectedTotalCents = 30 × 6000 = 180000 ($1,800)
//   - signedDeltaCents = 180000 - 156000 = 24000 (+$240)
//   - currentHeadcountSource = "ledger"
// This is the A12 + design-doc-bound fixture from the user's F
// scope.
func TestService_AppendLedger_HappyPath(t *testing.T) {
	h, ctx, leadID, eventID, _ := seedSentAPSM(t)

	entryID, err := clientsledger.AppendLedgerEntry(ctx, h.App, clientsledger.AppendLedgerEntryInput{
		ActorID:   leadID,
		RequestID: uuid.New(),
		EventID:   eventID,
		Field:     clientsledger.LedgerFieldEstimatedHeadcount,
		NewValue:  "30",
		Reason:    "client added 4 more delegates",
	})
	if err != nil {
		t.Fatalf("AppendLedgerEntry: %v", err)
	}
	if entryID == uuid.Nil {
		t.Fatal("entry id is nil")
	}

	detail, err := clientsledger.ReadEvent(ctx, h.App, leadID, uuid.New(), eventID)
	if err != nil {
		t.Fatalf("ReadEvent: %v", err)
	}
	if len(detail.LedgerEntries) != 1 {
		t.Fatalf("ledger entries: got %d, want 1", len(detail.LedgerEntries))
	}
	e := detail.LedgerEntries[0]
	if e.Field != clientsledger.LedgerFieldEstimatedHeadcount {
		t.Errorf("field: got %q", e.Field)
	}
	// First entry on a field with a live offer: old_value is
	// the offer's estimated_headcount.
	if e.OldValue != "26" {
		t.Errorf("oldValue: got %q, want 26 (snapshot fallback)", e.OldValue)
	}
	if e.NewValue != "30" {
		t.Errorf("newValue: got %q", e.NewValue)
	}
	if e.Reason != "client added 4 more delegates" {
		t.Errorf("reason: got %q", e.Reason)
	}

	// Invoice helper math (the F binding).
	inv := detail.Invoice
	if inv.OriginalTotalCents != 156000 {
		t.Errorf("originalTotalCents: got %d, want 156000", inv.OriginalTotalCents)
	}
	if inv.CurrentProjectedTotalCents != 180000 {
		t.Errorf("currentProjectedTotalCents: got %d, want 180000 (30 × 6000)", inv.CurrentProjectedTotalCents)
	}
	if inv.SignedDeltaCents != 24000 {
		t.Errorf("signedDeltaCents: got %d, want 24000 (+$240)", inv.SignedDeltaCents)
	}
	if inv.CurrentHeadcountValue != 30 {
		t.Errorf("currentHeadcountValue: got %d, want 30", inv.CurrentHeadcountValue)
	}
	if inv.CurrentHeadcountSource != "ledger" {
		t.Errorf("currentHeadcountSource: got %q, want ledger", inv.CurrentHeadcountSource)
	}
}

// TestService_AppendLedger_FirstSetUsesOfferSnapshot: when no
// prior entry exists for the field, old_value falls back to the
// frozen offer snapshot for headcount. Already covered in the
// happy-path test above; this one exercises the SECOND append
// to confirm old_value chains to the prior entry.
func TestService_AppendLedger_ChainOldValue(t *testing.T) {
	h, ctx, leadID, eventID, _ := seedSentAPSM(t)

	for _, n := range []string{"30", "32", "35"} {
		if _, err := clientsledger.AppendLedgerEntry(ctx, h.App, clientsledger.AppendLedgerEntryInput{
			ActorID: leadID, RequestID: uuid.New(), EventID: eventID,
			Field: clientsledger.LedgerFieldEstimatedHeadcount, NewValue: n,
		}); err != nil {
			t.Fatalf("append %s: %v", n, err)
		}
	}

	detail, _ := clientsledger.ReadEvent(ctx, h.App, leadID, uuid.New(), eventID)
	if len(detail.LedgerEntries) != 3 {
		t.Fatalf("entries: got %d, want 3", len(detail.LedgerEntries))
	}
	// Entries are newest first. So [35 (prev 32), 32 (prev 30), 30 (prev 26)].
	want := []struct{ oldV, newV string }{
		{"32", "35"},
		{"30", "32"},
		{"26", "30"},
	}
	for i, w := range want {
		got := detail.LedgerEntries[i]
		if got.OldValue != w.oldV || got.NewValue != w.newV {
			t.Errorf("entry[%d]: got (%s → %s), want (%s → %s)",
				i, got.OldValue, got.NewValue, w.oldV, w.newV)
		}
	}
	// Latest (35) drives the helper math.
	inv := detail.Invoice
	if inv.CurrentHeadcountValue != 35 || inv.CurrentProjectedTotalCents != 35*6000 {
		t.Errorf("helper picks latest: got hc=%d projected=%d", inv.CurrentHeadcountValue, inv.CurrentProjectedTotalCents)
	}
}

// TestService_AppendLedger_CrossLeadDeny: lead B attempts to
// append to lead A's event. RLS refuses → ErrUniformNotFound.
func TestService_AppendLedger_CrossLeadDeny(t *testing.T) {
	h, ctx, leadA, eventID, _ := seedSentAPSM(t)
	leadB := seedLead(t, h, "Lead-FXLead")

	_, err := clientsledger.AppendLedgerEntry(ctx, h.App, clientsledger.AppendLedgerEntryInput{
		ActorID: leadB, RequestID: uuid.New(), EventID: eventID,
		Field: clientsledger.LedgerFieldEstimatedHeadcount, NewValue: "30",
	})
	if !errors.Is(err, clientsledger.ErrUniformNotFound) {
		t.Errorf("cross-lead append: got %v, want ErrUniformNotFound", err)
	}
	_ = leadA // keep linter quiet — leadA scopes the seeded event
}

// TestService_AppendLedger_InvalidField: any value outside the
// migration 026 enum is refused at the validator before the DB.
func TestService_AppendLedger_InvalidField(t *testing.T) {
	h, ctx, leadID, eventID, _ := seedSentAPSM(t)

	_, err := clientsledger.AppendLedgerEntry(ctx, h.App, clientsledger.AppendLedgerEntryInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID,
		Field: clientsledger.LedgerField("not_a_real_field"), NewValue: "x",
	})
	if !errors.Is(err, clientsledger.ErrInvalidInput) {
		t.Errorf("invalid field: got %v, want ErrInvalidInput", err)
	}
}

// TestService_AppendLedger_HeadcountMustBePositiveInt: input
// validation refuses non-positive / non-integer headcount values
// before any DB round trip.
func TestService_AppendLedger_HeadcountMustBePositiveInt(t *testing.T) {
	h, ctx, leadID, eventID, _ := seedSentAPSM(t)

	for _, bad := range []string{"abc", "0", "-5", "30.5"} {
		_, err := clientsledger.AppendLedgerEntry(ctx, h.App, clientsledger.AppendLedgerEntryInput{
			ActorID: leadID, RequestID: uuid.New(), EventID: eventID,
			Field: clientsledger.LedgerFieldEstimatedHeadcount, NewValue: bad,
		})
		if !errors.Is(err, clientsledger.ErrInvalidInput) {
			t.Errorf("headcount=%q: got %v, want ErrInvalidInput", bad, err)
		}
	}
}

// TestService_AppendLedger_DraftOnlyRejected: an event with no
// sent/accepted offer cannot accept ledger entries. RLS gates
// on offer.status IN ('sent','accepted'); cross-state writes
// collapse to uniform 404.
func TestService_AppendLedger_DraftOnlyRejected(t *testing.T) {
	h, ctx, leadID := setupLead(t)
	orgID, contactID, _ := clientsledger.CreateClient(ctx, h.App, clientsledger.CreateClientInput{
		ActorID: leadID, RequestID: uuid.New(), Name: "DraftOnlyLedgerCo",
		PrimaryContactName: "Tyson",
	})
	eventID, _ := clientsledger.CreateEvent(ctx, h.App, clientsledger.CreateEventInput{
		ActorID: leadID, RequestID: uuid.New(), ClientOrgID: orgID,
		Name: "DraftOnlyEvt", TimingText: "TBD",
	})
	// Draft offer only.
	_, _ = clientsledger.CreateDraftOffer(ctx, h.App, clientsledger.CreateDraftOfferInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID, ClientContactID: contactID,
		PlanType: clientsledger.PlanConcierge, EstimatedHeadcount: 8, RatePerPersonCents: 5000,
	})
	_, err := clientsledger.AppendLedgerEntry(ctx, h.App, clientsledger.AppendLedgerEntryInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID,
		Field: clientsledger.LedgerFieldEstimatedHeadcount, NewValue: "12",
	})
	if !errors.Is(err, clientsledger.ErrUniformNotFound) {
		t.Errorf("draft-only ledger append: got %v, want ErrUniformNotFound", err)
	}
}

// TestService_AppendLedger_AppendOnly: the app role has INSERT-
// only grant on event_ledger (migration 026). Verifies that
// attempting an UPDATE or DELETE through the app role fails.
// Append-only is the A7 binding's load-bearing contract.
func TestService_AppendLedger_AppendOnly(t *testing.T) {
	h, ctx, leadID, eventID, _ := seedSentAPSM(t)

	entryID, err := clientsledger.AppendLedgerEntry(ctx, h.App, clientsledger.AppendLedgerEntryInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID,
		Field: clientsledger.LedgerFieldEstimatedHeadcount, NewValue: "30",
	})
	if err != nil {
		t.Fatalf("append: %v", err)
	}

	// Direct app-role UPDATE attempt — should be rejected at
	// the GRANT level.
	_, err = h.App.Exec(ctx, `UPDATE event_ledger SET new_value='999' WHERE id=$1`, entryID)
	if err == nil {
		t.Error("A7 binding: app role UPDATE on event_ledger should be rejected")
	}
	// Direct app-role DELETE attempt — same.
	_, err = h.App.Exec(ctx, `DELETE FROM event_ledger WHERE id=$1`, entryID)
	if err == nil {
		t.Error("A7 binding: app role DELETE on event_ledger should be rejected")
	}
}

// TestService_AppendLedger_ContractorReadOnly: contractor
// assigned to the event can READ the ledger via
// ReadContractorEventDetail; attempts to APPEND through the
// service fail. (Service AppendLedgerEntry takes an actor; an
// actor whose role is contractor fails the RLS WITH CHECK on
// event_ledger_lead_insert.)
func TestService_AppendLedger_ContractorReadOnly(t *testing.T) {
	h, ctx, leadID, eventID, _ := seedSentAPSM(t)
	contractorID := seedContractorUnderLead(t, h, leadID)

	if _, err := clientsledger.AssignContractor(ctx, h.App, clientsledger.AssignContractorInput{
		ActorID: leadID, RequestID: uuid.New(),
		EventID: eventID, ContractorID: contractorID,
	}); err != nil {
		t.Fatalf("AssignContractor: %v", err)
	}
	// Lead appends → contractor can see it.
	if _, err := clientsledger.AppendLedgerEntry(ctx, h.App, clientsledger.AppendLedgerEntryInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID,
		Field: clientsledger.LedgerFieldEstimatedHeadcount, NewValue: "30",
	}); err != nil {
		t.Fatalf("lead append: %v", err)
	}
	detail, err := clientsledger.ReadContractorEventDetail(ctx, h.App, contractorID, uuid.New(), eventID)
	if err != nil {
		t.Fatalf("contractor read: %v", err)
	}
	if len(detail.LedgerEntries) != 1 {
		t.Errorf("contractor sees ledger: got %d entries, want 1", len(detail.LedgerEntries))
	}
	// Invoice helper should reflect the 30-headcount entry.
	if detail.Invoice.CurrentProjectedTotalCents != 180000 {
		t.Errorf("contractor projected total: got %d, want 180000", detail.Invoice.CurrentProjectedTotalCents)
	}
	if detail.Invoice.SignedDeltaCents != 24000 {
		t.Errorf("contractor delta: got %d, want 24000", detail.Invoice.SignedDeltaCents)
	}

	// Contractor attempts to append → RLS refuses. The lead-
	// insert policy requires actor.role='lead' and
	// purpose='ledger_append'. A contractor under
	// 'ledger_append' fails the EXISTS clause.
	_, err = clientsledger.AppendLedgerEntry(ctx, h.App, clientsledger.AppendLedgerEntryInput{
		ActorID: contractorID, RequestID: uuid.New(), EventID: eventID,
		Field: clientsledger.LedgerFieldEstimatedHeadcount, NewValue: "40",
	})
	if !errors.Is(err, clientsledger.ErrUniformNotFound) {
		t.Errorf("contractor append: got %v, want ErrUniformNotFound", err)
	}
}

// TestComputeInvoiceHelper_NoEntries: zero-entry case returns
// original totals + offer_estimate source + zero delta.
func TestComputeInvoiceHelper_NoEntries(t *testing.T) {
	offer := clientsledger.Offer{
		EstimatedHeadcount: 26,
		RatePerPersonCents: 6000,
		OriginalTotalCents: 156000,
	}
	// computeInvoiceHelper is package-private; exercise via
	// ReadContractorEventDetail's "no ledger" path is covered
	// by the E happy path. Here we just smoke-test the public
	// shape via the seeded fixture.
	h, ctx, leadID, eventID, _ := seedSentAPSM(t)
	detail, _ := clientsledger.ReadEvent(ctx, h.App, leadID, uuid.New(), eventID)
	if detail.Invoice.OriginalTotalCents != offer.OriginalTotalCents {
		t.Errorf("original total: got %d, want %d", detail.Invoice.OriginalTotalCents, offer.OriginalTotalCents)
	}
	if detail.Invoice.CurrentProjectedTotalCents != offer.OriginalTotalCents {
		t.Errorf("projected (no ledger): got %d, want %d", detail.Invoice.CurrentProjectedTotalCents, offer.OriginalTotalCents)
	}
	if detail.Invoice.SignedDeltaCents != 0 {
		t.Errorf("delta: got %d, want 0", detail.Invoice.SignedDeltaCents)
	}
	if detail.Invoice.CurrentHeadcountSource != "offer_estimate" {
		t.Errorf("source: got %q, want offer_estimate", detail.Invoice.CurrentHeadcountSource)
	}
	if detail.Invoice.CurrentHeadcountValue != offer.EstimatedHeadcount {
		t.Errorf("hc: got %d, want %d", detail.Invoice.CurrentHeadcountValue, offer.EstimatedHeadcount)
	}
}

// TestAppendLedgerEntryAndProject_ReturnsPostState: the wrapper
// that the HTTP handler uses returns the new entry + the post-
// state invoice helper in one call. APSM 26 → 30 fixture.
func TestAppendLedgerEntryAndProject_ReturnsPostState(t *testing.T) {
	h, ctx, leadID, eventID, _ := seedSentAPSM(t)
	out, err := clientsledger.AppendLedgerEntryAndProject(ctx, h.App, clientsledger.AppendLedgerEntryInput{
		ActorID: leadID, RequestID: uuid.New(), EventID: eventID,
		Field: clientsledger.LedgerFieldEstimatedHeadcount, NewValue: "30",
		Reason: "client confirmed final guest list",
	})
	if err != nil {
		t.Fatalf("AppendLedgerEntryAndProject: %v", err)
	}
	if out.Entry.NewValue != "30" {
		t.Errorf("entry new value: got %q", out.Entry.NewValue)
	}
	if out.Entry.OldValue != "26" {
		t.Errorf("entry old value: got %q", out.Entry.OldValue)
	}
	if out.Entry.AuthorName == "" {
		t.Error("entry author name should be resolved")
	}
	if out.Invoice.CurrentProjectedTotalCents != 180000 {
		t.Errorf("invoice projected: got %d, want 180000", out.Invoice.CurrentProjectedTotalCents)
	}
	if out.Invoice.SignedDeltaCents != 24000 {
		t.Errorf("invoice delta: got %d, want 24000", out.Invoice.SignedDeltaCents)
	}
}

// TestService_AppendLedger_InputValidation: each missing UUID
// field surfaces as ErrInvalidInput.
func TestService_AppendLedger_InputValidation(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	base := clientsledger.AppendLedgerEntryInput{
		ActorID: uuid.New(), RequestID: uuid.New(), EventID: uuid.New(),
		Field: clientsledger.LedgerFieldEstimatedHeadcount, NewValue: "30",
	}
	cases := []struct {
		name string
		in   clientsledger.AppendLedgerEntryInput
	}{
		{"missing actor", func() clientsledger.AppendLedgerEntryInput { c := base; c.ActorID = uuid.Nil; return c }()},
		{"missing request id", func() clientsledger.AppendLedgerEntryInput { c := base; c.RequestID = uuid.Nil; return c }()},
		{"missing event id", func() clientsledger.AppendLedgerEntryInput { c := base; c.EventID = uuid.Nil; return c }()},
		{"empty new value", func() clientsledger.AppendLedgerEntryInput { c := base; c.NewValue = ""; return c }()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := clientsledger.AppendLedgerEntry(ctx, h.App, c.in)
			if !errors.Is(err, clientsledger.ErrInvalidInput) {
				t.Errorf("%s: got %v, want ErrInvalidInput", c.name, err)
			}
		})
	}
}
