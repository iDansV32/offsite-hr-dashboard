package meetings_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/audit"
	"offsite.com/hr-dashboard/internal/meetings"
	"offsite.com/hr-dashboard/internal/testharness"
)

// readScenario extends syncScenario with a second lead so the
// cross-lead RLS check has someone to deny.
type readScenario struct {
	*syncScenario
	otherLeadID    uuid.UUID
	otherLeadEmail string
	policyOwnerID  uuid.UUID
	meetingID      uuid.UUID
	ambiguousID    uuid.UUID
}

func seedReadScenario(ctx context.Context, t *testing.T, h *testharness.Harness) *readScenario {
	t.Helper()
	s := &readScenario{syncScenario: seedSyncScenario(ctx, t, h.Migration)}
	suffix := uuid.New().String()[:8]
	s.otherLeadEmail = "lead-other-" + suffix + "@example.com"
	s.otherLeadID = insertPersonWithEmail(ctx, t, h.Migration, "lead", "Other Lead", s.otherLeadEmail)
	s.policyOwnerID = insertPersonWithEmail(ctx, t, h.Migration, "policy_owner", "Policy Owner",
		"policy-"+suffix+"@example.com")

	// One matched meeting for contractor A (visible to s.leadID).
	matched := &meetings.FakeClient{Pages: [][]meetings.FirefliesTranscript{
		{
			{
				ID:             "tx-read-matched-" + uuid.New().String(),
				Title:          "1:1 for read test " + suffix,
				DateString:     "2026-05-10T15:00:00Z",
				Duration:       30,
				OrganizerEmail: s.leadEmail,
				TranscriptURL:  "https://app.fireflies.ai/view/read-matched",
				Attendees: []meetings.FirefliesAttendee{
					{Email: s.leadEmail, DisplayName: "Lead"},
					{Email: s.contractorAEm, DisplayName: "Aurora"},
				},
			},
		},
		{},
	}}
	if _, err := meetings.Sync(ctx, h.App, matched, meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed matched meeting: %v", err)
	}
	if err := h.Migration.QueryRow(ctx,
		`SELECT id FROM meeting_records WHERE title = $1`,
		"1:1 for read test "+suffix,
	).Scan(&s.meetingID); err != nil {
		t.Fatalf("load matched meeting id: %v", err)
	}

	// One ambiguous meeting (both contractors A and B).
	ambig := &meetings.FakeClient{Pages: [][]meetings.FirefliesTranscript{
		{
			{
				ID:             "tx-read-ambig-" + uuid.New().String(),
				Title:          "Ambiguous for read test " + suffix,
				DateString:     "2026-05-11T15:00:00Z",
				Duration:       30,
				OrganizerEmail: s.leadEmail,
				TranscriptURL:  "https://app.fireflies.ai/view/read-ambig",
				Attendees: []meetings.FirefliesAttendee{
					{Email: s.leadEmail},
					{Email: s.contractorAEm},
					{Email: s.contractorBEm},
				},
			},
		},
		{},
	}}
	if _, err := meetings.Sync(ctx, h.App, ambig, meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed ambiguous meeting: %v", err)
	}
	if err := h.Migration.QueryRow(ctx,
		`SELECT id FROM meeting_records WHERE title = $1`,
		"Ambiguous for read test "+suffix,
	).Scan(&s.ambiguousID); err != nil {
		t.Fatalf("load ambiguous meeting id: %v", err)
	}

	return s
}

// TestListForContractor_VisibleToCurrentLead: the lead who currently
// leads contractor A sees the matched meeting.
func TestListForContractor_VisibleToCurrentLead(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedReadScenario(ctx, t, h)

	got, err := meetings.ListForContractor(ctx, h.App, s.leadID, s.contractorAID)
	if err != nil {
		t.Fatalf("ListForContractor: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d meetings; want 1", len(got))
	}
	if got[0].ID != s.meetingID {
		t.Errorf("meeting id: got %s want %s", got[0].ID, s.meetingID)
	}
	if got[0].MeetingType != meetings.MeetingTypeOneOnOne {
		t.Errorf("meeting_type: got %q want one_on_one", got[0].MeetingType)
	}
	if got[0].ParticipantCount != 2 {
		t.Errorf("participant count: got %d want 2", got[0].ParticipantCount)
	}
}

// TestListForContractor_HiddenFromOtherLead: a lead with no
// relationship to contractor A sees nothing — RLS makes the row
// invisible.
func TestListForContractor_HiddenFromOtherLead(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedReadScenario(ctx, t, h)

	got, err := meetings.ListForContractor(ctx, h.App, s.otherLeadID, s.contractorAID)
	if err != nil {
		t.Fatalf("ListForContractor: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %d meetings; want 0 (other lead has no relationship)", len(got))
	}
}

// TestListForContractor_AmbiguousHiddenFromLead: NULL-subject meetings
// (ambiguous/unmatched) never appear in the lead's list — they have no
// contractor to attach to.
func TestListForContractor_AmbiguousHiddenFromLead(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedReadScenario(ctx, t, h)

	// Even the assigned lead should not see ambiguous (NULL subject)
	// meetings when listing by contractor.
	got, err := meetings.ListForContractor(ctx, h.App, s.leadID, s.contractorAID)
	if err != nil {
		t.Fatalf("ListForContractor: %v", err)
	}
	for _, m := range got {
		if m.ID == s.ambiguousID {
			t.Errorf("ambiguous meeting %s leaked into lead list", m.ID)
		}
	}
}

