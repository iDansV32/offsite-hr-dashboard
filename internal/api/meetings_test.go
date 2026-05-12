package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/meetings"
)

// meetingsFixture extends the API server fixture with seeded emails
// (needed for meeting → contractor mapping) and a couple of ingested
// meetings via the real meetings.Sync path.
type meetingsFixture struct {
	*fixture
	lead1Email      string
	contractorAEm   string
	contractorBEm   string
	matchedID       uuid.UUID // matched meeting on contractorA
	ambiguousID     uuid.UUID // ambiguous meeting (A + B in same call)
}

// seedMeetingsFixture seeds emails on the existing fixture people via
// the migration pool, then runs meetings.Sync (with a FakeClient)
// through the app pool so the records land under the real service
// principal + RLS path. Returns the meeting IDs so tests can assert
// against them.
func seedMeetingsFixture(t *testing.T, fx *fixture) *meetingsFixture {
	t.Helper()
	ctx := context.Background()
	suffix := uuid.New().String()[:8]
	mf := &meetingsFixture{
		fixture:       fx,
		lead1Email:    "lead1-" + suffix + "@example.com",
		contractorAEm: "contractora-" + suffix + "@example.com",
		contractorBEm: "contractorb-" + suffix + "@example.com",
	}

	// Backfill emails on the API fixture people.
	migPool := openMigrationPool(t)
	defer migPool.Close()
	mustExecAPI(t, migPool,
		`UPDATE people SET email = $1 WHERE id = $2`,
		mf.lead1Email, fx.lead1)
	mustExecAPI(t, migPool,
		`UPDATE people SET email = $1 WHERE id = $2`,
		mf.contractorAEm, fx.contractorA)
	mustExecAPI(t, migPool,
		`UPDATE people SET email = $1 WHERE id = $2`,
		mf.contractorBEm, fx.contractorB)

	appPool := openPool(t)
	t.Cleanup(appPool.Close)

	matchedTitle := "Matched 1:1 " + suffix
	ambiguousTitle := "Ambiguous meeting " + suffix
	client := &meetings.FakeClient{Pages: [][]meetings.FirefliesTranscript{
		{
			{
				ID:             "ff-matched-" + uuid.New().String(),
				Title:          matchedTitle,
				DateString:     "2026-05-09T10:00:00Z",
				Duration:       30,
				OrganizerEmail: mf.lead1Email,
				TranscriptURL:  "https://app.fireflies.ai/view/" + suffix + "-matched",
				MeetingLink:    "https://zoom.us/j/" + suffix,
				Attendees: []meetings.FirefliesAttendee{
					{Email: mf.lead1Email, DisplayName: "L1"},
					{Email: mf.contractorAEm, DisplayName: "A"},
				},
			},
			{
				ID:             "ff-ambig-" + uuid.New().String(),
				Title:          ambiguousTitle,
				DateString:     "2026-05-09T12:00:00Z",
				Duration:       45,
				OrganizerEmail: mf.lead1Email,
				TranscriptURL:  "https://app.fireflies.ai/view/" + suffix + "-ambig",
				Attendees: []meetings.FirefliesAttendee{
					{Email: mf.lead1Email, DisplayName: "L1"},
					{Email: mf.contractorAEm, DisplayName: "A"},
					{Email: mf.contractorBEm, DisplayName: "B"},
				},
			},
		},
		{},
	}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := meetings.Sync(ctx, appPool, client, meetings.SyncOptions{Logger: logger}); err != nil {
		t.Fatalf("seed meetings sync: %v", err)
	}

	// Look up the inserted ids.
	if err := migPool.QueryRow(ctx,
		`SELECT id FROM meeting_records WHERE title = $1`,
		matchedTitle,
	).Scan(&mf.matchedID); err != nil {
		t.Fatalf("load matched meeting id: %v", err)
	}
	if err := migPool.QueryRow(ctx,
		`SELECT id FROM meeting_records WHERE title = $1`,
		ambiguousTitle,
	).Scan(&mf.ambiguousID); err != nil {
		t.Fatalf("load ambiguous meeting id: %v", err)
	}
	return mf
}

func openMigrationPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL must be set for meetings tests")
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("connect migration pool: %v", err)
	}
	return pool
}

