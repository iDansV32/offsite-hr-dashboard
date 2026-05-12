package meetings

import (
	"testing"
	"time"
)

// TestClassifyFreshness pins the threshold rule that defines the
// indicator's three states. Driven by the pure helper so a
// database isn't needed — the integration tests cover the
// RLS-scoped aggregate end-to-end.
//
// FreshWindow is 24h. The cases below sample the boundary on
// both sides plus the structural guards (nil last_seen / zero
// visible count).
func TestClassifyFreshness(t *testing.T) {
	// Anchor "now" so the table cases are readable.
	now := time.Date(2026, 5, 12, 12, 0, 0, 0, time.UTC)

	mkPtr := func(t time.Time) *time.Time { return &t }

	cases := []struct {
		name     string
		lastSeen *time.Time
		count    int
		want     Freshness
	}{
		{
			name:     "nil last_seen + zero count -> no_visible_meetings_yet",
			lastSeen: nil,
			count:    0,
			want:     FreshnessNoVisibleMeetingsYet,
		},
		{
			name:     "non-nil last_seen but zero count is impossible from SQL, but the guard wins",
			lastSeen: mkPtr(now.Add(-1 * time.Hour)),
			count:    0,
			want:     FreshnessNoVisibleMeetingsYet,
		},
		{
			name:     "nil last_seen + non-zero count (also structurally impossible) -> no_visible_meetings_yet",
			lastSeen: nil,
			count:    3,
			want:     FreshnessNoVisibleMeetingsYet,
		},
		{
			name:     "just now -> fresh",
			lastSeen: mkPtr(now),
			count:    1,
			want:     FreshnessFresh,
		},
		{
			name:     "1 hour ago -> fresh",
			lastSeen: mkPtr(now.Add(-1 * time.Hour)),
			count:    1,
			want:     FreshnessFresh,
		},
		{
			// At the boundary the strict-less-than test keeps it fresh.
			name:     "exactly 24h ago -> fresh (boundary)",
			lastSeen: mkPtr(now.Add(-24 * time.Hour)),
			count:    2,
			want:     FreshnessFresh,
		},
		{
			name:     "24h and 1 second ago -> stale",
			lastSeen: mkPtr(now.Add(-24*time.Hour - 1*time.Second)),
			count:    2,
			want:     FreshnessStale,
		},
		{
			name:     "3 days ago -> stale",
			lastSeen: mkPtr(now.Add(-72 * time.Hour)),
			count:    5,
			want:     FreshnessStale,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyFreshness(tc.lastSeen, tc.count, now)
			if got != tc.want {
				t.Fatalf("ClassifyFreshness: got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestFreshWindowConstant pins the documented threshold so the
// design-doc "24h" claim cannot silently drift in code without
// breaking a test. Cheap tripwire.
func TestFreshWindowConstant(t *testing.T) {
	if FreshWindow != 24*time.Hour {
		t.Fatalf("FreshWindow drifted: got %v, want 24h. Update the M3.5 design doc before changing.", FreshWindow)
	}
}