// TestReadMeeting_AuditTrail: a successful read lands one
// authorization row AND one delivery row, both with request_id matching
// the caller's. Authorization carries the allow decision; delivery
// carries the delivered outcome.
func TestReadMeeting_AuditTrail(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedReadScenario(ctx, t, h)

	requestID := uuid.New()
	res, err := meetings.ReadMeeting(ctx, h.App, s.leadID, s.meetingID, requestID)
	if err != nil {
		t.Fatalf("ReadMeeting: %v", err)
	}
	if res.Decision != audit.Allow {
		t.Errorf("decision: got %q want allow", res.Decision)
	}
	if res.Outcome != audit.Delivered {
		t.Errorf("outcome: got %q want delivered", res.Outcome)
	}
	if res.Detail.ID != s.meetingID {
		t.Errorf("detail id: got %s want %s", res.Detail.ID, s.meetingID)
	}
	if len(res.Detail.Participants) != 2 {
		t.Errorf("participants: got %d want 2", len(res.Detail.Participants))
	}

	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_authorization_decisions
		WHERE request_id = $1 AND decision = 'allow'
		  AND purpose_name = 'meeting_view' AND record_type = 'meeting'`,
		1, requestID)
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_delivery_results
		WHERE request_id = $1 AND outcome = 'delivered'
		  AND purpose_name = 'meeting_view'`,
		1, requestID)
	// Subject is also recorded on the authorization row (folded in by
	// DeciderExtras).
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_authorization_decisions
		WHERE request_id = $1 AND subject_person_id = $2`,
		1, requestID, s.contractorAID)
}

// TestReadMeeting_CrossLeadDeny: a lead with no relationship to the
// subject gets uniform_not_found. Authorization row records the deny;
// no delivery row lands.
func TestReadMeeting_CrossLeadDeny(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedReadScenario(ctx, t, h)

	requestID := uuid.New()
	res, err := meetings.ReadMeeting(ctx, h.App, s.otherLeadID, s.meetingID, requestID)
	if !errors.Is(err, meetings.ErrUniformNotFound) {
		t.Fatalf("err: got %v want ErrUniformNotFound", err)
	}
	if res.Decision != audit.DenyNoGrant {
		t.Errorf("decision: got %q want deny_no_grant", res.Decision)
	}
	if res.Detail.ID != uuid.Nil {
		t.Error("detail should be empty on deny")
	}

	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_authorization_decisions
		WHERE request_id = $1 AND decision = 'deny_no_grant'`,
		1, requestID)
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM audit.read_delivery_results WHERE request_id = $1`,
		0, requestID)
}

// TestReadMeeting_AmbiguousNotVisibleToLead: an ambiguous meeting (no
// subject_person_id) is invisible to any lead under
// purpose=meeting_view. Same uniform shape as cross-lead.
func TestReadMeeting_AmbiguousNotVisibleToLead(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedReadScenario(ctx, t, h)

	res, err := meetings.ReadMeeting(ctx, h.App, s.leadID, s.ambiguousID, uuid.New())
	if !errors.Is(err, meetings.ErrUniformNotFound) {
		t.Fatalf("err: got %v want ErrUniformNotFound", err)
	}
	if res.Decision != audit.DenyNoGrant {
		t.Errorf("decision: got %q want deny_no_grant", res.Decision)
	}
}

// TestReadMeeting_InactiveAuthDeny: a lead with auth_active=false is
// denied with deny_inactive_auth even when the relationship exists.
func TestReadMeeting_InactiveAuthDeny(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedReadScenario(ctx, t, h)

	mustExec(ctx, t, h.Migration,
		`UPDATE people SET auth_active = false WHERE id = $1`, s.leadID)

	res, err := meetings.ReadMeeting(ctx, h.App, s.leadID, s.meetingID, uuid.New())
	if !errors.Is(err, meetings.ErrUniformNotFound) {
		t.Fatalf("err: got %v want ErrUniformNotFound", err)
	}
	if res.Decision != audit.DenyInactiveAuth {
		t.Errorf("decision: got %q want deny_inactive_auth", res.Decision)
	}
}

// TestListForContractor_EndedRelationshipDeny: when the relationship
// row's ended_at is set, the lead no longer sees the contractor's
// meetings. RLS lookup uses ended_at IS NULL.
func TestListForContractor_EndedRelationshipDeny(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedReadScenario(ctx, t, h)

	mustExec(ctx, t, h.Migration, `
		UPDATE relationships SET ended_at = NOW()
		WHERE lead_id = $1 AND contractor_id = $2`,
		s.leadID, s.contractorAID)

	got, err := meetings.ListForContractor(ctx, h.App, s.leadID, s.contractorAID)
	if err != nil {
		t.Fatalf("ListForContractor: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("expected 0 meetings after relationship ended; got %d", len(got))
	}
}

// TestReadMeeting_PolicyOwnerCannotUseLeadPurpose: policy_owner does
// NOT inherit lead's purpose=meeting_view. The RLS policy for
// policy_owner only matches purpose=meeting_intake_review. A
// policy_owner calling ReadMeeting (which uses meeting_view) gets
// deny_no_grant — because no row is visible under that purpose.
func TestReadMeeting_PolicyOwnerCannotUseLeadPurpose(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedReadScenario(ctx, t, h)

	res, err := meetings.ReadMeeting(ctx, h.App, s.policyOwnerID, s.meetingID, uuid.New())
	if !errors.Is(err, meetings.ErrUniformNotFound) {
		t.Fatalf("err: got %v want ErrUniformNotFound", err)
	}
	if res.Decision != audit.DenyNoGrant {
		t.Errorf("decision: got %q want deny_no_grant", res.Decision)
	}
}

// (We don't add a test for the policy_owner intake_review surface in
// M3.1a — the UI for that lands in a later slice. The migration's
// SELECT policy for purpose=meeting_intake_review is exercised
// indirectly by ListForContractor not exposing ambiguous rows to leads
// at all.)