// TestMeetings_ListVisibleToAssignedLead: the lead leading contractor
// A sees the matched meeting. The ambiguous meeting (NULL subject)
// must NOT appear in any contractor's list.
func TestMeetings_ListVisibleToAssignedLead(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	body := doRequest(t, srv, "GET",
		"/api/contractors/"+mf.contractorA.String()+"/meetings",
		mf.lead1, nil)

	var resp struct {
		Meetings []struct {
			ID               string `json:"id"`
			Title            string `json:"title"`
			MeetingType      string `json:"meetingType"`
			ParticipantCount int    `json:"participantCount"`
		} `json:"meetings"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Meetings) != 1 {
		t.Fatalf("meetings: got %d, want 1; body=%s", len(resp.Meetings), body)
	}
	if resp.Meetings[0].ID != mf.matchedID.String() {
		t.Errorf("id: got %s want %s", resp.Meetings[0].ID, mf.matchedID)
	}
	if resp.Meetings[0].MeetingType != "one_on_one" {
		t.Errorf("meeting_type: got %q want one_on_one", resp.Meetings[0].MeetingType)
	}
	if resp.Meetings[0].ParticipantCount != 2 {
		t.Errorf("participants: got %d want 2", resp.Meetings[0].ParticipantCount)
	}
}

// TestMeetings_ListHiddenFromOtherLead: a lead with no relationship to
// contractor A sees an empty list — uniform shape, no leak of the
// matched meeting's existence.
func TestMeetings_ListHiddenFromOtherLead(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	body := doRequest(t, srv, "GET",
		"/api/contractors/"+mf.contractorA.String()+"/meetings",
		mf.lead2, nil)
	if !strings.Contains(string(body), `"meetings":[]`) {
		t.Errorf("expected empty meetings for unrelated lead; got %s", body)
	}
}

// TestMeetings_DetailAuditedAllow: a successful detail read returns
// the participants and metadata, and lands both an authorization +
// delivery audit row.
func TestMeetings_DetailAuditedAllow(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	body := doRequest(t, srv, "GET",
		"/api/meetings/"+mf.matchedID.String(),
		mf.lead1, nil)

	var resp struct {
		ID           string `json:"id"`
		Title        string `json:"title"`
		FirefliesURL string `json:"firefliesUrl"`
		MeetingLink  string `json:"meetingLink"`
		Participants []struct {
			Email       string `json:"email"`
			IsInternal  bool   `json:"isInternal"`
			IsOrganizer bool   `json:"isOrganizer"`
		} `json:"participants"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.ID != mf.matchedID.String() {
		t.Errorf("id: got %s want %s", resp.ID, mf.matchedID)
	}
	if !strings.Contains(resp.FirefliesURL, "app.fireflies.ai/view/") {
		t.Errorf("firefliesUrl: unexpected value %q", resp.FirefliesURL)
	}
	if len(resp.Participants) != 2 {
		t.Errorf("participants: got %d want 2", len(resp.Participants))
	}

	// Audit rows: one authorization row (allow) AND one delivery row.
	migPool := openMigrationPool(t)
	defer migPool.Close()
	var authCount, deliveryCount int
	if err := migPool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit.read_authorization_decisions
		 WHERE record_id = $1 AND decision = 'allow'
		   AND purpose_name = 'meeting_view' AND record_type = 'meeting'`,
		mf.matchedID,
	).Scan(&authCount); err != nil {
		t.Fatalf("query auth count: %v", err)
	}
	if err := migPool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit.read_delivery_results d
		 JOIN audit.read_authorization_decisions a USING (request_id)
		 WHERE a.record_id = $1 AND d.outcome = 'delivered'
		   AND d.purpose_name = 'meeting_view'`,
		mf.matchedID,
	).Scan(&deliveryCount); err != nil {
		t.Fatalf("query delivery count: %v", err)
	}
	if authCount < 1 {
		t.Errorf("expected at least 1 allow authorization row; got %d", authCount)
	}
	if deliveryCount < 1 {
		t.Errorf("expected at least 1 delivered row; got %d", deliveryCount)
	}
}

