package meetings_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/meetings"
	"offsite.com/hr-dashboard/internal/testharness"
)

// TestSweep_HappyPath: seed 3 meetings, re-sync with only 2 of them.
// 1/3 = 33% < 50% threshold → sweep allowed; the third row flips to
// unavailable.
func TestSweep_HappyPath(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	txs := buildTranscripts(s, []string{
		"Meeting A " + uuid.New().String()[:8],
		"Meeting B " + uuid.New().String()[:8],
		"Meeting C " + uuid.New().String()[:8],
	})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	// Re-sync with only the first two. The third should be marked
	// unavailable (1/3 = 33% < 50% threshold → allowed).
	summary, err := meetings.Sync(ctx, h.App, fakeClientFor(txs[:2]), meetings.SyncOptions{Logger: silentLogger()})
	if err != nil {
		t.Fatalf("subset sync: %v", err)
	}
	if !summary.SweepRan {
		t.Errorf("expected SweepRan=true, got false")
	}
	if summary.MarkedUnavailable != 1 {
		t.Errorf("expected 1 marked unavailable, got %d", summary.MarkedUnavailable)
	}
	if summary.SweepRefused {
		t.Errorf("expected SweepRefused=false, got true")
	}

	// Verify state in DB.
	var unavailableCount int
	if err := h.Migration.QueryRow(ctx,
		`SELECT COUNT(*) FROM meeting_records WHERE availability_status='unavailable'`,
	).Scan(&unavailableCount); err != nil {
		t.Fatalf("count unavailable: %v", err)
	}
	if unavailableCount != 1 {
		t.Errorf("DB count of unavailable: got %d, want 1", unavailableCount)
	}
}

// TestSweep_Idempotent: re-running the same sync over a stable
// Fireflies state must mark zero additional rows. The first
// subset-sync marks 1 unavailable; the second subset-sync must
// mark 0 more (the unavailable row is no longer "available", so
// it's not a candidate the second time).
func TestSweep_Idempotent(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	txs := buildTranscripts(s, []string{
		"Idemp A " + uuid.New().String()[:8],
		"Idemp B " + uuid.New().String()[:8],
		"Idemp C " + uuid.New().String()[:8],
	})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs[:2]), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("first subset sync: %v", err)
	}

	// Second run of the same subset — sweep matches 0 candidates.
	summary, err := meetings.Sync(ctx, h.App, fakeClientFor(txs[:2]), meetings.SyncOptions{Logger: silentLogger()})
	if err != nil {
		t.Fatalf("second subset sync: %v", err)
	}
	if !summary.SweepRan {
		t.Errorf("expected SweepRan=true on idempotent run, got false")
	}
	if summary.MarkedUnavailable != 0 {
		t.Errorf("idempotent run: expected 0 newly marked, got %d", summary.MarkedUnavailable)
	}
}

// TestSweep_Reappearance: a meeting marked unavailable that comes
// back in the next sync should flip to 'available' + clear
// unavailable_since via the existing M3.1a UPSERT.
func TestSweep_Reappearance(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	titleC := "Reapp C " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{
		"Reapp A " + uuid.New().String()[:8],
		"Reapp B " + uuid.New().String()[:8],
		titleC,
	})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	// Mark "Reapp C" unavailable.
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs[:2]), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("subset sync: %v", err)
	}

	var status string
	if err := h.Migration.QueryRow(ctx,
		`SELECT availability_status::text FROM meeting_records WHERE title = $1`,
		titleC,
	).Scan(&status); err != nil {
		t.Fatalf("read pre-restore status: %v", err)
	}
	if status != "unavailable" {
		t.Fatalf("pre-restore: expected unavailable, got %s", status)
	}

	// Re-sync with ALL 3 — UPSERT restores the row to 'available'.
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("restore sync: %v", err)
	}

	var restoredStatus string
	var unavailableSince *time.Time
	if err := h.Migration.QueryRow(ctx,
		`SELECT availability_status::text, unavailable_since FROM meeting_records WHERE title = $1`,
		titleC,
	).Scan(&restoredStatus, &unavailableSince); err != nil {
		t.Fatalf("read post-restore status: %v", err)
	}
	if restoredStatus != "available" {
		t.Errorf("post-restore: expected available, got %s", restoredStatus)
	}
	if unavailableSince != nil {
		t.Errorf("post-restore unavailable_since: expected nil, got %v", unavailableSince)
	}
}

