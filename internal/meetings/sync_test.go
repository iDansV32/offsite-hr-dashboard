package meetings_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/meetings"
	"offsite.com/hr-dashboard/internal/testharness"
)

// syncScenario seeds a lead + two contractors with verified emails so
// the meeting → contractor mapping has something to match. Emails are
// deterministic per-test (uuid-suffixed) to avoid the lower(email)
// unique index colliding across runs.
type syncScenario struct {
	leadID         uuid.UUID
	leadEmail      string
	contractorAID  uuid.UUID
	contractorAEm  string
	contractorBID  uuid.UUID
	contractorBEm  string
	externalEmail  string
}

func seedSyncScenario(ctx context.Context, t *testing.T, pool *pgxpool.Pool) *syncScenario {
	t.Helper()
	// M3.6: the mark-unavailable sweep is a GLOBAL counter — the
	// service principal sees every meeting_records row under
	// fireflies_ingest, regardless of lead/contractor. If prior
	// tests in this package leave rows behind, those rows count
	// as "candidates" in subsequent sync runs and trip the M3.6
	// sanity gate. Truncating meeting_records (CASCADE drops
	// the dependent meeting_participants rows) at the start of
	// each scenario is the package-wide test isolation contract.
	// People + relationships state is left alone; only the
	// meeting tables get reset.
	mustExec(ctx, t, pool, `TRUNCATE meeting_records CASCADE`)
	suffix := uuid.New().String()[:8]
	s := &syncScenario{
		leadEmail:     fmt.Sprintf("lead-%s@example.com", suffix),
		contractorAEm: fmt.Sprintf("contractor-a-%s@example.com", suffix),
		contractorBEm: fmt.Sprintf("contractor-b-%s@example.com", suffix),
		externalEmail: fmt.Sprintf("outside-%s@partner.com", suffix),
	}
	s.leadID = insertPersonWithEmail(ctx, t, pool, "lead", "Lead", s.leadEmail)
	s.contractorAID = insertPersonWithEmail(ctx, t, pool, "contractor", "Aurora", s.contractorAEm)
	s.contractorBID = insertPersonWithEmail(ctx, t, pool, "contractor", "Tomas", s.contractorBEm)
	mustExec(ctx, t, pool,
		`INSERT INTO relationships (contractor_id, lead_id) VALUES ($1, $2)`,
		s.contractorAID, s.leadID)
	mustExec(ctx, t, pool,
		`INSERT INTO relationships (contractor_id, lead_id) VALUES ($1, $2)`,
		s.contractorBID, s.leadID)
	return s
}

func insertPersonWithEmail(ctx context.Context, t *testing.T, pool *pgxpool.Pool, role, name, email string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(ctx, `
		INSERT INTO people (role, display_name, identity_source, email)
		VALUES ($1, $2, 'magic_link', $3) RETURNING id`,
		role, name, email,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert person %s: %v", name, err)
	}
	return id
}