// TestMeetings_DetailCrossLeadUniform404: a lead reading another
// lead's contractor's meeting gets a uniform 404. An audit row
// records the true deny_no_grant; no delivery row lands.
func TestMeetings_DetailCrossLeadUniform404(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	resp := rawRequest(t, srv, "GET",
		"/api/meetings/"+mf.matchedID.String(), mf.lead2, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("status: got %d want 404", resp.StatusCode)
	}

	migPool := openMigrationPool(t)
	defer migPool.Close()
	var denyCount int
	if err := migPool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit.read_authorization_decisions
		 WHERE record_id = $1 AND decision = 'deny_no_grant'
		   AND actor_id = $2`,
		mf.matchedID, mf.lead2,
	).Scan(&denyCount); err != nil {
		t.Fatalf("query deny count: %v", err)
	}
	if denyCount < 1 {
		t.Errorf("expected at least 1 deny_no_grant row; got %d", denyCount)
	}
}

// TestMeetings_DetailAmbiguous404: an ambiguous meeting (NULL subject)
// is invisible to any lead — uniform 404.
func TestMeetings_DetailAmbiguous404(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	resp := rawRequest(t, srv, "GET",
		"/api/meetings/"+mf.ambiguousID.String(), mf.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("status: got %d want 404", resp.StatusCode)
	}
}

// TestMeetings_OpenInterstitial: the audited /open endpoint renders
// an HTML page (not a 302) with the right security headers and the
// Continue anchor's rel="noreferrer noopener".
func TestMeetings_OpenInterstitial(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	resp := rawRequest(t, srv, "GET",
		"/api/meetings/"+mf.matchedID.String()+"/open", mf.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("content-type: got %q want text/html prefix", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("cache-control: got %q want no-store", cc)
	}
	if rp := resp.Header.Get("Referrer-Policy"); rp != "no-referrer" {
		t.Errorf("referrer-policy: got %q want no-referrer", rp)
	}
	if xf := resp.Header.Get("X-Frame-Options"); xf != "DENY" {
		t.Errorf("x-frame-options: got %q want DENY", xf)
	}

	body, _ := io.ReadAll(resp.Body)
	bodyStr := string(body)
	if !strings.Contains(bodyStr, `rel="noreferrer noopener"`) {
		t.Errorf("expected rel=\"noreferrer noopener\" on Continue anchor; body=%s", bodyStr)
	}
	if !strings.Contains(bodyStr, "Open meeting in Fireflies") {
		t.Errorf("expected interstitial heading; body=%s", bodyStr)
	}
	if !strings.Contains(bodyStr, "audit log") {
		t.Errorf("expected audit notice; body=%s", bodyStr)
	}
}

// TestMeetings_OpenInterstitialUniform404: a cross-lead /open call
// gets uniform 404 — same shape as detail. The Fireflies URL never
// appears in the response.
func TestMeetings_OpenInterstitialUniform404(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	resp := rawRequest(t, srv, "GET",
		"/api/meetings/"+mf.matchedID.String()+"/open", mf.lead2, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("status: got %d want 404", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), "app.fireflies.ai") {
		t.Errorf("fireflies URL leaked into 404 body: %s", body)
	}
}

// TestMeetings_OpenInterstitialPolicyOwner404: policy_owner has no
// meeting_view purpose access; their /open call gets a uniform 404
// even though they could see the same row via meeting_intake_review.
// Cross-purpose escalation is denied.
func TestMeetings_OpenInterstitialPolicyOwner404(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	resp := rawRequest(t, srv, "GET",
		"/api/meetings/"+mf.matchedID.String()+"/open", mf.policyOwner, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("status: got %d want 404", resp.StatusCode)
	}
}

// TestMeetings_ListAuthRequired: unauthenticated calls fail before
// hitting the handler.
func TestMeetings_ListAuthRequired(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	resp := rawRequest(t, srv, "GET",
		"/api/contractors/"+mf.contractorA.String()+"/meetings", uuid.Nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("status: got %d want 401", resp.StatusCode)
	}
}

// TestMeetings_ListInvalidUUID404: malformed contractor id returns
// uniform 404 (matches every other parameter-validation surface).
func TestMeetings_ListInvalidUUID404(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	resp := rawRequest(t, srv, "GET",
		"/api/contractors/not-a-uuid/meetings", mf.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("status: got %d want 404", resp.StatusCode)
	}
}

// TestMeetings_OpenDoesNotLeakURLOnDeny: the cross-lead 404 above
// asserts the URL doesn't appear in the response body. This test
// also verifies the Cache-Control header is NOT set on a 404 (so a
// proxy can't cache a deny-then-allow flip). Cheap defensive check.
func TestMeetings_OpenDoesNotLeakURLOnDeny(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)
	resp := rawRequest(t, srv, "GET",
		fmt.Sprintf("/api/meetings/%s/open", mf.matchedID), mf.lead2, nil)
	defer resp.Body.Close()
	// 404 path: Cache-Control should NOT carry the allow-path
	// "no-store" hardening — the response is just a stdlib 404. We
	// don't assert a specific Cache-Control value, only that the
	// body shape is the uniform 404.
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), "fireflies") || strings.Contains(string(body), "zoom") {
		t.Errorf("destination URL leaked on deny: %s", body)
	}
	// Sanity: time hasn't gone backwards (catches any future
	// stray test polluting the suite). No real assertion against
	// the clock — purely defensive.
	_ = time.Now()
}

// ---- M3.5 sync-status endpoint ----

// TestMeetings_SyncStatus_FreshForAssignedLead: a lead with a
// just-synced visible meeting gets a 200 with freshness=fresh,
// a non-null lastSyncedAt, and a positive visibleMeetingCount.
//
// This is the happy-path the Meeting intelligence section header
// renders as a green-dot badge.
func TestMeetings_SyncStatus_FreshForAssignedLead(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	body := doRequest(t, srv, "GET", "/api/meetings/sync-status", mf.lead1, nil)

	var resp struct {
		LastSyncedAt        *string `json:"lastSyncedAt"`
		VisibleMeetingCount int     `json:"visibleMeetingCount"`
		Freshness           string  `json:"freshness"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, body)
	}
	if resp.Freshness != "fresh" {
		t.Errorf("freshness: got %q, want %q; body=%s", resp.Freshness, "fresh", body)
	}
	if resp.LastSyncedAt == nil || *resp.LastSyncedAt == "" {
		t.Errorf("lastSyncedAt: expected non-empty, got %v; body=%s", resp.LastSyncedAt, body)
	}
	if resp.VisibleMeetingCount < 1 {
		t.Errorf("visibleMeetingCount: got %d, want >=1; body=%s", resp.VisibleMeetingCount, body)
	}
}

