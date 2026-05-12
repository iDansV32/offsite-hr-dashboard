package meetings

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// FreshWindow is the lookback used to classify the sync-status
// indicator as fresh vs stale. A meeting whose last_seen_at is
// within this window of "now" counts as fresh; anything older is
// stale.
//
// Single constant by design — the M3.5 design doc deliberately
// defers env-var configurability ("more knobs = more drift between
// dev/staging/prod assumptions"). A future follow-up can promote
// this to an env var if a real team asks.
const FreshWindow = 24 * time.Hour

// Freshness is the derived sync-status indicator returned to the
// lead UI. The three values are the only ones the M3.5 v1 surface
// can honestly distinguish given the data available — see the
// design doc §4 "honesty boundary" for why "failing/unavailable"
// is deferred.
//
// String values match the JSON the API emits and the values the
// JS UI branches on. Internal naming is preserved across all
// layers so a grep on "no_visible_meetings_yet" lands everywhere
// the state matters.
type Freshness string

const (
	// FreshnessFresh: last_seen_at is within FreshWindow of "now"
	// AND at least one meeting is visible to the actor.
	FreshnessFresh Freshness = "fresh"

	// FreshnessStale: last_seen_at is older than FreshWindow.
	// Lead has visible meetings but the sync has not run recently
	// against this view.
	FreshnessStale Freshness = "stale"

	// FreshnessNoVisibleMeetingsYet: the actor has zero visible
	// meetings under RLS. Structurally indistinguishable from
	// "sync has never run" without a sync_runs table (deferred).
	// UI copy reflects this honestly: "No Fireflies meetings
	// visible for this profile yet. This can mean no matched
	// meetings, no sync yet, or meetings not matched by verified
	// email."
	FreshnessNoVisibleMeetingsYet Freshness = "no_visible_meetings_yet"
)

// SyncStatus is the lead-scoped sync-status snapshot returned by
// LoadSyncStatus. The shape mirrors the JSON contract documented
// in M3.5-fireflies-sync-status-design.md §8b.
//
//   - LastSyncedAt is nil iff the actor has zero visible meetings
//     under RLS (Freshness == FreshnessNoVisibleMeetingsYet).
//   - VisibleMeetingCount is the COUNT(*) over the same RLS-scoped
//     meeting_records query, surfaced so the UI can render the
//     per-contractor empty state with the right copy without
//     making a second call.
//   - Freshness is the server-derived state — the UI branches on
//     this rather than recomputing the threshold client-side, so
//     clock-skew between server and browser cannot drift the
//     indicator.
type SyncStatus struct {
	LastSyncedAt        *time.Time
	VisibleMeetingCount int
	Freshness           Freshness
}

// SyncStatusOptions configures LoadSyncStatus. Empty is fine — the
// defaults match the production code path. Tests inject Clock to
// drive the threshold deterministically.
type SyncStatusOptions struct {
	// Clock supplies "now" for the fresh/stale threshold. Defaults
	// to time.Now. The injected value lets unit tests pin a
	// deterministic boundary without manipulating last_seen_at.
	Clock func() time.Time
}

// LoadSyncStatus runs the lead-scoped MAX(last_seen_at) + COUNT(*)
// query against meeting_records and returns the derived sync
// status. RLS does the scoping: the query runs under
// purpose=meeting_view as the actor, so only meetings whose
// subject is a contractor in the actor's active relationships are
// counted. No subject id is required because the indicator is
// lead-scoped, not contractor-scoped — see design §8a.
//
// Returns FreshnessNoVisibleMeetingsYet (and a nil LastSyncedAt,
// zero VisibleMeetingCount) when the actor has no visible
// meetings — this is the honest fail-soft state. Callers must NOT
// surface this as "sync is broken"; the design doc's UI copy
// rules apply.
//
// This endpoint does NOT land an audit row pair. The data is
// purely aggregate (one timestamp + one count) with no per-record
// content, mirroring the M3.1a list endpoint's RLS-only contract.
// Adding an audit purpose would be write-amplification on every
// profile load with no investigative value.
func LoadSyncStatus(
	ctx context.Context,
	pool *pgxpool.Pool,
	actorID uuid.UUID,
	opts SyncStatusOptions,
) (SyncStatus, error) {
	if actorID == uuid.Nil {
		return SyncStatus{}, errors.New("meetings: LoadSyncStatus requires actorID")
	}
	clock := opts.Clock
	if clock == nil {
		clock = time.Now
	}

	var (
		// MAX(last_seen_at) is NULL when the actor has zero
		// visible rows under RLS. The *time.Time pointer
		// preserves that signal.
		lastSeen   *time.Time
		visibleCnt int
	)
	err := runTx(ctx, pool, actorID, "meeting_view", uuid.New(), func(tx pgx.Tx) error {
		// One query, two aggregates. RLS-scoped automatically
		// via the meeting_records SELECT policy (lead under
		// meeting_view joins through active relationships).
		return tx.QueryRow(ctx, `
			SELECT MAX(last_seen_at), COUNT(*)
			FROM meeting_records
		`).Scan(&lastSeen, &visibleCnt)
	})
	if err != nil {
		return SyncStatus{}, fmt.Errorf("meetings: load sync status: %w", err)
	}

	status := SyncStatus{
		LastSyncedAt:        lastSeen,
		VisibleMeetingCount: visibleCnt,
	}
	status.Freshness = ClassifyFreshness(lastSeen, visibleCnt, clock())
	return status, nil
}

// ClassifyFreshness is the threshold rule, factored out for unit
// testing without a database AND for reuse by M3.4.1 Stage 1's
// per-meeting detail page (which classifies a single row's
// `last_seen_at` using the same M3.5 thresholds). The boundaries
// are:
//
//   - zero visible meetings → no_visible_meetings_yet
//     (even if last_seen_at is non-nil somehow, an empty RLS scope
//     should never report "fresh"; this branch is the structural
//     guard)
//   - lastSeen within FreshWindow of now → fresh
//   - otherwise → stale
//
// The "now-FreshWindow" comparison uses strict greater-than so a
// meeting last seen exactly at the boundary counts as fresh. The
// distinction is academic but worth being explicit about so a
// future refactor doesn't flip it accidentally.
func ClassifyFreshness(lastSeen *time.Time, visibleCount int, now time.Time) Freshness {
	if visibleCount == 0 || lastSeen == nil {
		return FreshnessNoVisibleMeetingsYet
	}
	cutoff := now.Add(-FreshWindow)
	if lastSeen.Before(cutoff) {
		return FreshnessStale
	}
	return FreshnessFresh
}
