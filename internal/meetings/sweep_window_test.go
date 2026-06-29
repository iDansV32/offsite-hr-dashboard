package meetings_test

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/meetings"
)

// NEW-004: the mark-unavailable sweep marks every available row NOT seen
// this run as unavailable, which is only sound when the run observed the
// full corpus. These tests pin the incomplete-corpus gate added to Sync.
//
// They run against a fixture DB that TRUNCATEs meeting_records, so they
// belong to CI's clean Postgres — not a real-data local DB.

// TestSweep_SkipsOnWindowedRun: a date-windowed run that re-sees only a
// subset must NOT sweep — the fetch did not observe the full corpus, so
// an unseen meeting is not evidence the meeting is gone.
func TestSweep_SkipsOnWindowedRun(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)
	txs := buildTranscripts(s, []string{
		"Meeting A " + uuid.New().String()[:8],
		"Meeting B " + uuid.New().String()[:8],
		"Meeting C " + uuid.New().String()[:8],
	})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	summary, err := meetings.Sync(ctx, h.App, fakeClientFor(txs[:1]), meetings.SyncOptions{
		Logger:   silentLogger(),
		FromDate: time.Now().Add(-24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("windowed sync: %v", err)
	}
	if summary.SweepRan {
		t.Errorf("windowed run: SweepRan=true, want false")
	}
	var unavailable int
	if err := h.Migration.QueryRow(ctx,
		`SELECT COUNT(*) FROM meeting_records WHERE availability_status='unavailable'`,
	).Scan(&unavailable); err != nil {
		t.Fatalf("count unavailable: %v", err)
	}
	if unavailable != 0 {
		t.Errorf("windowed run must hide no live meetings; got %d unavailable", unavailable)
	}
}

// TestSweep_SkipsOnCapTruncatedRun: a run truncated by the MaxMeetings
// cap (MeetingsSeen >= cap) did not observe the full corpus either, so
// the sweep is skipped.
func TestSweep_SkipsOnCapTruncatedRun(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)
	txs := buildTranscripts(s, []string{
		"Meeting A " + uuid.New().String()[:8],
		"Meeting B " + uuid.New().String()[:8],
		"Meeting C " + uuid.New().String()[:8],
	})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	summary, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{
		Logger:      silentLogger(),
		MaxMeetings: 1, // less than the 3 available → truncated
	})
	if err != nil {
		t.Fatalf("capped sync: %v", err)
	}
	if summary.SweepRan {
		t.Errorf("cap-truncated run: SweepRan=true, want false")
	}
}

// TestSweep_RunsWhenCapNotHit: a capped run that did NOT hit the cap
// (MeetingsSeen < cap) saw the whole corpus and still sweeps. This is
// the scheduler's normal mode (it sets MaxMeetings as a throughput cap),
// so the NEW-004 gate must not disable its mirror-on-deletion.
func TestSweep_RunsWhenCapNotHit(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)
	txs := buildTranscripts(s, []string{
		"Meeting A " + uuid.New().String()[:8],
		"Meeting B " + uuid.New().String()[:8],
		"Meeting C " + uuid.New().String()[:8],
	})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	// Re-sync 2 of 3 with a cap of 10 (never hit): a complete run.
	summary, err := meetings.Sync(ctx, h.App, fakeClientFor(txs[:2]), meetings.SyncOptions{
		Logger:      silentLogger(),
		MaxMeetings: 10,
	})
	if err != nil {
		t.Fatalf("under-cap sync: %v", err)
	}
	if !summary.SweepRan {
		t.Errorf("under-cap complete run: SweepRan=false, want true")
	}
	if summary.MarkedUnavailable != 1 {
		t.Errorf("under-cap complete run: MarkedUnavailable=%d, want 1", summary.MarkedUnavailable)
	}
}
