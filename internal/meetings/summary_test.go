package meetings_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/meetings"
)

// TestLoadSummary_HappyPath: assigned lead, available meeting,
// canned Fireflies summary. Returns the projection + bytes;
// writes one audit.transcript_fetches row with
// fetch_kind='summary' and outcome='delivered'.
func TestLoadSummary_HappyPath(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	title := "Summary happy path " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs),
		meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	var meetingID uuid.UUID
	var firefliesID string
	if err := h.Migration.QueryRow(ctx,
		`SELECT id, fireflies_meeting_id FROM meeting_records WHERE title = $1`,
		title,
	).Scan(&meetingID, &firefliesID); err != nil {
		t.Fatalf("load meeting id: %v", err)
	}

	client := &meetings.FakeClient{
		Summaries: map[string]meetings.FirefliesSummary{
			firefliesID: {
				Overview:        "A quick check-in on quarterly goals.",
				ShortSummary:    "Goal check-in.",
				ActionItems:     "• Follow up on pricing\n• Schedule next review",
				TopicsDiscussed: []string{"goals", "pricing", "next review"},
				Outline:         "1. Goals\n2. Pricing\n3. Action items",
			},
		},
	}

	reqID := uuid.New()
	result, err := meetings.LoadSummary(ctx, h.App, client, s.leadID, meetingID, reqID)
	if err != nil {
		t.Fatalf("LoadSummary: %v", err)
	}
	if result.Summary.Overview != "A quick check-in on quarterly goals." {
		t.Errorf("Overview: got %q", result.Summary.Overview)
	}
	if len(result.Summary.TopicsDiscussed) != 3 {
		t.Errorf("TopicsDiscussed: got %v", result.Summary.TopicsDiscussed)
	}
	if result.BytesFetched <= 0 {
		t.Errorf("BytesFetched: got %d, want >0", result.BytesFetched)
	}

	// Audit row with fetch_kind='summary' and outcome='delivered'.
	var outcome, kind string
	var auditBytes int
	if err := h.Migration.QueryRow(ctx, `
		SELECT fetch_outcome, fetch_kind, bytes_fetched
		FROM audit.transcript_fetches
		WHERE request_id = $1`, reqID,
	).Scan(&outcome, &kind, &auditBytes); err != nil {
		t.Fatalf("read audit row: %v", err)
	}
	if outcome != "delivered" {
		t.Errorf("audit outcome: got %q, want delivered", outcome)
	}
	if kind != "summary" {
		t.Errorf("audit fetch_kind: got %q, want summary", kind)
	}
	if auditBytes != result.BytesFetched {
		t.Errorf("audit bytes: got %d, want %d", auditBytes, result.BytesFetched)
	}

	// SEC-001: the content read now also lands the canonical
	// audit.ReadRecord pair under the same request_id.
	var authDecision string
	var subjectN *uuid.UUID
	if err := h.Migration.QueryRow(ctx, `
		SELECT decision, subject_person_id
		FROM audit.read_authorization_decisions
		WHERE request_id = $1`, reqID,
	).Scan(&authDecision, &subjectN); err != nil {
		t.Fatalf("read authorization row: %v", err)
	}
	if authDecision != "allow" {
		t.Errorf("authorization decision: got %q, want allow", authDecision)
	}
	if subjectN == nil {
		t.Errorf("allow authorization row should record the meeting subject; got NULL")
	}
	var deliveryOutcome string
	if err := h.Migration.QueryRow(ctx, `
		SELECT outcome FROM audit.read_delivery_results WHERE request_id = $1`, reqID,
	).Scan(&deliveryOutcome); err != nil {
		t.Fatalf("read delivery row: %v", err)
	}
	if deliveryOutcome != "delivered" {
		t.Errorf("delivery outcome: got %q, want delivered", deliveryOutcome)
	}
}