// TestSweep_SanityGateBoundary covers the strict-greater refusal
// predicate at five points: 0%, below, at, above, 100% (amendment 2,
// binding). The "exactly at threshold" case is the load-bearing
// one — a future refactor that flips > to >= would silently change
// semantics; this test catches it.
func TestSweep_SanityGateBoundary(t *testing.T) {
	cases := []struct {
		name        string
		total       int
		toRemove    int
		ratio       float64
		wantRefused bool
	}{
		// 0/4 = 0.00 ≤ 0.5 → allowed
		{name: "0pct_candidates_allowed", total: 4, toRemove: 0, ratio: 0.5, wantRefused: false},
		// 4/10 = 0.40 ≤ 0.5 → allowed
		{name: "below_threshold_allowed", total: 10, toRemove: 4, ratio: 0.5, wantRefused: false},
		// 2/4 = 0.50 ≤ 0.5 → allowed (at threshold; strict-greater)
		{name: "at_threshold_allowed", total: 4, toRemove: 2, ratio: 0.5, wantRefused: false},
		// 3/4 = 0.75 > 0.5 → refused
		{name: "above_threshold_refused", total: 4, toRemove: 3, ratio: 0.5, wantRefused: true},
		// 3/3 = 1.00 > 0.5 → refused
		{name: "100pct_candidates_refused", total: 3, toRemove: 3, ratio: 0.5, wantRefused: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, ctx, s := setupSweepFixture(t)
			titles := make([]string, tc.total)
			for i := range titles {
				titles[i] = "Sanity " + tc.name + " " + uuid.New().String()[:8]
			}
			txs := buildTranscripts(s, titles)
			if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs),
				meetings.SyncOptions{Logger: silentLogger()}); err != nil {
				t.Fatalf("seed sync: %v", err)
			}

			keepCount := tc.total - tc.toRemove
			summary, err := meetings.Sync(ctx, h.App, fakeClientFor(txs[:keepCount]),
				meetings.SyncOptions{
					Logger:           silentLogger(),
					SweepRefuseRatio: tc.ratio,
				})

			if tc.wantRefused {
				if !errors.Is(err, meetings.ErrSweepRefused) {
					t.Fatalf("expected ErrSweepRefused; got err=%v summary=%+v", err, summary)
				}
				if summary.SweepRan {
					t.Errorf("refused run: SweepRan should be false; got true")
				}
				if !summary.SweepRefused {
					t.Errorf("refused run: SweepRefused should be true; got false")
				}
				if summary.MarkedUnavailable != 0 {
					t.Errorf("refused run: MarkedUnavailable should be 0; got %d",
						summary.MarkedUnavailable)
				}
				var unavailableCount int
				if err := h.Migration.QueryRow(ctx,
					`SELECT COUNT(*) FROM meeting_records WHERE availability_status='unavailable'`,
				).Scan(&unavailableCount); err != nil {
					t.Fatalf("count post-refusal: %v", err)
				}
				if unavailableCount != 0 {
					t.Errorf("refused run flipped %d rows in DB; want 0", unavailableCount)
				}
				return
			}

			// Allowed branch.
			if err != nil {
				t.Fatalf("allowed run: expected nil err, got %v", err)
			}
			if !summary.SweepRan {
				t.Errorf("allowed run: SweepRan should be true; got false")
			}
			if summary.SweepRefused {
				t.Errorf("allowed run: SweepRefused should be false; got true")
			}
			if summary.MarkedUnavailable != tc.toRemove {
				t.Errorf("allowed run: MarkedUnavailable got %d, want %d",
					summary.MarkedUnavailable, tc.toRemove)
			}
		})
	}
}

