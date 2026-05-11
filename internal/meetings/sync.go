package meetings

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// defaultServiceActorID is the deterministic UUID of the service
// principal seeded by migration 018. The sync CLI defaults to this
// value; operators may override via HR_FIREFLIES_SERVICE_ACTOR_ID for
// multi-tenant deployments.
var defaultServiceActorID = uuid.MustParse("5e7e1ce0-0000-0000-0000-000000000001")

// DefaultServiceActorID returns the canonical service-principal UUID.
// Exported so callers can pre-bind app.actor_id in their own
// transactions without import-cycle gymnastics with the CLI.
func DefaultServiceActorID() uuid.UUID { return defaultServiceActorID }

// SyncOptions configures one sync run.
type SyncOptions struct {
	// ActorID is the service principal id. Defaults to
	// DefaultServiceActorID when uuid.Nil.
	ActorID uuid.UUID

	// FromDate / ToDate scope the Fireflies-side query. A zero
	// FromDate falls back to a "since the last successful sweep"
	// high-water mark inside the sync; ToDate zero means "no upper
	// bound, fetch through the present."
	FromDate time.Time
	ToDate   time.Time

	// PageSize controls the Fireflies `limit` parameter. Defaults to
	// 50 (the documented maximum). Reduce in tests.
	PageSize int

	// MaxMeetings caps the total number of transcripts processed in
	// a single run. Zero = unlimited. Useful for CI runs and for
	// avoiding long-running first imports on backfill.
	MaxMeetings int

	// DryRun skips all writes; the run still logs what would be
	// inserted/updated. Defaults to false.
	DryRun bool

	// Logger receives one structured log line per page and one per
	// meeting. Defaults to slog.Default().
	Logger *slog.Logger

	// Clock is the source for "now" timestamps written to
	// last_seen_at / ingested_at. Defaults to time.Now. Tests
	// substitute a deterministic clock.
	Clock func() time.Time
}

// SyncSummary is the per-run counters surfaced to the CLI's exit
// banner and to monitoring. RunID is the correlation key threaded
// through every log line.
type SyncSummary struct {
	RunID                   uuid.UUID
	StartedAt               time.Time
	CompletedAt             time.Time
	MeetingsSeen            int
	MeetingsInserted        int
	MeetingsUpdated         int
	MeetingsSkippedLive     int
	MeetingsFailed          int
	MeetingsAmbiguous       int
	MeetingsUnmatched       int
}

