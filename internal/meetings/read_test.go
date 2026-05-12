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

// TestListForContractor_TitleMatchAloneIsInsufficient is the v1.1
// hard-constraint tripwire from docs/M3.4-call-review-design.md.
//
// What it asserts: a Fireflies meeting whose title contains a
// contractor's display name AND that contractor's verified email
// — but whose attendee list does NOT contain that contractor's
// email — MUST NOT appear on that contractor's profile. The only
// acceptable join from a Fireflies meeting to a contractor is
// case-insensitive equality between `people.email` and
// `transcript.meeting_attendees[].email`. Title text never joins.
//
// Why this test matters: the classifier today reads only the
// structured `meeting_attendees[]` field — it never matches on
// title. So this property is structurally true. The risk this
// test guards against is a future "title-hint classifier" path
// (e.g., "use NLP to pick out names in the title") landing as a
// usability win and silently making title-coincidence sufficient
// to attribute a meeting to a contractor.
//
// The test ALSO covers the case where the title-named contractor
// is on the wrong profile while the meeting belongs to a
// DIFFERENT contractor by attendee email. In that case the
// classifier matches the meeting to the attendee-list contractor
// and the title-named contractor should NOT see it at all.
func TestListForContractor_TitleMatchAloneIsInsufficient(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSyncScenario(ctx, t, h.Migration)

	// One meeting that mentions contractor A (Aurora) by display
	// name AND by literal email string in the TITLE, but whose
	// attendee list contains only the lead + contractor B (Tomas).
	// The classifier MUST match on the attendee list (→ Tomas),
	// not on the title text (→ would be Aurora).
	titleMatched := "1:1 with Aurora (" + s.contractorAEm + ") about Q2 — title only mentions Aurora; attendees are lead + Tomas"
	client := &meetings.FakeClient{Pages: [][]meetings.FirefliesTranscript{
		{
			{
				ID:             "tx-title-trip-" + uuid.New().String(),
				Title:          titleMatched,
				DateString:     "2026-05-10T15:00:00Z",
				Duration:       30,
				OrganizerEmail: s.leadEmail,
				TranscriptURL:  "https://app.fireflies.ai/view/title-trip",
				Attendees: []meetings.FirefliesAttendee{
					{Email: s.leadEmail, DisplayName: "Lead"},
					{Email: s.contractorBEm, DisplayName: "Tomas"},
				},
			},
		},
		{},
	}}
	if _, err := meetings.Sync(ctx, h.App, client, meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	// DB-side assertion: the row's subject_person_id is contractor B
	// (the attendee match), NOT contractor A (the title-named one),
	// and the row's mapping_status is 'matched'. If a future
	// classifier change inferred subject from the title, this row
	// would either bind to A or end up ambiguous — both fail here.
	var subject uuid.UUID
	var mapping string
	if err := h.Migration.QueryRow(ctx, `
		SELECT subject_person_id, mapping_status::text
		FROM meeting_records
		WHERE title = $1`, titleMatched,
	).Scan(&subject, &mapping); err != nil {
		t.Fatalf("load meeting: %v", err)
	}
	if mapping != "matched" {
		t.Errorf("title-trip meeting: mapping_status got %q, want \"matched\" (attendee email is B's)", mapping)
	}
	if subject != s.contractorBID {
		t.Errorf("title-trip meeting: subject_person_id got %s, want contractor B %s (attendee-match) — title-named contractor A %s must NOT win",
			subject, s.contractorBID, s.contractorAID)
	}

	// Profile-visibility assertion: contractor A (Aurora, the
	// title-named one) MUST NOT see this meeting on her profile.
	// The classifier matched it to B; A is not in the attendee
	// list; title-coincidence does not cause display.
	listA, err := meetings.ListForContractor(ctx, h.App, s.leadID, s.contractorAID)
	if err != nil {
		t.Fatalf("ListForContractor(A): %v", err)
	}
	for _, m := range listA {
		if m.Title == titleMatched {
			t.Errorf("title-trip meeting %s LEAKED onto contractor A's profile via title-coincidence (A is not in attendees; only B is)", m.ID)
		}
	}

	// Profile-visibility assertion: contractor B (Tomas, the
	// attendee match) MUST see the meeting — the test would be
	// meaningless if the row was just invisible everywhere.
	listB, err := meetings.ListForContractor(ctx, h.App, s.leadID, s.contractorBID)
	if err != nil {
		t.Fatalf("ListForContractor(B): %v", err)
	}
	found := false
	for _, m := range listB {
		if m.Title == titleMatched {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("title-trip meeting did NOT appear on contractor B's profile despite B being in attendees — this test setup is broken; check the seedSyncScenario relationship")
	}
}

// TestClassify_DoesNotInferSubjectFromTitle is the second half of
// the v1.1 hard-constraint tripwire. It asserts the classifier
// does NOT infer `subject_person_id` from title text when NO
// contractor email is in the attendee list — the row lands as
// `unmatched` with subject NULL, even if multiple contractor
// names appear verbatim in the title.
//
// This is a stricter version of the first tripwire: the first
// proves "attendee wins over title"; this proves "title alone
// produces zero attribution," not even ambiguous attribution.
func TestClassify_DoesNotInferSubjectFromTitle(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSyncScenario(ctx, t, h.Migration)

	// A meeting whose title mentions BOTH contractor display
	// names AND both contractor emails, but whose attendee list
	// contains only the lead + an external (non-contractor)
	// party. The classifier MUST treat this as `unmatched` with
	// subject_person_id NULL.
	titleHeavy := "Q2 strategy: Aurora (" + s.contractorAEm + ") and Tomas (" + s.contractorBEm + ") — names + emails in title, neither in attendees"
	client := &meetings.FakeClient{Pages: [][]meetings.FirefliesTranscript{
		{
			{
				ID:             "tx-title-heavy-" + uuid.New().String(),
				Title:          titleHeavy,
				DateString:     "2026-05-10T16:00:00Z",
				Duration:       45,
				OrganizerEmail: s.leadEmail,
				TranscriptURL:  "https://app.fireflies.ai/view/title-heavy",
				Attendees: []meetings.FirefliesAttendee{
					{Email: s.leadEmail, DisplayName: "Lead"},
					{Email: s.externalEmail, DisplayName: "Outside Person"},
				},
			},
		},
		{},
	}}
	if _, err := meetings.Sync(ctx, h.App, client, meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	// Subject MUST be NULL; mapping MUST be 'unmatched'. Any
	// future classifier change that scans the title for contractor
	// names / emails would set subject_person_id to A or B (or
	// produce 'ambiguous' if it detected both) — all failure modes.
	var subject *uuid.UUID
	var mapping string
	if err := h.Migration.QueryRow(ctx, `
		SELECT subject_person_id, mapping_status::text
		FROM meeting_records
		WHERE title = $1`, titleHeavy,
	).Scan(&subject, &mapping); err != nil {
		t.Fatalf("load meeting: %v", err)
	}
	if subject != nil {
		t.Errorf("title-heavy meeting: subject_person_id got %s, want NULL — title text MUST NOT cause subject inference", *subject)
	}
	if mapping != "unmatched" {
		t.Errorf("title-heavy meeting: mapping_status got %q, want \"unmatched\" (no contractor email is in attendees; title mentions do NOT count)", mapping)
	}

	// And neither contractor's profile shows the meeting. The
	// previous test covered "A doesn't see a meeting matched to B"
	// via title-coincidence; this one covers "neither contractor
	// sees a meeting whose attendee list has zero contractor
	// emails, even if the title is heavy with their names."
	for _, cid := range []uuid.UUID{s.contractorAID, s.contractorBID} {
		got, err := meetings.ListForContractor(ctx, h.App, s.leadID, cid)
		if err != nil {
			t.Fatalf("ListForContractor(%s): %v", cid, err)
		}
		for _, m := range got {
			if m.Title == titleHeavy {
				t.Errorf("title-heavy meeting LEAKED onto contractor %s's profile despite no contractor email in attendees", cid)
			}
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