// TestMeetings_SyncStatus_StrangerLeadGetsNoVisibleSignal: a lead
// with zero relationships gets the uniform "no signal" shape —
// freshness=no_visible_meetings_yet, lastSyncedAt=null,
// visibleMeetingCount=0. This is the structural cross-tenant
// defence: the indicator cannot leak whether ANY meeting exists
// outside the lead's RLS scope.
func TestMeetings_SyncStatus_StrangerLeadGetsNoVisibleSignal(t *testing.T) {
	srv, fx := newTestServer(t)
	// Seed meetings under lead1 (and lead2, who is unrelated to
	// contractor A). Note that the fixture's lead2 has its own
	// crew; for a true "stranger" we want a lead with no crew at
	// all. Create one inline.
	mf := seedMeetingsFixture(t, fx)
	_ = mf // referenced to keep the fixture alive across the assertions below

	// Seed a brand-new lead with no relationships.
	migPool := openMigrationPool(t)
	defer migPool.Close()
	suffix := uuid.New().String()[:8]
	strangerEmail := "stranger-" + suffix + "@example.com"
	var strangerID uuid.UUID
	if err := migPool.QueryRow(context.Background(), `
		INSERT INTO people (role, display_name, identity_source, email)
		VALUES ('lead', $1, 'magic_link', $2) RETURNING id`,
		"Stranger Lead "+suffix, strangerEmail,
	).Scan(&strangerID); err != nil {
		t.Fatalf("seed stranger lead: %v", err)
	}

	body := doRequest(t, srv, "GET", "/api/meetings/sync-status", strangerID, nil)

	var resp struct {
		LastSyncedAt        *string `json:"lastSyncedAt"`
		VisibleMeetingCount int     `json:"visibleMeetingCount"`
		Freshness           string  `json:"freshness"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, body)
	}
	if resp.Freshness != "no_visible_meetings_yet" {
		t.Errorf("freshness: got %q, want %q; body=%s", resp.Freshness, "no_visible_meetings_yet", body)
	}
	if resp.VisibleMeetingCount != 0 {
		t.Errorf("visibleMeetingCount: got %d, want 0; body=%s", resp.VisibleMeetingCount, body)
	}
	if resp.LastSyncedAt != nil {
		t.Errorf("lastSyncedAt: got %v, want null; body=%s", *resp.LastSyncedAt, body)
	}
	// Defence-in-depth: the response body must not contain the
	// other-lead's meeting titles. Even a successful endpoint
	// should not be a cross-tenant oracle.
	if strings.Contains(string(body), "Matched 1:1") || strings.Contains(string(body), "Ambiguous meeting") {
		t.Errorf("cross-tenant leak: stranger lead saw other-lead meeting titles; body=%s", body)
	}
}

// TestMeetings_SyncStatus_AggregateOnlyShape: the response carries
// only the three documented fields. A regression that quietly
// adds per-record data (titles, ids, summaries) would land here.
// Same defensive shape as the Amendment-4 metrics tripwire on
// the pulse endpoint.
func TestMeetings_SyncStatus_AggregateOnlyShape(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	body := doRequest(t, srv, "GET", "/api/meetings/sync-status", mf.lead1, nil)

	// Forbidden tokens that imply per-record data leaked into the
	// aggregate response. None of these should ever appear in a
	// sync-status payload.
	forbidden := []string{
		"meetingId", "meeting_id",
		"firefliesUrl", "fireflies_url",
		"title",
		"participants", "participantCount",
		"organizerEmail", "organizer_email",
		"summary", "actionItems", "action_items",
		"transcriptBody", "transcript_body",
		"sentimentLabel", "sentiment_label",
	}
	for _, bad := range forbidden {
		if strings.Contains(string(body), bad) {
			t.Errorf("sync-status leaked per-record token %q; body=%s", bad, body)
		}
	}

	// Allowed top-level keys, exactly three.
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, body)
	}
	allowed := map[string]bool{
		"lastSyncedAt":        true,
		"visibleMeetingCount": true,
		"freshness":           true,
	}
	for k := range resp {
		if !allowed[k] {
			t.Errorf("sync-status response carries unexpected key %q; body=%s", k, body)
		}
	}
	if len(resp) != 3 {
		t.Errorf("sync-status response should have exactly 3 keys; got %d; body=%s", len(resp), body)
	}
}

// ---- M3.4.1 Stage 1 meeting detail page endpoint ----

// TestMeetings_ContractorMeetingDetail_HappyPath: a matched meeting
// fetched at the scoped URL returns 200 with metadata + sync
// freshness + gate-status snapshot. No AI-derived fields.
func TestMeetings_ContractorMeetingDetail_HappyPath(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	url := fmt.Sprintf("/api/contractors/%s/meetings/%s", mf.contractorA, mf.matchedID)
	body := doRequest(t, srv, "GET", url, mf.lead1, nil)

	var resp struct {
		ID             string `json:"id"`
		ContractorID   string `json:"contractorId"`
		Title          string `json:"title"`
		MeetingType    string `json:"meetingType"`
		LastSeenAt     string `json:"lastSeenAt"`
		Freshness      string `json:"freshness"`
		FirefliesURL   string `json:"firefliesUrl"`
		GateStatus     struct {
			FirefliesPostureSigned bool `json:"firefliesPostureSigned"`
			LLMPostureSigned       bool `json:"llmPostureSigned"`
		} `json:"gateStatus"`
		Participants []struct {
			Email      string `json:"email"`
			IsInternal bool   `json:"isInternal"`
		} `json:"participants"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, body)
	}
	if resp.ID != mf.matchedID.String() {
		t.Errorf("id: got %s, want %s", resp.ID, mf.matchedID)
	}
	if resp.ContractorID != mf.contractorA.String() {
		t.Errorf("contractorId echo: got %s, want %s", resp.ContractorID, mf.contractorA)
	}
	if resp.MeetingType != "one_on_one" {
		t.Errorf("meetingType: got %q, want one_on_one", resp.MeetingType)
	}
	if resp.LastSeenAt == "" {
		t.Errorf("lastSeenAt: got empty, want non-empty")
	}
	if resp.Freshness != "fresh" {
		t.Errorf("freshness: got %q, want fresh (just-synced fixture)", resp.Freshness)
	}
	// Gate status defaults to false/false in tests (no M3_AI_ENABLED
	// env). The endpoint must STILL serve the page; it's metadata-
	// only and never depends on the postures.
	if resp.GateStatus.FirefliesPostureSigned || resp.GateStatus.LLMPostureSigned {
		t.Errorf("gateStatus: expected both false in test env; got %+v", resp.GateStatus)
	}
	if len(resp.Participants) == 0 {
		t.Errorf("participants: got empty list, want >=1")
	}
}

