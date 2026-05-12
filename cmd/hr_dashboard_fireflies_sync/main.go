// hr_dashboard_fireflies_sync ingests Fireflies meeting metadata into
// meeting_records and meeting_participants. M3.1a scope: metadata only
// (no summaries, no action items, no transcript body). The AI-content
// fields land in M3.1b once the provider-posture gate is in place.
//
// Default mode is --apply=false (dry run): the sync calls the Fireflies
// API, runs classification + mapping, and logs what WOULD happen, but
// does not write to the database. Pass --apply to enable writes.
//
// Safety:
//   * Refuses to start without HR_FIREFLIES_API_KEY.
//   * Refuses to start without APP_DATABASE_URL — sync writes go
//     through the app role (hr_dashboard_app) so RLS gates participate.
//   * The actor is the seeded service principal (role='service').
//     Override via HR_FIREFLIES_SERVICE_ACTOR_ID for multi-tenant.
//
// Usage:
//
//	hr_dashboard_fireflies_sync                  # dry run
//	hr_dashboard_fireflies_sync --apply          # write
//	hr_dashboard_fireflies_sync --from 168h      # only meetings from last 7 days
//	hr_dashboard_fireflies_sync --max 25 --apply # cap at 25 meetings (for CI / first imports)
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/meetings"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "fireflies_sync: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	apply := flag.Bool("apply", false, "if false (default), perform a dry run with no DB writes")
	pageSize := flag.Int("page-size", 50, "Fireflies query page size (max 50 per documented limit)")
	maxMeetings := flag.Int("max", 0, "cap total meetings processed in this run (0 = unlimited)")
	fromDuration := flag.Duration("from", 0, "only fetch meetings whose dateString is within this duration of now (e.g. 168h for 7 days); 0 = no lower bound")
	flag.Parse()

	ctx := context.Background()

	apiKey := os.Getenv("HR_FIREFLIES_API_KEY")
	if apiKey == "" {
		return errors.New("HR_FIREFLIES_API_KEY is required")
	}
	appURL := os.Getenv("APP_DATABASE_URL")
	if appURL == "" {
		return errors.New("APP_DATABASE_URL is required")
	}

	actorID := meetings.DefaultServiceActorID()
	if override := os.Getenv("HR_FIREFLIES_SERVICE_ACTOR_ID"); override != "" {
		parsed, err := uuid.Parse(override)
		if err != nil {
			return fmt.Errorf("HR_FIREFLIES_SERVICE_ACTOR_ID is not a UUID: %w", err)
		}
		actorID = parsed
	}

	pool, err := pgxpool.New(ctx, appURL)
	if err != nil {
		return fmt.Errorf("connect app pool: %w", err)
	}
	defer pool.Close()

	client, err := meetings.NewLiveClient(apiKey)
	if err != nil {
		return err
	}

	var fromDate time.Time
	if *fromDuration > 0 {
		fromDate = time.Now().UTC().Add(-*fromDuration)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	summary, err := meetings.Sync(ctx, pool, client, meetings.SyncOptions{
		ActorID:     actorID,
		FromDate:    fromDate,
		PageSize:    *pageSize,
		MaxMeetings: *maxMeetings,
		DryRun:      !*apply,
		Logger:      logger,
	})
	if err != nil {
		// M3.6: ErrSweepRefused is a specific failure mode — the
		// metadata ingest succeeded but the mark-unavailable
		// sweep refused (sanity gate fired). Print the summary
		// first so the operator sees what DID happen before the
		// failure line. Exit status comes from `return err`.
		if errors.Is(err, meetings.ErrSweepRefused) {
			printSyncSummary(summary, *apply)
			fmt.Fprintf(os.Stderr,
				"\nFireflies sync metadata-ingest completed, but the M3.6 mark-unavailable sweep REFUSED:\n"+
					"  candidates:      %d\n"+
					"  total available: %d\n"+
					"  refuse_ratio:    %.2f (configurable via HR_FIREFLIES_SWEEP_REFUSE_RATIO)\n"+
					"  run_id:          %s\n"+
					"  Operator review: a sanity-gate refusal means the sweep would have marked\n"+
					"  strictly more than the configured ratio of available meetings unavailable.\n"+
					"  Common causes: a Fireflies outage returning fewer transcripts than expected,\n"+
					"  a pagination bug, or a legitimate bulk-deletion the operator can confirm.\n"+
					"  To re-run after operator confirmation: HR_FIREFLIES_SWEEP_REFUSE_RATIO=1.0\n",
				summary.SweepCandidates, summary.SweepTotalAvailable,
				sweepRefuseRatioOrDefault(),
				summary.RunID,
			)
			return err
		}
		fmt.Fprintf(os.Stderr,
			"\nFireflies sync FAILED after %d meetings (run_id=%s): %v\n",
			summary.MeetingsSeen, summary.RunID, err)
		return err
	}

	printSyncSummary(summary, *apply)
	return nil
}

// sweepRefuseRatioOrDefault returns the configured ratio (env
// var or the default) so the refusal banner can echo the value
// the operator should think about.
func sweepRefuseRatioOrDefault() float64 {
	raw := os.Getenv("HR_FIREFLIES_SWEEP_REFUSE_RATIO")
	if raw == "" {
		return meetings.DefaultSweepRefuseRatio
	}
	var f float64
	if _, err := fmt.Sscanf(raw, "%f", &f); err != nil {
		return meetings.DefaultSweepRefuseRatio
	}
	return f
}

// printSyncSummary renders the post-run banner. Extracted so both
// the success path and the ErrSweepRefused branch can share it.
func printSyncSummary(summary meetings.SyncSummary, apply bool) {
	mode := "DRY RUN"
	if apply {
		mode = "APPLIED"
	}
	fmt.Println()
	fmt.Printf("=========================================================\n")
	fmt.Printf("  Fireflies sync — %s\n", mode)
	fmt.Printf("=========================================================\n")
	fmt.Printf("  Run id:                 %s\n", summary.RunID)
	fmt.Printf("  Seen:                   %d\n", summary.MeetingsSeen)
	fmt.Printf("  Inserted:               %d\n", summary.MeetingsInserted)
	fmt.Printf("  Updated:                %d\n", summary.MeetingsUpdated)
	fmt.Printf("  Failed:                 %d\n", summary.MeetingsFailed)
	fmt.Printf("  Skipped live:           %d\n", summary.MeetingsSkippedLive)
	fmt.Printf("  Ambiguous:              %d\n", summary.MeetingsAmbiguous)
	fmt.Printf("  Unmatched:              %d\n", summary.MeetingsUnmatched)
	// M3.6 sweep line. Always printed so the operator knows
	// the lifecycle status, even when the sweep didn't fire.
	switch {
	case summary.SweepRan:
		fmt.Printf("  Marked unavailable:     %d (sweep ran)\n", summary.MarkedUnavailable)
	case summary.SweepRefused:
		fmt.Printf("  Marked unavailable:     0 (sweep REFUSED — see error message)\n")
	default:
		fmt.Printf("  Marked unavailable:     0 (sweep skipped)\n")
	}
	fmt.Printf("  Duration:               %s\n", summary.CompletedAt.Sub(summary.StartedAt))
	fmt.Println()
	if !apply {
		fmt.Println("  Run with --apply to commit changes.")
	}
}