func mustExec(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

func assertCount(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sql string, want int, args ...any) {
	t.Helper()
	var got int
	if err := pool.QueryRow(ctx, sql, args...).Scan(&got); err != nil {
		t.Fatalf("count query %q: %v", sql, err)
	}
	if got != want {
		t.Errorf("count: got %d, want %d (query: %s)", got, want, sql)
	}
}

func silentLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestSync_InsertsMatchedMeeting: a 1:1 between the lead and contractor A
// lands as a matched meeting with the right subject and meeting type.
func TestSync_InsertsMatchedMeeting(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSyncScenario(ctx, t, h.Migration)

	title := "1:1 with Aurora " + uuid.New().String()[:8]
	client := &meetings.FakeClient{
		Pages: [][]meetings.FirefliesTranscript{
			{
				{
					ID:             "tx-" + uuid.New().String(),
					Title:          title,
					DateString:     "2026-05-01T15:30:00Z",
					Duration:       45,
					OrganizerEmail: s.leadEmail,
					TranscriptURL:  "https://app.fireflies.ai/view/abc",
					MeetingLink:    "https://zoom.us/j/12345",
					Attendees: []meetings.FirefliesAttendee{
						{Email: s.leadEmail, DisplayName: "Lead"},
						{Email: s.contractorAEm, DisplayName: "Aurora"},
					},
				},
			},
			{}, // termination
		},
	}

	summary, err := meetings.Sync(ctx, h.App, client, meetings.SyncOptions{
		PageSize: 50,
		Logger:   silentLogger(),
	})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if summary.MeetingsInserted != 1 {
		t.Errorf("inserted: got %d, want 1", summary.MeetingsInserted)
	}
	if summary.MeetingsUpdated != 0 {
		t.Errorf("updated: got %d, want 0", summary.MeetingsUpdated)
	}

	// Verify the row landed with the right shape.
	var (
		gotSubject     uuid.UUID
		gotMappingSt   string
		gotMeetingType string
		gotDuration    int
		gotFFURL       string
	)
	err = h.Migration.QueryRow(ctx, `
		SELECT subject_person_id, mapping_status::text, meeting_type::text,
		       duration_minutes, fireflies_url
		FROM meeting_records
		WHERE fireflies_meeting_id = $1`, client.Calls[0]).Scan() // placeholder, refined below
	_ = err                                                       // unused linter shim; replaced below

	// Look up by fireflies_meeting_id from the page we sent.
	firefliesID := "" // will be the ID we sent
	// The FakeClient doesn't expose pages after pop; we use the params
	// it recorded. The ID we sent is the only meeting that got
	// inserted. Re-derive via the DB.
	if err := h.Migration.QueryRow(ctx, `
		SELECT fireflies_meeting_id, subject_person_id, mapping_status::text,
		       meeting_type::text, duration_minutes, fireflies_url
		FROM meeting_records
		WHERE title = $1`, title).Scan(
		&firefliesID, &gotSubject, &gotMappingSt, &gotMeetingType, &gotDuration, &gotFFURL,
	); err != nil {
		t.Fatalf("load inserted meeting: %v", err)
	}
	if gotSubject != s.contractorAID {
		t.Errorf("subject: got %s, want contractor A %s", gotSubject, s.contractorAID)
	}
	if gotMappingSt != "matched" {
		t.Errorf("mapping_status: got %q, want matched", gotMappingSt)
	}
	if gotMeetingType != "one_on_one" {
		t.Errorf("meeting_type: got %q, want one_on_one", gotMeetingType)
	}
	if gotDuration != 45 {
		t.Errorf("duration: got %d, want 45", gotDuration)
	}
	if gotFFURL != "https://app.fireflies.ai/view/abc" {
		t.Errorf("fireflies_url: got %q", gotFFURL)
	}

	// Two participant rows, both internal.
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM meeting_participants p
		 JOIN meeting_records m ON m.id = p.meeting_record_id
		 WHERE m.title = $1`, 2, title)
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM meeting_participants p
		JOIN meeting_records m ON m.id = p.meeting_record_id
		WHERE m.title = $1 AND p.is_internal = true`, 2, title)
}

