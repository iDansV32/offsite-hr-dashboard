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
		fmt.Fprintf(os.Stderr,
			"\nFireflies sync FAILED after %d meetings (run_id=%s): %v\n",
			summary.MeetingsSeen, summary.RunID, err)
		return err
	}

	mode := "DRY RUN"
	if *apply {
		mode = "APPLIED"
	}
	fmt.Println()
	fmt.Printf("=========================================================\n")
	fmt.Printf("  Fireflies sync — %s\n", mode)
	fmt.Printf("=========================================================\n")
	fmt.Printf("  Run id:        %s\n", summary.RunID)
	fmt.Printf("  Seen:          %d\n", summary.MeetingsSeen)
	fmt.Printf("  Inserted:      %d\n", summary.MeetingsInserted)
	fmt.Printf("  Updated:       %d\n", summary.MeetingsUpdated)
	fmt.Printf("  Failed:        %d\n", summary.MeetingsFailed)
	fmt.Printf("  Skipped live:  %d\n", summary.MeetingsSkippedLive)
	fmt.Printf("  Ambiguous:     %d\n", summary.MeetingsAmbiguous)
	fmt.Printf("  Unmatched:     %d\n", summary.MeetingsUnmatched)
	fmt.Printf("  Duration:      %s\n", summary.CompletedAt.Sub(summary.StartedAt))
	fmt.Println()

	if !*apply {
		fmt.Println("  Run with --apply to commit changes.")
	}
	return nil
}