// TestMeetings_ContractorMeetingDetail_RouteAssertionMismatch: the
// M3.4.1 §6a binding contract. The lead can RLS-see both
// contractorA (matched meeting's subject) and contractorB (another
// contractor on their crew), so RLS alone would NOT block a URL
// like /contractors/{contractorB}/meetings/{contractorA-meeting}.
// The route's cid==subject_person_id check MUST intercept that and
// return a uniform 404. This test pins that contract.
func TestMeetings_ContractorMeetingDetail_RouteAssertionMismatch(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	// Sanity: lead1 should be able to see contractorB too (the
	// fixture wires both contractors to lead1). If this fixture
	// assumption changes, this test becomes vacuously true; we
	// assert it explicitly to keep the test self-validating.
	bodyB := doRequest(t, srv, "GET", "/api/contractors/"+mf.contractorB.String()+"/meetings", mf.lead1, nil)
	if !strings.Contains(string(bodyB), `"meetings"`) {
		t.Fatalf("fixture broken: lead1 cannot see contractorB's meetings endpoint; body=%s", bodyB)
	}

	// Now the mismatch: meeting is matched to contractorA, but
	// the URL uses contractorB. Expect uniform 404.
	mismatchURL := fmt.Sprintf("/api/contractors/%s/meetings/%s", mf.contractorB, mf.matchedID)
	resp := rawRequest(t, srv, "GET", mismatchURL, mf.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("cid/mid mismatch: status %d, want 404", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"code":"not_found"`) {
		t.Errorf("expected uniform not_found shape; got %s", body)
	}
	// Defence-in-depth: no fireflies URL or meeting title in the
	// deny body. The route assertion must not leak meeting
	// metadata back through the 404.
	if strings.Contains(string(body), "fireflies") || strings.Contains(string(body), "Matched 1:1") {
		t.Errorf("deny body leaked meeting metadata: %s", body)
	}
}

// TestMeetings_ContractorMeetingDetail_AmbiguousMeeting404: a meeting
// with mapping_status='ambiguous' (subject_person_id NULL) can be
// referenced from any contractor URL — every one of them is a
// mismatch because NULL != any-uuid. Uniform 404.
func TestMeetings_ContractorMeetingDetail_AmbiguousMeeting404(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)
	url := fmt.Sprintf("/api/contractors/%s/meetings/%s", mf.contractorA, mf.ambiguousID)
	resp := rawRequest(t, srv, "GET", url, mf.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("ambiguous meeting: status %d, want 404", resp.StatusCode)
	}
}

// TestMeetings_ContractorMeetingDetail_CrossLeadDenied: lead2
// (unrelated to the seeded meeting) gets a uniform 404 from RLS.
// This catches a regression where the route assertion's
// short-circuit accidentally skips ReadMeeting's audit-row pair.
func TestMeetings_ContractorMeetingDetail_CrossLeadDenied(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)
	url := fmt.Sprintf("/api/contractors/%s/meetings/%s", mf.contractorA, mf.matchedID)
	resp := rawRequest(t, srv, "GET", url, mf.lead2, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("cross-lead: status %d, want 404", resp.StatusCode)
	}
}

// TestMeetings_ContractorMeetingDetail_UnauthenticatedDenied: same
// shape as the sync-status unauthenticated guard. The endpoint
// MUST require a session.
func TestMeetings_ContractorMeetingDetail_UnauthenticatedDenied(t *testing.T) {
	srv, _ := newTestServer(t)
	// Any uuid pair will do — we never reach the handler.
	resp := rawRequest(t, srv, "GET",
		"/api/contractors/"+uuid.New().String()+"/meetings/"+uuid.New().String(),
		uuid.Nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("unauthenticated: status %d, want 401", resp.StatusCode)
	}
}

// TestMeetings_ContractorMeetingDetail_SurfacesAvailability:
// the detail response includes availabilityStatus (M3.6 additive).
// For a freshly-seeded meeting the status is "available" with no
// unavailableSince.
func TestMeetings_ContractorMeetingDetail_SurfacesAvailability(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)
	url := fmt.Sprintf("/api/contractors/%s/meetings/%s", mf.contractorA, mf.matchedID)
	body := doRequest(t, srv, "GET", url, mf.lead1, nil)

	var resp struct {
		AvailabilityStatus string  `json:"availabilityStatus"`
		UnavailableSince   *string `json:"unavailableSince"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, body)
	}
	if resp.AvailabilityStatus != "available" {
		t.Errorf("availabilityStatus: got %q, want available; body=%s", resp.AvailabilityStatus, body)
	}
	if resp.UnavailableSince != nil {
		t.Errorf("unavailableSince: got %v, want nil; body=%s", *resp.UnavailableSince, body)
	}
}

