package meetings_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/meetings"
	"offsite.com/hr-dashboard/internal/testharness"
)

// TestLoadSyncStatus_FreshForLeadWithRecentMeeting: a lead who can
// see at least one meeting that was synced recently gets
// freshness=fresh with that timestamp.
//
// Seeds the M3.1a sync via the production write path so the test
// exercises the same RLS + last_seen_at column the real surface
// reads. Uses the syncScenario builder from sync_test.go (same
// package — tests share fixtures).
func TestLoadSyncStatus_FreshForLeadWithRecentMeeting(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSyncScenario(ctx, t, h.Migration)

	title := "Fresh sync status test " + uuid.New().String()[:8]
	client := &meetings.FakeClient{Pages: [][]meetings.FirefliesTranscript{
		{
			{
				ID:             "tx-fresh-" + uuid.New().String(),
				Title:          title,
				DateString:     "2026-05-10T15:00:00Z",
				Duration:       30,
				OrganizerEmail: s.leadEmail,
				TranscriptURL:  "https://app.fireflies.ai/view/fresh-sync-status",
				Attendees: []meetings.FirefliesAttendee{
					{Email: s.leadEmail},
					{Email: s.contractorAEm},
				},
			},
		},
		{},
	}}
	if _, err := meetings.Sync(ctx, h.App, client, meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed meeting: %v", err)
	}

	// Use a clock close to the sync's wall-clock time so the
	// computed freshness is "fresh". The sync stamps last_seen_at
	// with its own time.Now(); pin our test "now" to a few seconds
	// later.
	now := time.Now().UTC().Add(5 * time.Second)
	status, err := meetings.LoadSyncStatus(ctx, h.App, s.leadID, meetings.SyncStatusOptions{
		Clock: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("LoadSyncStatus: %v", err)
	}
	if status.Freshness != meetings.FreshnessFresh {
		t.Errorf("freshness: got %q, want %q", status.Freshness, meetings.FreshnessFresh)
	}
	if status.VisibleMeetingCount != 1 {
		t.Errorf("visible count: got %d, want 1", status.VisibleMeetingCount)
	}
	if status.LastSyncedAt == nil {
		t.Fatalf("lastSyncedAt: got nil, want non-nil")
	}
	if status.LastSyncedAt.After(now) {
		t.Errorf("lastSyncedAt %v is after now %v", status.LastSyncedAt, now)
	}
}

// TestLoadSyncStatus_StaleWhenSeenLongAgo: when the same lead's
// visible meeting was last seen >24h ago, freshness=stale. We
// drive this by mutating last_seen_at directly (the migration
// pool can bypass RLS; tests already use this pattern).
func TestLoadSyncStatus_StaleWhenSeenLongAgo(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSyncScenario(ctx, t, h.Migration)

	title := "Stale sync status test " + uuid.New().String()[:8]
	client := &meetings.FakeClient{Pages: [][]meetings.FirefliesTranscript{
		{
			{
				ID:             "tx-stale-" + uuid.New().String(),
				Title:          title,
				DateString:     "2026-05-10T15:00:00Z",
				Duration:       30,
				OrganizerEmail: s.leadEmail,
				TranscriptURL:  "https://app.fireflies.ai/view/stale-sync-status",
				Attendees: []meetings.FirefliesAttendee{
					{Email: s.leadEmail},
					{Email: s.contractorAEm},
				},
			},
		},
		{},
	}}
	if _, err := meetings.Sync(ctx, h.App, client, meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed meeting: %v", err)
	}

	// Backdate last_seen_at so the row is 48h "old" relative to a
	// pinned test now. The migration pool bypasses the lead RLS
	// for the update — same harness pattern used elsewhere.
	now := time.Now().UTC()
	backdate := now.Add(-48 * time.Hour)
	mustExec(ctx, t, h.Migration,
		`UPDATE meeting_records SET last_seen_at = $1 WHERE title = $2`,
		backdate, title,
	)

	status, err := meetings.LoadSyncStatus(ctx, h.App, s.leadID, meetings.SyncStatusOptions{
		Clock: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("LoadSyncStatus: %v", err)
	}
	if status.Freshness != meetings.FreshnessStale {
		t.Errorf("freshness: got %q, want %q", status.Freshness, meetings.FreshnessStale)
	}
	if status.VisibleMeetingCount != 1 {
		t.Errorf("visible count: got %d, want 1", status.VisibleMeetingCount)
	}
	if status.LastSyncedAt == nil {
		t.Fatalf("lastSyncedAt: got nil, want non-nil")
	}
}

// TestLoadSyncStatus_NoVisibleMeetingsYet: a lead with no
// relationships to any contractor — and therefore no visible
// meetings under RLS — gets freshness=no_visible_meetings_yet
// with a nil lastSyncedAt + zero count. This is the structural
// "no signal" state the M3.5 design names honestly.
//
// IMPORTANT: this also covers the cross-tenant case. A stranger
// lead seeing zero meetings is indistinguishable (from the
// indicator's perspective) from a brand-new dashboard where the
// sync has not run yet. The copy on the UI side carries that
// honesty.
func TestLoadSyncStatus_NoVisibleMeetingsYet(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	// Seed a lead with no relationships at all. Stranger lead =
	// "lead role but no crew yet."
	suffix := uuid.New().String()[:8]
	strangerEmail := "stranger-" + suffix + "@example.com"
	strangerID := insertPersonWithEmail(ctx, t, h.Migration, "lead", "Stranger Lead", strangerEmail)

	// Also seed an unrelated meeting in the system so the test is
	// not just "an empty database returns empty." This proves the
	// RLS scoping: the meeting exists, but the stranger lead
	// cannot see it because they have no relationship to its
	// subject.
	other := seedSyncScenario(ctx, t, h.Migration)
	client := &meetings.FakeClient{Pages: [][]meetings.FirefliesTranscript{
		{
			{
				ID:             "tx-unrelated-" + uuid.New().String(),
				Title:          "Unrelated meeting " + suffix,
				DateString:     "2026-05-10T15:00:00Z",
				Duration:       30,
				OrganizerEmail: other.leadEmail,
				TranscriptURL:  "https://app.fireflies.ai/view/unrelated",
				Attendees: []meetings.FirefliesAttendee{
					{Email: other.leadEmail},
					{Email: other.contractorAEm},
				},
			},
		},
		{},
	}}
	if _, err := meetings.Sync(ctx, h.App, client, meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed unrelated meeting: %v", err)
	}

	status, err := meetings.LoadSyncStatus(ctx, h.App, strangerID, meetings.SyncStatusOptions{
		Clock: time.Now,
	})
	if err != nil {
		t.Fatalf("LoadSyncStatus: %v", err)
	}
	if status.Freshness != meetings.FreshnessNoVisibleMeetingsYet {
		t.Errorf("freshness: got %q, want %q", status.Freshness, meetings.FreshnessNoVisibleMeetingsYet)
	}
	if status.VisibleMeetingCount != 0 {
		t.Errorf("visible count: got %d, want 0", status.VisibleMeetingCount)
	}
	if status.LastSyncedAt != nil {
		t.Errorf("lastSyncedAt: got %v, want nil", status.LastSyncedAt)
	}
}

// TestLoadSyncStatus_DefaultClock: when SyncStatusOptions.Clock
// is nil, the service falls back to time.Now. This is the
// happy-path config used in production; a regression that breaks
// the nil-clock path would silently zero the time comparison.
func TestLoadSyncStatus_DefaultClock(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSyncScenario(ctx, t, h.Migration)

	title := "Default clock test " + uuid.New().String()[:8]
	client := &meetings.FakeClient{Pages: [][]meetings.FirefliesTranscript{
		{
			{
				ID:             "tx-default-clock-" + uuid.New().String(),
				Title:          title,
				DateString:     "2026-05-10T15:00:00Z",
				Duration:       30,
				OrganizerEmail: s.leadEmail,
				TranscriptURL:  "https://app.fireflies.ai/view/default-clock",
				Attendees: []meetings.FirefliesAttendee{
					{Email: s.leadEmail},
					{Email: s.contractorAEm},
				},
			},
		},
		{},
	}}
	if _, err := meetings.Sync(ctx, h.App, client, meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed meeting: %v", err)
	}

	// Pass an empty options struct — Clock falls back to
	// time.Now. The just-synced row should land as fresh.
	status, err := meetings.LoadSyncStatus(ctx, h.App, s.leadID, meetings.SyncStatusOptions{})
	if err != nil {
		t.Fatalf("LoadSyncStatus: %v", err)
	}
	if status.Freshness != meetings.FreshnessFresh {
		t.Errorf("default-clock freshness: got %q, want %q", status.Freshness, meetings.FreshnessFresh)
	}
}