// TestSweep_SkipsOnPartialFailure: per-meeting failure means the
// run is not "clean"; the lifecycle gate (design §6) skips the
// sweep. Previously-available rows stay available.
func TestSweep_SkipsOnPartialFailure(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	titleB := "Partial B " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{
		"Partial A " + uuid.New().String()[:8],
		titleB,
	})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	// Re-sync returning ONE valid transcript (Partial A) plus one
	// with an empty ID (Classify will reject). If the sweep ran,
	// Partial B would be marked unavailable. Lifecycle gate must
	// skip because MeetingsFailed > 0.
	brokenTx := meetings.FirefliesTranscript{
		ID:             "",
		Title:          "Broken",
		DateString:     "2026-05-09T10:00:00Z",
		OrganizerEmail: s.leadEmail,
		TranscriptURL:  "https://x",
		Attendees:      []meetings.FirefliesAttendee{{Email: s.leadEmail}},
	}
	subset := &meetings.FakeClient{Pages: [][]meetings.FirefliesTranscript{
		{txs[0], brokenTx},
		{},
	}}

	summary, err := meetings.Sync(ctx, h.App, subset, meetings.SyncOptions{Logger: silentLogger()})
	if err != nil {
		t.Fatalf("partial-failure sync: %v", err)
	}
	if summary.MeetingsFailed == 0 {
		t.Fatalf("expected per-meeting failure, got summary=%+v", summary)
	}
	if summary.SweepRan {
		t.Errorf("expected SweepRan=false on partial failure, got true")
	}
	if summary.MarkedUnavailable != 0 {
		t.Errorf("expected 0 marked unavailable on partial failure, got %d", summary.MarkedUnavailable)
	}

	// Verify Partial B still available.
	var status string
	if err := h.Migration.QueryRow(ctx,
		`SELECT availability_status::text FROM meeting_records WHERE title = $1`,
		titleB,
	).Scan(&status); err != nil {
		t.Fatalf("read Partial B status: %v", err)
	}
	if status != "available" {
		t.Errorf("Partial B status: got %s, want available (lifecycle gate should have skipped sweep)", status)
	}
}

// TestSweep_DryRunSkips: dry-run sync must NOT mutate state. The
// sweep is skipped entirely; SweepRan=false; the "skipped" log
// reason is "dry_run".
func TestSweep_DryRunSkips(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	txs := buildTranscripts(s, []string{
		"Dry A " + uuid.New().String()[:8],
		"Dry B " + uuid.New().String()[:8],
	})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	summary, err := meetings.Sync(ctx, h.App, fakeClientFor(txs[:1]), meetings.SyncOptions{
		Logger: silentLogger(),
		DryRun: true,
	})
	if err != nil {
		t.Fatalf("dry-run sync: %v", err)
	}
	if summary.SweepRan {
		t.Errorf("dry run: expected SweepRan=false, got true")
	}

	var unavailableCount int
	if err := h.Migration.QueryRow(ctx,
		`SELECT COUNT(*) FROM meeting_records WHERE availability_status='unavailable'`,
	).Scan(&unavailableCount); err != nil {
		t.Fatalf("count post-dryrun: %v", err)
	}
	if unavailableCount != 0 {
		t.Errorf("dry run flipped %d rows; want 0", unavailableCount)
	}
}

// TestSweep_NoLogLeakage: the sweep log line must contain count +
// run_id + start_time but NOT meeting titles, participant emails,
// or Fireflies URLs (design §8d, binding).
func TestSweep_NoLogLeakage(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	const secretTitle = "SECRET_TITLE_DO_NOT_LEAK_ABCDEF"
	titles := []string{
		secretTitle + "_1",
		secretTitle + "_2",
		secretTitle + "_3",
	}
	txs := buildTranscripts(s, titles)
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	// Capture the sweep run's logs.
	var buf bytes.Buffer
	capturedLogger := slog.New(slog.NewTextHandler(&buf, nil))

	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs[:2]), meetings.SyncOptions{
		Logger: capturedLogger,
	}); err != nil {
		t.Fatalf("sweep sync: %v", err)
	}

	logs := buf.String()
	if !strings.Contains(logs, "fireflies_sync_swept") {
		t.Fatalf("missing fireflies_sync_swept log line; logs=%s", logs)
	}

	// Forbidden: no titles, no emails, no fireflies URLs in the
	// SWEEP log line specifically. The sync's per-meeting log lines
	// DO carry the fireflies_meeting_id; that's an M3.1a contract
	// and out of scope here. We isolate the sweep line first, then
	// scan only that for forbidden tokens.
	sweepLineIdx := strings.Index(logs, "fireflies_sync_swept")
	if sweepLineIdx < 0 {
		t.Fatalf("sweep line not found")
	}
	sweepLineEnd := strings.Index(logs[sweepLineIdx:], "\n")
	if sweepLineEnd < 0 {
		sweepLineEnd = len(logs[sweepLineIdx:])
	}
	sweepLine := logs[sweepLineIdx : sweepLineIdx+sweepLineEnd]

	forbidden := []string{
		"SECRET_TITLE_DO_NOT_LEAK",
		s.leadEmail,
		s.contractorAEm,
		"fireflies.ai",
		"@example.com",
	}
	for _, bad := range forbidden {
		if strings.Contains(sweepLine, bad) {
			t.Errorf("sweep log leaked forbidden substring %q; line=%s", bad, sweepLine)
		}
	}
}