// TestSync_AmbiguousAndUnmatched: a meeting with two of our contractors
// is ambiguous; a meeting with no matching contractors is unmatched. Both
// land with NULL subject_person_id and are flagged in the summary.
func TestSync_AmbiguousAndUnmatched(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSyncScenario(ctx, t, h.Migration)

	titleAmbig := "Ambiguous meeting " + uuid.New().String()[:8]
	titleUnmatched := "Unmatched meeting " + uuid.New().String()[:8]

	client := &meetings.FakeClient{
		Pages: [][]meetings.FirefliesTranscript{
			{
				{
					ID:             "tx-" + uuid.New().String(),
					Title:          titleAmbig,
					DateString:     "2026-05-02T10:00:00Z",
					Duration:       30,
					OrganizerEmail: s.leadEmail,
					TranscriptURL:  "https://app.fireflies.ai/view/ambig",
					Attendees: []meetings.FirefliesAttendee{
						{Email: s.leadEmail},
						{Email: s.contractorAEm},
						{Email: s.contractorBEm},
					},
				},
				{
					ID:             "tx-" + uuid.New().String(),
					Title:          titleUnmatched,
					DateString:     "2026-05-02T11:00:00Z",
					Duration:       30,
					OrganizerEmail: "outsider@partner.com",
					TranscriptURL:  "https://app.fireflies.ai/view/unmatched",
					Attendees: []meetings.FirefliesAttendee{
						{Email: "outsider@partner.com"},
						{Email: "another@partner.com"},
					},
				},
			},
			{},
		},
	}

	summary, err := meetings.Sync(ctx, h.App, client, meetings.SyncOptions{Logger: silentLogger()})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if summary.MeetingsInserted != 2 {
		t.Errorf("inserted: got %d, want 2", summary.MeetingsInserted)
	}
	if summary.MeetingsAmbiguous != 1 {
		t.Errorf("ambiguous: got %d, want 1", summary.MeetingsAmbiguous)
	}
	if summary.MeetingsUnmatched != 1 {
		t.Errorf("unmatched: got %d, want 1", summary.MeetingsUnmatched)
	}

	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM meeting_records WHERE title = $1 AND mapping_status = 'ambiguous' AND subject_person_id IS NULL`,
		1, titleAmbig)
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM meeting_records WHERE title = $1 AND mapping_status = 'unmatched' AND subject_person_id IS NULL`,
		1, titleUnmatched)
}

// TestSync_Idempotent: rerunning the sync over the same window updates
// last_seen_at + meeting_records.title (when changed) but does not
// double-insert. The UNIQUE index on fireflies_meeting_id is the
// idempotency wall.
func TestSync_Idempotent(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSyncScenario(ctx, t, h.Migration)

	ffID := "tx-" + uuid.New().String()
	title := "Idempotent meeting " + uuid.New().String()[:8]

	firstClock := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	secondClock := firstClock.Add(2 * time.Hour)

	pages := [][]meetings.FirefliesTranscript{
		{
			{
				ID:             ffID,
				Title:          title,
				DateString:     "2026-05-01T15:30:00Z",
				Duration:       45,
				OrganizerEmail: s.leadEmail,
				TranscriptURL:  "https://app.fireflies.ai/view/" + ffID,
				Attendees: []meetings.FirefliesAttendee{
					{Email: s.leadEmail, DisplayName: "Lead"},
					{Email: s.contractorAEm, DisplayName: "Aurora"},
				},
			},
		},
		{},
	}
	firstClient := &meetings.FakeClient{Pages: pages}
	if _, err := meetings.Sync(ctx, h.App, firstClient, meetings.SyncOptions{
		Clock:  func() time.Time { return firstClock },
		Logger: silentLogger(),
	}); err != nil {
		t.Fatalf("first sync: %v", err)
	}

	// Second run: same transcript, but title changed (simulating a
	// rename on the Fireflies side). last_seen_at should bump; the
	// row should be UPDATEd, not duplicated.
	updatedTitle := title + " (renamed)"
	pages2 := [][]meetings.FirefliesTranscript{
		{
			{
				ID:             ffID,
				Title:          updatedTitle,
				DateString:     "2026-05-01T15:30:00Z",
				Duration:       45,
				OrganizerEmail: s.leadEmail,
				TranscriptURL:  "https://app.fireflies.ai/view/" + ffID,
				Attendees: []meetings.FirefliesAttendee{
					{Email: s.leadEmail, DisplayName: "Lead"},
					{Email: s.contractorAEm, DisplayName: "Aurora"},
				},
			},
		},
		{},
	}
	secondClient := &meetings.FakeClient{Pages: pages2}
	summary, err := meetings.Sync(ctx, h.App, secondClient, meetings.SyncOptions{
		Clock:  func() time.Time { return secondClock },
		Logger: silentLogger(),
	})
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if summary.MeetingsInserted != 0 {
		t.Errorf("inserted on rerun: got %d, want 0", summary.MeetingsInserted)
	}
	if summary.MeetingsUpdated != 1 {
		t.Errorf("updated on rerun: got %d, want 1", summary.MeetingsUpdated)
	}

	// Exactly one row exists; title is the renamed version; last_seen_at
	// is the second clock.
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM meeting_records WHERE fireflies_meeting_id = $1`,
		1, ffID)
	var gotTitle string
	var gotLastSeen time.Time
	if err := h.Migration.QueryRow(ctx,
		`SELECT title, last_seen_at FROM meeting_records WHERE fireflies_meeting_id = $1`, ffID,
	).Scan(&gotTitle, &gotLastSeen); err != nil {
		t.Fatalf("load row: %v", err)
	}
	if gotTitle != updatedTitle {
		t.Errorf("title not refreshed: got %q want %q", gotTitle, updatedTitle)
	}
	if !gotLastSeen.Equal(secondClock) {
		t.Errorf("last_seen_at: got %v want %v", gotLastSeen, secondClock)
	}
}

// TestSync_SkipsLiveTranscripts: a transcript with is_live=true is not
// processed; the summary counts it as skipped_live.
func TestSync_SkipsLiveTranscripts(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSyncScenario(ctx, t, h.Migration)

	titleLive := "Live meeting " + uuid.New().String()[:8]
	client := &meetings.FakeClient{
		Pages: [][]meetings.FirefliesTranscript{
			{
				{
					ID:             "tx-live-" + uuid.New().String(),
					Title:          titleLive,
					DateString:     "2026-05-01T15:30:00Z",
					Duration:       0,
					IsLive:         true,
					OrganizerEmail: s.leadEmail,
					TranscriptURL:  "https://app.fireflies.ai/view/live",
					Attendees: []meetings.FirefliesAttendee{
						{Email: s.leadEmail},
						{Email: s.contractorAEm},
					},
				},
			},
			{},
		},
	}

	summary, err := meetings.Sync(ctx, h.App, client, meetings.SyncOptions{Logger: silentLogger()})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if summary.MeetingsSkippedLive != 1 {
		t.Errorf("skipped_live: got %d, want 1", summary.MeetingsSkippedLive)
	}
	if summary.MeetingsInserted != 0 {
		t.Errorf("inserted: got %d, want 0", summary.MeetingsInserted)
	}
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM meeting_records WHERE title = $1`,
		0, titleLive)
}