// TestLoadSummary_CrossLeadDenied: lead with no relationship to
// the meeting's subject gets ErrUniformNotFound. SEC-001: the deny is
// now audited via the canonical authorization row; no transcript_fetches
// row (the fetch phase never ran) and no delivery row.
func TestLoadSummary_CrossLeadDenied(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	title := "Summary cross-lead " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs),
		meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}
	var meetingID uuid.UUID
	if err := h.Migration.QueryRow(ctx,
		`SELECT id FROM meeting_records WHERE title = $1`, title,
	).Scan(&meetingID); err != nil {
		t.Fatalf("load meeting id: %v", err)
	}

	suffix := uuid.New().String()[:8]
	strangerID := insertPersonWithEmail(ctx, t, h.Migration, "lead",
		"Stranger Lead", "stranger-"+suffix+"@example.com")

	reqID := uuid.New()
	_, err := meetings.LoadSummary(ctx, h.App, &meetings.FakeClient{},
		strangerID, meetingID, reqID)
	if !errors.Is(err, meetings.ErrUniformNotFound) {
		t.Fatalf("expected ErrUniformNotFound; got %v", err)
	}

	// The deny is audited via the canonical authorization row.
	var denyDecision string
	if err := h.Migration.QueryRow(ctx, `
		SELECT decision FROM audit.read_authorization_decisions WHERE request_id = $1`,
		reqID,
	).Scan(&denyDecision); err != nil {
		t.Fatalf("expected an authorization row for the deny; got: %v", err)
	}
	if denyDecision != "deny_no_grant" {
		t.Errorf("deny decision: got %q, want deny_no_grant", denyDecision)
	}

	// No supplementary transcript_fetches row (the fetch phase never ran).
	var fetchCount int
	if err := h.Migration.QueryRow(ctx,
		`SELECT COUNT(*) FROM audit.transcript_fetches WHERE request_id = $1`,
		reqID,
	).Scan(&fetchCount); err != nil {
		t.Fatalf("count transcript_fetches rows: %v", err)
	}
	if fetchCount != 0 {
		t.Errorf("expected 0 transcript_fetches rows for a deny; got %d", fetchCount)
	}

	// And no delivery row (deny -> no fetch -> no delivery).
	var deliveryCount int
	if err := h.Migration.QueryRow(ctx,
		`SELECT COUNT(*) FROM audit.read_delivery_results WHERE request_id = $1`,
		reqID,
	).Scan(&deliveryCount); err != nil {
		t.Fatalf("count delivery rows: %v", err)
	}
	if deliveryCount != 0 {
		t.Errorf("expected 0 delivery rows for a deny; got %d", deliveryCount)
	}
}

// TestLoadSummary_UnavailableMeetingRefused: M3.6 tombstone is
// visible to the lead (metadata page renders) but the summary
// fetch refuses — Fireflies no longer has the meeting. SEC-001:
// the read is authorized but the content is gone, so the canonical
// audit pair is allow + failed; no transcript_fetches row.
func TestLoadSummary_UnavailableMeetingRefused(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	title := "Summary unavailable " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs),
		meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}
	var meetingID uuid.UUID
	if err := h.Migration.QueryRow(ctx,
		`SELECT id FROM meeting_records WHERE title = $1`, title,
	).Scan(&meetingID); err != nil {
		t.Fatalf("load meeting id: %v", err)
	}
	mustExec(ctx, t, h.Migration, `
		UPDATE meeting_records
		SET availability_status='unavailable', unavailable_since=NOW()
		WHERE id=$1`, meetingID)

	reqID := uuid.New()
	_, err := meetings.LoadSummary(ctx, h.App, &meetings.FakeClient{},
		s.leadID, meetingID, reqID)
	if !errors.Is(err, meetings.ErrUniformNotFound) {
		t.Fatalf("expected ErrUniformNotFound for unavailable; got %v", err)
	}
	// No transcript_fetches row (we never reached Fireflies)...
	var fetchCount int
	if err := h.Migration.QueryRow(ctx,
		`SELECT COUNT(*) FROM audit.transcript_fetches WHERE request_id = $1`,
		reqID,
	).Scan(&fetchCount); err != nil {
		t.Fatalf("count transcript_fetches rows: %v", err)
	}
	if fetchCount != 0 {
		t.Errorf("unavailable refusal should not write a transcript_fetches row; got %d", fetchCount)
	}
	// ...but the canonical pair IS written: allow authorization + failed delivery.
	var authDecision, deliveryOutcome string
	if err := h.Migration.QueryRow(ctx,
		`SELECT decision FROM audit.read_authorization_decisions WHERE request_id = $1`, reqID,
	).Scan(&authDecision); err != nil {
		t.Fatalf("read authorization row: %v", err)
	}
	if authDecision != "allow" {
		t.Errorf("unavailable authorization decision: got %q, want allow", authDecision)
	}
	if err := h.Migration.QueryRow(ctx,
		`SELECT outcome FROM audit.read_delivery_results WHERE request_id = $1`, reqID,
	).Scan(&deliveryOutcome); err != nil {
		t.Fatalf("read delivery row: %v", err)
	}
	if deliveryOutcome != "failed" {
		t.Errorf("unavailable delivery outcome: got %q, want failed", deliveryOutcome)
	}
}