// Sync runs one Fireflies sync pass. Pagination uses the documented
// offset shape (limit / skip). Each meeting is upserted via
// INSERT ... ON CONFLICT (fireflies_meeting_id) DO UPDATE — re-running
// over the same window is safe. The function returns a summary
// regardless of partial failures: a single bad transcript does not
// abort the whole sweep.
func Sync(
	ctx context.Context,
	pool *pgxpool.Pool,
	client FirefliesClient,
	opts SyncOptions,
) (SyncSummary, error) {
	if client == nil {
		return SyncSummary{}, errors.New("meetings: Sync requires client")
	}
	if pool == nil {
		return SyncSummary{}, errors.New("meetings: Sync requires pool")
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	clock := opts.Clock
	if clock == nil {
		clock = time.Now
	}
	actor := opts.ActorID
	if actor == uuid.Nil {
		actor = defaultServiceActorID
	}
	pageSize := opts.PageSize
	if pageSize <= 0 {
		pageSize = 50
	}

	summary := SyncSummary{
		RunID:     uuid.New(),
		StartedAt: clock().UTC(),
	}
	logger.Info("fireflies_sync_started",
		slog.String("run_id", summary.RunID.String()),
		slog.String("from_date", isoOrEmpty(opts.FromDate)),
		slog.String("to_date", isoOrEmpty(opts.ToDate)),
		slog.Int("page_size", pageSize),
		slog.Bool("dry_run", opts.DryRun),
	)

	skip := 0
	for {
		if opts.MaxMeetings > 0 && summary.MeetingsSeen >= opts.MaxMeetings {
			break
		}
		askLimit := pageSize
		if opts.MaxMeetings > 0 {
			remaining := opts.MaxMeetings - summary.MeetingsSeen
			if remaining < askLimit {
				askLimit = remaining
			}
		}

		page, err := client.ListTranscripts(ctx, ListTranscriptsParams{
			Limit:    askLimit,
			Skip:     skip,
			FromDate: opts.FromDate,
			ToDate:   opts.ToDate,
		})
		if err != nil {
			logger.Error("fireflies_sync_page_failed",
				slog.String("run_id", summary.RunID.String()),
				slog.Int("page_skip", skip),
				slog.String("err", err.Error()),
			)
			return summary, fmt.Errorf("meetings: page skip=%d: %w", skip, err)
		}
		if len(page) == 0 {
			break
		}
		summary.MeetingsSeen += len(page)
		pageInserted, pageUpdated, pageFailed, pageSkippedLive, pageAmbiguous, pageUnmatched :=
			processPage(ctx, pool, page, actor, opts.DryRun, clock, logger, summary.RunID)
		summary.MeetingsInserted += pageInserted
		summary.MeetingsUpdated += pageUpdated
		summary.MeetingsFailed += pageFailed
		summary.MeetingsSkippedLive += pageSkippedLive
		summary.MeetingsAmbiguous += pageAmbiguous
		summary.MeetingsUnmatched += pageUnmatched

		logger.Info("fireflies_sync_page",
			slog.String("run_id", summary.RunID.String()),
			slog.Int("page_skip", skip),
			slog.Int("page_count", len(page)),
			slog.Int("inserted", pageInserted),
			slog.Int("updated", pageUpdated),
			slog.Int("failed", pageFailed),
			slog.Int("skipped_live", pageSkippedLive),
		)

		if len(page) < askLimit {
			break
		}
		skip += askLimit
	}

	summary.CompletedAt = clock().UTC()
	logger.Info("fireflies_sync_completed",
		slog.String("run_id", summary.RunID.String()),
		slog.Int("seen", summary.MeetingsSeen),
		slog.Int("inserted", summary.MeetingsInserted),
		slog.Int("updated", summary.MeetingsUpdated),
		slog.Int("failed", summary.MeetingsFailed),
		slog.Int("skipped_live", summary.MeetingsSkippedLive),
		slog.Int("ambiguous", summary.MeetingsAmbiguous),
		slog.Int("unmatched", summary.MeetingsUnmatched),
		slog.Duration("duration", summary.CompletedAt.Sub(summary.StartedAt)),
	)
	return summary, nil
}

func processPage(
	ctx context.Context,
	pool *pgxpool.Pool,
	page []FirefliesTranscript,
	actor uuid.UUID,
	dryRun bool,
	clock func() time.Time,
	logger *slog.Logger,
	runID uuid.UUID,
) (inserted, updated, failed, skippedLive, ambiguous, unmatched int) {
	for _, t := range page {
		if t.IsLive {
			skippedLive++
			logger.Debug("fireflies_sync_meeting_skipped_live",
				slog.String("run_id", runID.String()),
				slog.String("fireflies_id", t.ID),
			)
			continue
		}
		ins, upd, ambig, unmat, err := processOne(ctx, pool, t, actor, dryRun, clock())
		switch {
		case err != nil:
			failed++
			logger.Error("fireflies_sync_meeting_failed",
				slog.String("run_id", runID.String()),
				slog.String("fireflies_id", t.ID),
				slog.String("err", err.Error()),
			)
		default:
			inserted += ins
			updated += upd
			if ambig {
				ambiguous++
			}
			if unmat {
				unmatched++
			}
			action := "updated"
			if ins == 1 {
				action = "inserted"
			}
			if dryRun {
				action = "dry_run"
			}
			logger.Info("fireflies_sync_meeting",
				slog.String("run_id", runID.String()),
				slog.String("fireflies_id", t.ID),
				slog.String("action", action),
				slog.String("mapping_status", classifyMappingForLog(ambig, unmat)),
			)
		}
	}
	return
}

func classifyMappingForLog(ambig, unmatched bool) string {
	switch {
	case ambig:
		return "ambiguous"
	case unmatched:
		return "unmatched"
	default:
		return "matched"
	}
}

// processOne classifies + upserts a single transcript inside one
// transaction. Returns the action counters and ambig/unmatched flags
// for the run-level summary.
func processOne(
	ctx context.Context,
	pool *pgxpool.Pool,
	t FirefliesTranscript,
	actor uuid.UUID,
	dryRun bool,
	now time.Time,
) (inserted, updated int, ambiguous, unmatched bool, err error) {
	requestID := uuid.New()
	err = runTx(ctx, pool, actor, "fireflies_ingest", requestID, func(tx pgx.Tx) error {
		c, classifyErr := Classify(ctx, tx, t)
		if classifyErr != nil {
			return classifyErr
		}
		ambiguous = c.MappingStatus == MappingAmbiguous
		unmatched = c.MappingStatus == MappingUnmatched

		if dryRun {
			return nil
		}

		ins, upd, applyErr := applyUpsert(ctx, tx, c, now)
		if applyErr != nil {
			return applyErr
		}
		inserted = ins
		updated = upd
		return nil
	})
	return
}

// applyUpsert runs the meeting_records upsert and refreshes the
// participant set. INSERT ... ON CONFLICT DO UPDATE keys on
// fireflies_meeting_id (UNIQUE). The UPDATE refreshes the mutable
// fields the sync owns: last_seen_at, availability, classification,
// organizer name, participant-derived fields, and the metadata fields
// that can legitimately change (title, started_at, duration,
// organizer_email, fireflies_url, meeting_link).
//
// Returns (1, 0) on insert and (0, 1) on update — derived from the
// xmax system column trick: xmax = 0 iff this row was just inserted.
func applyUpsert(
	ctx context.Context,
	tx pgx.Tx,
	c ClassifiedMeeting,
	now time.Time,
) (inserted, updated int, err error) {
	var subjectArg any
	if c.SubjectPersonID != uuid.Nil {
		subjectArg = c.SubjectPersonID
	}
	var durationArg any
	if c.DurationMinutes > 0 {
		durationArg = c.DurationMinutes
	}
	var meetingLinkArg, organizerNameArg, organizerEmailArg any
	if c.MeetingLink != "" {
		meetingLinkArg = c.MeetingLink
	}
	if c.OrganizerName != "" {
		organizerNameArg = c.OrganizerName
	}
	if c.OrganizerEmail != "" {
		organizerEmailArg = c.OrganizerEmail
	}

	var meetingID uuid.UUID
	var wasInserted bool
	err = tx.QueryRow(ctx, `
		INSERT INTO meeting_records (
			fireflies_meeting_id,
			subject_person_id,
			started_at,
			duration_minutes,
			title,
			organizer_email,
			organizer_name,
			fireflies_url,
			meeting_link,
			meeting_type,
			mapping_status,
			availability_status,
			last_seen_at,
			ingested_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::meeting_type, $11::meeting_mapping_status, 'available', $12, $12)
		ON CONFLICT (fireflies_meeting_id) DO UPDATE SET
			subject_person_id   = EXCLUDED.subject_person_id,
			started_at          = EXCLUDED.started_at,
			duration_minutes    = EXCLUDED.duration_minutes,
			title               = EXCLUDED.title,
			organizer_email     = EXCLUDED.organizer_email,
			organizer_name      = EXCLUDED.organizer_name,
			fireflies_url       = EXCLUDED.fireflies_url,
			meeting_link        = EXCLUDED.meeting_link,
			meeting_type        = EXCLUDED.meeting_type,
			mapping_status      = EXCLUDED.mapping_status,
			availability_status = 'available',
			unavailable_since   = NULL,
			last_seen_at        = EXCLUDED.last_seen_at
		RETURNING id, (xmax = 0)`,
		c.FirefliesMeetingID,
		subjectArg,
		c.StartedAt,
		durationArg,
		c.Title,
		organizerEmailArg,
		organizerNameArg,
		c.FirefliesURL,
		meetingLinkArg,
		string(c.MeetingType),
		string(c.MappingStatus),
		now,
	).Scan(&meetingID, &wasInserted)
	if err != nil {
		return 0, 0, fmt.Errorf("upsert meeting_records: %w", err)
	}

	// Participant set: delete and reinsert. Attendee changes between
	// syncs (added / removed participants) are handled cleanly by
	// rebuilding the set; the table is tiny (a handful of rows per
	// meeting), so the simplicity wins over a diff.
	if _, err := tx.Exec(ctx,
		`DELETE FROM meeting_participants WHERE meeting_record_id = $1`,
		meetingID,
	); err != nil {
		return 0, 0, fmt.Errorf("clear participants: %w", err)
	}
	for _, p := range c.Participants {
		var personArg, displayArg any
		if p.PersonID != uuid.Nil {
			personArg = p.PersonID
		}
		if p.DisplayName != "" {
			displayArg = p.DisplayName
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO meeting_participants
				(meeting_record_id, email, display_name, person_id, is_internal, is_organizer)
			VALUES ($1, $2, $3, $4, $5, $6)`,
			meetingID, p.Email, displayArg, personArg, p.IsInternal, p.IsOrganizer,
		); err != nil {
			return 0, 0, fmt.Errorf("insert participant %s: %w", p.Email, err)
		}
	}

	if wasInserted {
		return 1, 0, nil
	}
	return 0, 1, nil
}

func isoOrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