// TestSync_DryRunDoesNotWrite: with DryRun=true the classification +
// mapping still run (and the summary reflects matched/ambiguous flags
// — via the run-level counters), but no row hits the DB.
func TestSync_DryRunDoesNotWrite(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSyncScenario(ctx, t, h.Migration)

	title := "Dry run meeting " + uuid.New().String()[:8]
	client := &meetings.FakeClient{
		Pages: [][]meetings.FirefliesTranscript{
			{
				{
					ID:             "tx-dryrun-" + uuid.New().String(),
					Title:          title,
					DateString:     "2026-05-01T15:30:00Z",
					Duration:       30,
					OrganizerEmail: s.leadEmail,
					TranscriptURL:  "https://app.fireflies.ai/view/dryrun",
					Attendees: []meetings.FirefliesAttendee{
						{Email: s.leadEmail},
						{Email: s.contractorAEm},
					},
				},
			},
			{},
		},
	}

	summary, err := meetings.Sync(ctx, h.App, client, meetings.SyncOptions{
		DryRun: true,
		Logger: silentLogger(),
	})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if summary.MeetingsInserted != 0 {
		t.Errorf("inserted in dry run: got %d, want 0", summary.MeetingsInserted)
	}
	if summary.MeetingsSeen != 1 {
		t.Errorf("seen: got %d, want 1", summary.MeetingsSeen)
	}
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM meeting_records WHERE title = $1`,
		0, title)
}

// TestSync_BadTranscriptContinues: a transcript with an unparseable
// dateString is logged as failed; the rest of the sweep proceeds.
func TestSync_BadTranscriptContinues(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSyncScenario(ctx, t, h.Migration)

	goodTitle := "Good meeting " + uuid.New().String()[:8]
	client := &meetings.FakeClient{
		Pages: [][]meetings.FirefliesTranscript{
			{
				{
					ID:             "tx-bad-" + uuid.New().String(),
					Title:          "Bad meeting",
					DateString:     "garbage",
					OrganizerEmail: s.leadEmail,
					TranscriptURL:  "https://app.fireflies.ai/view/bad",
					Attendees: []meetings.FirefliesAttendee{
						{Email: s.leadEmail},
						{Email: s.contractorAEm},
					},
				},
				{
					ID:             "tx-good-" + uuid.New().String(),
					Title:          goodTitle,
					DateString:     "2026-05-01T16:00:00Z",
					Duration:       30,
					OrganizerEmail: s.leadEmail,
					TranscriptURL:  "https://app.fireflies.ai/view/good",
					Attendees: []meetings.FirefliesAttendee{
						{Email: s.leadEmail},
						{Email: s.contractorAEm},
					},
				},
			},
			{},
		},
	}

	summary, err := meetings.Sync(ctx, h.App, client, meetings.SyncOptions{Logger: silentLogger()})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if summary.MeetingsFailed != 1 {
		t.Errorf("failed: got %d, want 1", summary.MeetingsFailed)
	}
	if summary.MeetingsInserted != 1 {
		t.Errorf("inserted: got %d, want 1", summary.MeetingsInserted)
	}
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM meeting_records WHERE title = $1`, 1, goodTitle)
}