// TestLoadSummary_FetchFailedWritesAuditRow: a Fireflies-side
// failure DOES write an audit row with outcome='failed' and
// fetch_kind='summary'. Mirrors the transcript path.
func TestLoadSummary_FetchFailedWritesAuditRow(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	title := "Summary fetch-fail " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs),
		meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}
	var meetingID uuid.UUID
	var firefliesID string
	if err := h.Migration.QueryRow(ctx,
		`SELECT id, fireflies_meeting_id FROM meeting_records WHERE title = $1`,
		title,
	).Scan(&meetingID, &firefliesID); err != nil {
		t.Fatalf("load meeting id: %v", err)
	}

	client := &meetings.FakeClient{
		SummariesErr: map[string]error{firefliesID: errors.New("simulated fireflies 500")},
	}
	reqID := uuid.New()
	_, err := meetings.LoadSummary(ctx, h.App, client, s.leadID, meetingID, reqID)
	if err == nil {
		t.Fatalf("expected fetch error; got nil")
	}

	var outcome, kind string
	if err := h.Migration.QueryRow(ctx, `
		SELECT fetch_outcome, fetch_kind
		FROM audit.transcript_fetches
		WHERE request_id = $1`, reqID,
	).Scan(&outcome, &kind); err != nil {
		t.Fatalf("read audit row: %v", err)
	}
	if outcome != "failed" {
		t.Errorf("outcome: got %q, want failed", outcome)
	}
	if kind != "summary" {
		t.Errorf("fetch_kind: got %q, want summary", kind)
	}
}

// TestLoadSummary_NoBodyInAudit: the audit row records bytes +
// outcome + kind + meeting + actor — NEVER the summary text.
func TestLoadSummary_NoBodyInAudit(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	const secretText = "SECRET_SUMMARY_TEXT_SHOULD_NEVER_LEAK"
	title := "Summary no-leak " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs),
		meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}
	var meetingID uuid.UUID
	var firefliesID string
	if err := h.Migration.QueryRow(ctx,
		`SELECT id, fireflies_meeting_id FROM meeting_records WHERE title = $1`,
		title,
	).Scan(&meetingID, &firefliesID); err != nil {
		t.Fatalf("load meeting id: %v", err)
	}

	client := &meetings.FakeClient{
		Summaries: map[string]meetings.FirefliesSummary{
			firefliesID: {
				Overview:    secretText,
				ActionItems: secretText,
			},
		},
	}
	reqID := uuid.New()
	if _, err := meetings.LoadSummary(ctx, h.App, client, s.leadID, meetingID, reqID); err != nil {
		t.Fatalf("LoadSummary: %v", err)
	}

	// Pull every text column. None should contain the secret.
	var ffID, outcome, kind string
	if err := h.Migration.QueryRow(ctx, `
		SELECT fireflies_meeting_id, fetch_outcome, fetch_kind
		FROM audit.transcript_fetches
		WHERE request_id = $1`, reqID,
	).Scan(&ffID, &outcome, &kind); err != nil {
		t.Fatalf("read audit row: %v", err)
	}
	for _, col := range []string{ffID, outcome, kind} {
		if col == secretText {
			t.Errorf("audit column leaked summary text: %q", col)
		}
	}
}

// TestLoadSummary_NotPersistedInMeetingRecords: belt-and-braces.
// After a happy-path fetch, scan meeting_records for any
// stored summary text. The schema has no such column, but this
// test ensures a future migration adding one (and accidentally
// having LoadSummary write to it) would fail.
func TestLoadSummary_NotPersistedInMeetingRecords(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	const sentinel = "PERSISTENCE_CANARY_DO_NOT_STORE"
	title := "Summary persistence " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs),
		meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}
	var meetingID uuid.UUID
	var firefliesID string
	if err := h.Migration.QueryRow(ctx,
		`SELECT id, fireflies_meeting_id FROM meeting_records WHERE title = $1`,
		title,
	).Scan(&meetingID, &firefliesID); err != nil {
		t.Fatalf("load meeting id: %v", err)
	}

	client := &meetings.FakeClient{
		Summaries: map[string]meetings.FirefliesSummary{
			firefliesID: {Overview: sentinel},
		},
	}
	if _, err := meetings.LoadSummary(ctx, h.App, client, s.leadID, meetingID, uuid.New()); err != nil {
		t.Fatalf("LoadSummary: %v", err)
	}

	// Pull every text column of meeting_records for this row.
	// None should contain the sentinel.
	var ffMeetingID, mTitle, organizerEmail, organizerName, ffURL, meetingLink string
	if err := h.Migration.QueryRow(ctx, `
		SELECT fireflies_meeting_id, title,
		       COALESCE(organizer_email, ''), COALESCE(organizer_name, ''),
		       fireflies_url, COALESCE(meeting_link, '')
		FROM meeting_records WHERE id = $1`, meetingID,
	).Scan(&ffMeetingID, &mTitle, &organizerEmail, &organizerName, &ffURL, &meetingLink); err != nil {
		t.Fatalf("scan meeting_records: %v", err)
	}
	for _, col := range []string{ffMeetingID, mTitle, organizerEmail, organizerName, ffURL, meetingLink} {
		if col == sentinel || (col != "" && containsSubstring(col, sentinel)) {
			t.Errorf("meeting_records column leaked summary text: %q", col)
		}
	}
}

// containsSubstring is a small helper that avoids pulling in
// strings.Contains here (no other use in this file would
// justify the import — and the test reads cleaner this way).
func containsSubstring(haystack, needle string) bool {
	if len(needle) == 0 {
		return true
	}
	if len(needle) > len(haystack) {
		return false
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
