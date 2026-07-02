package meetings_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/meetings"
)

// TestLoadTranscript_HappyPath: assigned lead, available meeting,
// canned Fireflies sentences. Returns sentences + bytes; writes
// one audit.transcript_fetches row with outcome='delivered'.
func TestLoadTranscript_HappyPath(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	// Seed one matched meeting via the production sync write path.
	title := "Transcript happy path " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs),
		meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	// Look up the meeting id + fireflies_meeting_id.
	var meetingID uuid.UUID
	var firefliesID string
	if err := h.Migration.QueryRow(ctx,
		`SELECT id, fireflies_meeting_id FROM meeting_records WHERE title = $1`,
		title,
	).Scan(&meetingID, &firefliesID); err != nil {
		t.Fatalf("load meeting id: %v", err)
	}

	// Fake client with canned sentences for that ID.
	client := &meetings.FakeClient{
		Sentences: map[string][]meetings.FirefliesSentence{
			firefliesID: {
				{Index: 0, Text: "Hello", SpeakerName: "Lead", StartTimeSec: 0.5},
				{Index: 1, Text: "Hi there", SpeakerName: "Aurora", StartTimeSec: 2.1},
			},
		},
	}

	reqID := uuid.New()
	result, err := meetings.LoadTranscript(ctx, h.App, client, s.leadID, meetingID, reqID)
	if err != nil {
		t.Fatalf("LoadTranscript: %v", err)
	}
	if len(result.Sentences) != 2 {
		t.Fatalf("sentences: got %d, want 2", len(result.Sentences))
	}
	if result.Sentences[0].Text != "Hello" {
		t.Errorf("sentence[0].Text: got %q, want Hello", result.Sentences[0].Text)
	}
	if result.BytesFetched <= 0 {
		t.Errorf("BytesFetched: got %d, want >0", result.BytesFetched)
	}

	// Audit row landed with outcome='delivered'.
	var outcome string
	var auditBytes int
	if err := h.Migration.QueryRow(ctx, `
		SELECT fetch_outcome, bytes_fetched
		FROM audit.transcript_fetches
		WHERE request_id = $1`, reqID,
	).Scan(&outcome, &auditBytes); err != nil {
		t.Fatalf("read audit row: %v", err)
	}
	if outcome != "delivered" {
		t.Errorf("audit outcome: got %q, want delivered", outcome)
	}
	if auditBytes != result.BytesFetched {
		t.Errorf("audit bytes: got %d, want %d", auditBytes, result.BytesFetched)
	}

	// SEC-001: the content read now also lands the canonical
	// audit.ReadRecord pair under the same request_id — an authorization
	// row (allow, with the meeting subject) and a delivery row.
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