// TestSync_Paginates: with PageSize=1, the sync issues calls until a
// short page comes back, advancing skip each time.
func TestSync_Paginates(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSyncScenario(ctx, t, h.Migration)

	tx1 := meetings.FirefliesTranscript{
		ID:             "tx-page1-" + uuid.New().String(),
		Title:          "Page 1 meeting " + uuid.New().String()[:8],
		DateString:     "2026-05-01T15:00:00Z",
		Duration:       30,
		OrganizerEmail: s.leadEmail,
		TranscriptURL:  "https://app.fireflies.ai/view/p1",
		Attendees: []meetings.FirefliesAttendee{
			{Email: s.leadEmail},
			{Email: s.contractorAEm},
		},
	}
	tx2 := meetings.FirefliesTranscript{
		ID:             "tx-page2-" + uuid.New().String(),
		Title:          "Page 2 meeting " + uuid.New().String()[:8],
		DateString:     "2026-05-02T15:00:00Z",
		Duration:       30,
		OrganizerEmail: s.leadEmail,
		TranscriptURL:  "https://app.fireflies.ai/view/p2",
		Attendees: []meetings.FirefliesAttendee{
			{Email: s.leadEmail},
			{Email: s.contractorBEm},
		},
	}
	client := &meetings.FakeClient{
		Pages: [][]meetings.FirefliesTranscript{{tx1}, {tx2}, {}},
	}

	summary, err := meetings.Sync(ctx, h.App, client, meetings.SyncOptions{
		PageSize: 1,
		Logger:   silentLogger(),
	})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if summary.MeetingsInserted != 2 {
		t.Errorf("inserted: got %d, want 2", summary.MeetingsInserted)
	}

	// First call: skip=0, limit=1. Second: skip=1. Third (terminating
	// empty page): skip=2.
	if len(client.Calls) != 3 {
		t.Fatalf("client calls: got %d, want 3", len(client.Calls))
	}
	wantSkips := []int{0, 1, 2}
	for i, want := range wantSkips {
		if client.Calls[i].Skip != want {
			t.Errorf("call %d skip: got %d, want %d", i, client.Calls[i].Skip, want)
		}
		if client.Calls[i].Limit != 1 {
			t.Errorf("call %d limit: got %d, want 1", i, client.Calls[i].Limit)
		}
	}
}

// TestSync_FirefliesError: a client error bubbles up and the run
// returns the partial summary.
func TestSync_FirefliesError(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	_ = seedSyncScenario(ctx, t, h.Migration)

	client := &meetings.FakeClient{Err: errors.New("simulated fireflies outage")}

	summary, err := meetings.Sync(ctx, h.App, client, meetings.SyncOptions{Logger: silentLogger()})
	if err == nil {
		t.Fatal("Sync: expected error from client")
	}
	if summary.MeetingsInserted != 0 {
		t.Errorf("inserted: got %d, want 0", summary.MeetingsInserted)
	}
}