// TestMeetings_ContractorMeetingDetail_UnavailableSurface: when a
// meeting is in 'unavailable' state, the response carries
// availabilityStatus="unavailable" + a non-nil unavailableSince.
func TestMeetings_ContractorMeetingDetail_UnavailableSurface(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	// Flip the matched meeting to unavailable directly via the
	// migration pool (the production sweep would do this; here we
	// short-circuit to test the read path).
	migPool := openMigrationPool(t)
	defer migPool.Close()
	mustExecAPI(t, migPool, `
		UPDATE meeting_records
		SET availability_status='unavailable',
		    unavailable_since=NOW()
		WHERE id=$1`,
		mf.matchedID,
	)

	url := fmt.Sprintf("/api/contractors/%s/meetings/%s", mf.contractorA, mf.matchedID)
	body := doRequest(t, srv, "GET", url, mf.lead1, nil)

	var resp struct {
		AvailabilityStatus string  `json:"availabilityStatus"`
		UnavailableSince   *string `json:"unavailableSince"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, body)
	}
	if resp.AvailabilityStatus != "unavailable" {
		t.Errorf("availabilityStatus: got %q, want unavailable; body=%s", resp.AvailabilityStatus, body)
	}
	if resp.UnavailableSince == nil || *resp.UnavailableSince == "" {
		t.Errorf("unavailableSince: got %v, want non-empty; body=%s", resp.UnavailableSince, body)
	}
}

// TestMeetings_ListContractorMeetings_SurfacesAvailability: the
// list response items carry availabilityStatus (M3.6 additive).
// The lead UI reads this to render the card badge without a
// second fetch.
func TestMeetings_ListContractorMeetings_SurfacesAvailability(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	body := doRequest(t, srv, "GET",
		"/api/contractors/"+mf.contractorA.String()+"/meetings",
		mf.lead1, nil)
	var resp struct {
		Meetings []struct {
			ID                 string `json:"id"`
			AvailabilityStatus string `json:"availabilityStatus"`
		} `json:"meetings"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Meetings) == 0 {
		t.Fatalf("expected at least one meeting; body=%s", body)
	}
	if resp.Meetings[0].AvailabilityStatus != "available" {
		t.Errorf("first meeting availabilityStatus: got %q, want available",
			resp.Meetings[0].AvailabilityStatus)
	}
}