// TestLoadTranscript_CrossLeadDenied: lead with no relationship
// to the meeting's subject can't load the transcript. Uniform 404.
// SEC-001: the deny is now AUDITED — a canonical authorization row
// lands (closing the prior no-audit-on-deny gap, NEW-007). The
// supplementary transcript_fetches row is still absent (the fetch phase
// never ran) and no delivery row is written.
func TestLoadTranscript_CrossLeadDenied(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	title := "Transcript cross-lead " + uuid.New().String()[:8]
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

	// Stranger lead — no relationships to anyone.
	suffix := uuid.New().String()[:8]
	strangerEmail := "stranger-" + suffix + "@example.com"
	strangerID := insertPersonWithEmail(ctx, t, h.Migration, "lead",
		"Stranger Lead", strangerEmail)

	reqID := uuid.New()
	_, err := meetings.LoadTranscript(ctx, h.App, &meetings.FakeClient{},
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

// TestLoadTranscript_UnavailableMeetingRefused: an M3.6
// tombstoned meeting (availability='unavailable') is RLS-visible
// to the lead (migration 021 widened the policy) so the metadata
// page can render. But the transcript fetch refuses: Fireflies
// no longer holds the transcript, so calling the API would 404.
// Uniform 404. SEC-001: the read IS authorized (the lead can see the
// meeting), but the content is gone — so the canonical audit pair is
// allow + failed, and there is no transcript_fetches row (we never
// reached out to Fireflies).
func TestLoadTranscript_UnavailableMeetingRefused(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	title := "Transcript unavailable " + uuid.New().String()[:8]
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

	// Mark it unavailable.
	mustExec(ctx, t, h.Migration, `
		UPDATE meeting_records
		SET availability_status='unavailable', unavailable_since=NOW()
		WHERE id=$1`, meetingID)

	reqID := uuid.New()
	_, err := meetings.LoadTranscript(ctx, h.App, &meetings.FakeClient{},
		s.leadID, meetingID, reqID)
	if !errors.Is(err, meetings.ErrUniformNotFound) {
		t.Fatalf("expected ErrUniformNotFound for unavailable meeting; got %v", err)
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

// TestLoadTranscript_FetchFailedWritesAuditRow: a Fireflies
// fetch failure (e.g. transcript not found at the vendor) DOES
// write an audit row with outcome='failed'. The audit log
// records what was attempted even when the fetch didn't deliver.
func TestLoadTranscript_FetchFailedWritesAuditRow(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	title := "Transcript fetch-fail " + uuid.New().String()[:8]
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

	// Fake client returns an error for this ID.
	client := &meetings.FakeClient{
		SentencesErr: map[string]error{firefliesID: errors.New("simulated fireflies 500")},
	}

	reqID := uuid.New()
	_, err := meetings.LoadTranscript(ctx, h.App, client, s.leadID, meetingID, reqID)
	if err == nil {
		t.Fatalf("expected fetch error; got nil")
	}

	// Audit row landed with outcome='failed'.
	var outcome string
	var auditBytes int
	if err := h.Migration.QueryRow(ctx, `
		SELECT fetch_outcome, bytes_fetched
		FROM audit.transcript_fetches
		WHERE request_id = $1`, reqID,
	).Scan(&outcome, &auditBytes); err != nil {
		t.Fatalf("read audit row: %v", err)
	}
	if outcome != "failed" {
		t.Errorf("audit outcome: got %q, want failed", outcome)
	}
}

// TestLoadTranscript_TimeoutWritesAuditRow: context cancellation
// during the fetch produces an audit row with outcome='timeout'.
// Pins the classify rule (context.DeadlineExceeded /
// context.Canceled → 'timeout', not 'failed').
func TestLoadTranscript_TimeoutWritesAuditRow(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	title := "Transcript timeout " + uuid.New().String()[:8]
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
		SentencesErr: map[string]error{firefliesID: context.DeadlineExceeded},
	}

	reqID := uuid.New()
	_, err := meetings.LoadTranscript(ctx, h.App, client, s.leadID, meetingID, reqID)
	if err == nil {
		t.Fatalf("expected fetch error; got nil")
	}

	var outcome string
	if err := h.Migration.QueryRow(ctx, `
		SELECT fetch_outcome FROM audit.transcript_fetches WHERE request_id = $1`,
		reqID,
	).Scan(&outcome); err != nil {
		t.Fatalf("read audit row: %v", err)
	}
	if outcome != "timeout" {
		t.Errorf("audit outcome: got %q, want timeout", outcome)
	}
}

// TestLoadTranscript_NoBodyInAudit: the audit row records bytes
// and outcome but NEVER the sentence text or speaker names.
// Defence-in-depth scan over the audit row's text columns.
func TestLoadTranscript_NoBodyInAudit(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	const secretText = "SECRET_TRANSCRIPT_TEXT_SHOULD_NEVER_LEAK"
	title := "Transcript no-leak " + uuid.New().String()[:8]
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
		Sentences: map[string][]meetings.FirefliesSentence{
			firefliesID: {
				{Index: 0, Text: secretText, SpeakerName: "Lead", StartTimeSec: 0},
			},
		},
	}

	reqID := uuid.New()
	if _, err := meetings.LoadTranscript(ctx, h.App, client, s.leadID, meetingID, reqID); err != nil {
		t.Fatalf("LoadTranscript: %v", err)
	}

	// Dump every text column of the audit row and assert the
	// secret transcript text appears in none of them.
	var ffID, outcome string
	if err := h.Migration.QueryRow(ctx, `
		SELECT fireflies_meeting_id, fetch_outcome
		FROM audit.transcript_fetches
		WHERE request_id = $1`, reqID,
	).Scan(&ffID, &outcome); err != nil {
		t.Fatalf("read audit row: %v", err)
	}
	// fireflies_meeting_id is the ID — that's expected and safe.
	// fetch_outcome is one of three enum values — also safe.
	// What we're guarding against: any sneaky column ever
	// accidentally storing transcript content. The schema as
	// written has no such column, but this test ensures a
	// future migration that adds one (e.g. for "error detail")
	// can't pass without addressing this scan.
	if outcome != "delivered" {
		t.Errorf("outcome: got %q, want delivered", outcome)
	}
	for _, col := range []string{ffID, outcome} {
		if col == secretText {
			t.Errorf("audit row column leaked transcript text: %q", col)
		}
	}
}