// TestSweep_RefuseRatioConfigurable: SweepRefuseRatio=1.0 allows a
// sweep that the default 0.5 ratio would refuse. The documented
// operator override path for legitimate bulk-deletion.
func TestSweep_RefuseRatioConfigurable(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	txs := buildTranscripts(s, []string{
		"Over A " + uuid.New().String()[:8],
		"Over B " + uuid.New().String()[:8],
		"Over C " + uuid.New().String()[:8],
	})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	// Empty page — 100% candidates. Default ratio refuses; ratio=1.0
	// allows.
	empty := &meetings.FakeClient{Pages: [][]meetings.FirefliesTranscript{{}}}
	summary, err := meetings.Sync(ctx, h.App, empty, meetings.SyncOptions{
		Logger:           silentLogger(),
		SweepRefuseRatio: 1.0,
	})
	if err != nil {
		t.Fatalf("override-1.0 sync: %v", err)
	}
	if !summary.SweepRan {
		t.Errorf("override-1.0: SweepRan should be true; got false")
	}
	if summary.MarkedUnavailable != 3 {
		t.Errorf("override-1.0: MarkedUnavailable got %d, want 3", summary.MarkedUnavailable)
	}
}

// ---- helpers ----

func setupSweepFixture(t *testing.T) (*testharness.Harness, context.Context, *syncScenario) {
	t.Helper()
	h := testharness.New(t)
	ctx := context.Background()
	// seedSyncScenario truncates meeting_records on entry as the
	// package-wide test isolation contract (see sync_test.go).
	// The sweep is a GLOBAL counter; cross-test row leakage would
	// trip the sanity gate. We rely on the scenario builder rather
	// than duplicating the TRUNCATE here.
	s := seedSyncScenario(ctx, t, h.Migration)
	return h, ctx, s
}

// buildTranscripts returns a slice of FirefliesTranscript values
// for the given titles, each addressed to contractor A. Pure data
// builder; tests own the FakeClient construction so they can
// control which subset gets returned on each sync call.
//
// Splitting the data from the FakeClient matters because FakeClient
// consumes its Pages slice as it serves them — tests that re-use
// the same transcripts across multiple sync calls must hold their
// own reference, not via FakeClient.Pages.
func buildTranscripts(s *syncScenario, titles []string) []meetings.FirefliesTranscript {
	txs := make([]meetings.FirefliesTranscript, len(titles))
	for i, title := range titles {
		txs[i] = meetings.FirefliesTranscript{
			ID:             "ff-sweep-" + uuid.New().String(),
			Title:          title,
			DateString:     "2026-05-09T10:00:00Z",
			Duration:       30,
			OrganizerEmail: s.leadEmail,
			TranscriptURL:  "https://app.fireflies.ai/view/sweep-" + uuid.New().String()[:8],
			Attendees: []meetings.FirefliesAttendee{
				{Email: s.leadEmail, DisplayName: "L"},
				{Email: s.contractorAEm, DisplayName: "A"},
			},
		}
	}
	return txs
}

// fakeClientFor wraps a transcript slice in a FakeClient with the
// terminating empty page. Each call returns a fresh FakeClient
// (with a copied slice header) so the caller's reference is not
// aliased by FakeClient's pagination consumption.
func fakeClientFor(txs []meetings.FirefliesTranscript) *meetings.FakeClient {
	page := make([]meetings.FirefliesTranscript, len(txs))
	copy(page, txs)
	return &meetings.FakeClient{Pages: [][]meetings.FirefliesTranscript{page, {}}}
}