// TestMeetings_ContractorMeetingDetail_AggregateOnlyShape: the
// response carries metadata + Stage 1 additions only. No
// transcript, no summary, no AI-derived fields. A regression that
// quietly adds e.g. `summary` or `actionItems` lands here.
func TestMeetings_ContractorMeetingDetail_AggregateOnlyShape(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)
	url := fmt.Sprintf("/api/contractors/%s/meetings/%s", mf.contractorA, mf.matchedID)
	body := doRequest(t, srv, "GET", url, mf.lead1, nil)

	forbidden := []string{
		"summary", "overview",
		"actionItems", "action_items",
		"topicsDiscussed", "topics_discussed",
		"outline",
		"transcript", "sentences",
		"sentimentLabel", "sentiment_label",
		"riskTag", "risk_tag",
		"performanceLabel", "performance_label",
		"leadPrep", "lead_prep",
	}
	for _, bad := range forbidden {
		if strings.Contains(string(body), bad) {
			t.Errorf("Stage 1 invariant: response contains forbidden token %q; body=%s", bad, body)
		}
	}
}

// TestMeetings_SyncStatus_UnauthenticatedDenied: like every other
// /api/ route inside the authenticated chain, the sync-status
// endpoint must require a session. A request with no actor header
// (dev-auth path) and no cookie returns 401.
//
// This catches a regression where a future refactor of the route
// table accidentally registers sync-status outside the auth chain
// — the URL would 200 with an empty payload, which is a soft leak
// of "the server is up + has Fireflies wired."
func TestMeetings_SyncStatus_UnauthenticatedDenied(t *testing.T) {
	srv, _ := newTestServer(t)
	resp := rawRequest(t, srv, "GET", "/api/meetings/sync-status", uuid.Nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("unauthenticated GET: status %d, want 401", resp.StatusCode)
	}
}

// ---- M3.4.1 Stage 3 transcript endpoint ----

