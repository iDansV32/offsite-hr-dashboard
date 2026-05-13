package clientsledger

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// APSMFixture is the binding A12 fixture: APSM 2025 Offsite,
// Concierge Plus, 26 headcount × $60/person = $1,560.
//
// Reserved as the end-to-end smoke target for commit E
// (contractor view) and commit F (invoice helper). In commit C
// it provides a known-shape row for testing the lead create
// flow and for the lead's live-smoke walk-through.
const (
	APSMOrgName            = "APSM"
	APSMContactName        = "Tyson"
	APSMContactTitle       = "Director of Sales / Co-owner"
	APSMEventName          = "APSM 2025 Offsite"
	APSMEventTiming        = "Targeting first or second week of November 2025"
	APSMPlanType           = PlanConciergePlus
	APSMEstimatedHeadcount = 26
	APSMRatePerPersonCents = 6000   // $60/person
	APSMOriginalTotalCents = 156000 // 26 × $60 = $1,560
)

// APSMFixtureIDs carries the row IDs the seeder creates so test
// + smoke callers can chain into them.
type APSMFixtureIDs struct {
	OrgID     uuid.UUID
	ContactID uuid.UUID
	EventID   uuid.UUID
	OfferID   uuid.UUID
}

// SeedAPSMFixture seeds the A12 APSM scenario as the supplied
// lead. Returns the created row IDs. Idempotent for test
// safety: if a client_org named "APSM" exists for the lead,
// the seeder reuses it.
//
// Runs entirely through the public service surface (CreateClient
// + CreateEvent + CreateDraftOffer) so the fixture exercises
// the same code path the lead UI does. The lead must already
// exist in `people` with role='lead' and auth_active=true; the
// caller is responsible for that prerequisite.
func SeedAPSMFixture(ctx context.Context, pool *pgxpool.Pool, leadID uuid.UUID) (*APSMFixtureIDs, error) {
	orgID, contactID, err := CreateClient(ctx, pool, CreateClientInput{
		ActorID:             leadID,
		RequestID:           uuid.New(),
		Name:                APSMOrgName,
		PrimaryContactName:  APSMContactName,
		PrimaryContactTitle: APSMContactTitle,
	})
	if err != nil {
		return nil, err
	}
	eventID, err := CreateEvent(ctx, pool, CreateEventInput{
		ActorID:     leadID,
		RequestID:   uuid.New(),
		ClientOrgID: orgID,
		Name:        APSMEventName,
		TimingText:  APSMEventTiming,
	})
	if err != nil {
		return nil, err
	}
	offerID, err := CreateDraftOffer(ctx, pool, CreateDraftOfferInput{
		ActorID:            leadID,
		RequestID:          uuid.New(),
		EventID:            eventID,
		ClientContactID:    contactID,
		PlanType:           APSMPlanType,
		EstimatedHeadcount: APSMEstimatedHeadcount,
		RatePerPersonCents: APSMRatePerPersonCents,
		CurrencyCode:       "USD",
		Notes:              "Includes venue scout, vendor coordination, day-of management. Final headcount confirmed 30 days out.",
	})
	if err != nil {
		return nil, err
	}
	return &APSMFixtureIDs{
		OrgID:     orgID,
		ContactID: contactID,
		EventID:   eventID,
		OfferID:   offerID,
	}, nil
}