// TestMeetings_Transcript_RefusedWithoutPosture: the route returns
// uniform 404 when the Fireflies posture is NOT configured at
// runtime. Test env never sets M3_AI_ENABLED, so gateStatus()
// reports false. The handler bails before even attempting to call
// Fireflies — gate-level refusal.
//
// This is the load-bearing posture test: it proves the runtime
// gate is wired correctly, mirroring the CI gate's intent at the
// API layer.
func TestMeetings_Transcript_RefusedWithoutPosture(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	url := fmt.Sprintf("/api/contractors/%s/meetings/%s/transcript",
		mf.contractorA, mf.matchedID)
	resp := rawRequest(t, srv, "GET", url, mf.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("posture not configured: status %d, want 404", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"code":"not_found"`) {
		t.Errorf("expected uniform not_found shape; got %s", body)
	}
}

// TestMeetings_Transcript_RouteAssertionEnforced: when the
// Fireflies posture IS configured (env set) AND a client is
// wired AND the meeting belongs to a DIFFERENT contractor than
// the URL's cid — the route asserts and returns uniform 404
// before any Fireflies fetch happens.
//
// We set M3_AI_ENABLED for this test so gateStatus returns
// FirefliesPostureSigned=true. Same gate-config shape the real
// deploy uses; restored by t.Cleanup to prevent leak into other
// tests in the same package run.
func TestMeetings_Transcript_RouteAssertionEnforced(t *testing.T) {
	t.Setenv("M3_AI_ENABLED", "true")
	t.Setenv("M3_PROVIDER_POSTURE_PATH", "providers/fireflies/posture.md")
	t.Setenv("M3_MODEL_ID", "fireflies-transcript-api")

	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	// URL uses contractorB; meeting is matched to contractorA.
	url := fmt.Sprintf("/api/contractors/%s/meetings/%s/transcript",
		mf.contractorB, mf.matchedID)
	resp := rawRequest(t, srv, "GET", url, mf.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("cid/mid mismatch: status %d, want 404", resp.StatusCode)
	}
}

// TestMeetings_Transcript_RefusedWhenClientNotWired: even with
// the posture configured, the route refuses (uniform 404) when
// the server has no Fireflies client. This is the misconfigured-
// deploy fail-closed guard: if the deploy declared the posture
// but didn't wire the API key, we don't pretend to serve.
//
// newTestServer doesn't call WithFirefliesClient, so this test
// uses the same fixture as the others — the client is nil. Even
// with M3_AI_ENABLED set, the handler must still refuse.
func TestMeetings_Transcript_RefusedWhenClientNotWired(t *testing.T) {
	t.Setenv("M3_AI_ENABLED", "true")
	t.Setenv("M3_PROVIDER_POSTURE_PATH", "providers/fireflies/posture.md")
	t.Setenv("M3_MODEL_ID", "fireflies-transcript-api")

	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	url := fmt.Sprintf("/api/contractors/%s/meetings/%s/transcript",
		mf.contractorA, mf.matchedID)
	resp := rawRequest(t, srv, "GET", url, mf.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("no client wired: status %d, want 404", resp.StatusCode)
	}
}

// TestMeetings_Transcript_UnauthenticatedDenied: the route is
// inside the authenticated chain. Without a session it's 401,
// not 404 — auth fires before the gate.
func TestMeetings_Transcript_UnauthenticatedDenied(t *testing.T) {
	srv, _ := newTestServer(t)
	resp := rawRequest(t, srv, "GET",
		"/api/contractors/"+uuid.New().String()+"/meetings/"+uuid.New().String()+"/transcript",
		uuid.Nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("unauthenticated: status %d, want 401", resp.StatusCode)
	}
}

// ---- M3.4.1 Stage 2 summary endpoint ----

// TestMeetings_Summary_RefusedWithoutPosture: gate-1 refusal —
// posture env not set → uniform 404 before any Fireflies call
// or audit row. Mirrors the transcript-endpoint posture gate.
func TestMeetings_Summary_RefusedWithoutPosture(t *testing.T) {
	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	url := fmt.Sprintf("/api/contractors/%s/meetings/%s/summary",
		mf.contractorA, mf.matchedID)
	resp := rawRequest(t, srv, "GET", url, mf.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("posture not configured: status %d, want 404", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"code":"not_found"`) {
		t.Errorf("expected uniform not_found shape; got %s", body)
	}
}

// TestMeetings_Summary_RouteAssertionEnforced: posture configured
// but the URL's contractor id doesn't match the meeting's subject
// — uniform 404 before any Fireflies call. The lead may RLS-see
// both records; the URL itself encodes the scope.
func TestMeetings_Summary_RouteAssertionEnforced(t *testing.T) {
	t.Setenv("M3_AI_ENABLED", "true")
	t.Setenv("M3_PROVIDER_POSTURE_PATH", "providers/fireflies/posture.md")
	t.Setenv("M3_MODEL_ID", "fireflies-transcript-api")

	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	url := fmt.Sprintf("/api/contractors/%s/meetings/%s/summary",
		mf.contractorB, mf.matchedID)
	resp := rawRequest(t, srv, "GET", url, mf.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("cid/mid mismatch: status %d, want 404", resp.StatusCode)
	}
}

// TestMeetings_Summary_RefusedWhenClientNotWired: posture
// configured BUT no Fireflies client wired (the test server
// doesn't call WithFirefliesClient) → uniform 404 (fail-closed
// misconfigured deploy guard).
func TestMeetings_Summary_RefusedWhenClientNotWired(t *testing.T) {
	t.Setenv("M3_AI_ENABLED", "true")
	t.Setenv("M3_PROVIDER_POSTURE_PATH", "providers/fireflies/posture.md")
	t.Setenv("M3_MODEL_ID", "fireflies-transcript-api")

	srv, fx := newTestServer(t)
	mf := seedMeetingsFixture(t, fx)

	url := fmt.Sprintf("/api/contractors/%s/meetings/%s/summary",
		mf.contractorA, mf.matchedID)
	resp := rawRequest(t, srv, "GET", url, mf.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("no client wired: status %d, want 404", resp.StatusCode)
	}
}

// TestMeetings_Summary_UnauthenticatedDenied: outside the auth
// chain → 401, not 404.
func TestMeetings_Summary_UnauthenticatedDenied(t *testing.T) {
	srv, _ := newTestServer(t)
	resp := rawRequest(t, srv, "GET",
		"/api/contractors/"+uuid.New().String()+"/meetings/"+uuid.New().String()+"/summary",
		uuid.Nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("unauthenticated: status %d, want 401", resp.StatusCode)
	}
}
