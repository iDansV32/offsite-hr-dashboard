package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"offsite.com/hr-dashboard/internal/meetings"
)

// syncRunner is the small interface the loop depends on so the
// loop itself is testable without a real DB / Fireflies. The
// production runner calls meetings.Sync; tests inject a stub
// that records calls and returns canned summaries.
type syncRunner interface {
	RunOnce(ctx context.Context) (meetings.SyncSummary, error)
}

// scheduler runs the sync loop. Constructed from Config + a
// runner + a logger; tests can drive RunLoop directly with a
// fake runner + a short interval + a quickly-cancelled context.
type scheduler struct {
	runner   syncRunner
	logger   *slog.Logger
	interval time.Duration
}

// RunLoop executes one sync immediately, then ticks on the
// configured interval, until the context is cancelled. Errors
// (any class — sync failure, sweep refusal, Fireflies 5xx, auth
// failure) are LOGGED and the loop continues to the next tick.
// Per M3.7 §6 + amendment 3: a daemon does NOT crash-loop on
// per-cycle errors; the M3.5 stale-badge is the v1 operator
// signal.
//
// Returns nil on graceful shutdown (ctx cancelled between or
// during a sync). The scheduler's process-level exit code is
// always zero from RunLoop's perspective; boot-time config
// failures are the only non-zero exit path.
func (s *scheduler) RunLoop(ctx context.Context) error {
	s.logger.Info("scheduler_started",
		slog.Duration("interval", s.interval),
	)
	for {
		if ctx.Err() != nil {
			s.logger.Info("scheduler_stopped", slog.String("reason", "context_cancelled"))
			return nil
		}
		s.runOneCycle(ctx)
		// Sleep until next tick OR exit if ctx cancels mid-sleep.
		// Using a fresh timer per iteration keeps the loop simple
		// and avoids the time.Ticker drift surprises around long-
		// running syncs (a sync that takes 10min on a 15min
		// interval would not get a "make-up" tick; we just wait
		// 15min after the sync ends).
		select {
		case <-ctx.Done():
			s.logger.Info("scheduler_stopped", slog.String("reason", "context_cancelled_during_sleep"))
			return nil
		case <-time.After(s.interval):
			// Next iteration.
		}
	}
}

// runOneCycle invokes the runner once and logs the outcome. All
// error classes are absorbed; the loop continues regardless.
//
// The log line carries counts (meetings_seen, marked_unavailable,
// etc.) but never meeting titles, participant emails, or
// Fireflies URLs (constraint 9 binding, mirrors M3.6's
// fireflies_sync_swept log).
func (s *scheduler) runOneCycle(ctx context.Context) {
	start := time.Now()
	summary, err := s.runner.RunOnce(ctx)
	durMS := time.Since(start).Milliseconds()

	// Common attrs for both success + failure log lines.
	attrs := []any{
		slog.String("run_id", summary.RunID.String()),
		slog.Int64("duration_ms", durMS),
		slog.Int("meetings_seen", summary.MeetingsSeen),
		slog.Int("meetings_inserted", summary.MeetingsInserted),
		slog.Int("meetings_updated", summary.MeetingsUpdated),
		slog.Int("meetings_failed", summary.MeetingsFailed),
		slog.Int("meetings_skipped_live", summary.MeetingsSkippedLive),
		slog.Int("meetings_ambiguous", summary.MeetingsAmbiguous),
		slog.Int("meetings_unmatched", summary.MeetingsUnmatched),
		slog.Bool("sweep_ran", summary.SweepRan),
		slog.Bool("sweep_refused", summary.SweepRefused),
		slog.Int("marked_unavailable", summary.MarkedUnavailable),
	}
	if err != nil {
		// Classify the error class for the log line. Sweep
		// refusal is a known shape (M3.6); other errors stay
		// generic. Either way we log + continue.
		errorClass := "sync_failed"
		if errors.Is(err, meetings.ErrSweepRefused) {
			errorClass = "sweep_refused"
		}
		attrs = append(attrs,
			slog.String("error_class", errorClass),
			slog.String("err", err.Error()),
		)
		s.logger.Error("scheduler_cycle_failed", attrs...)
		return
	}
	s.logger.Info("scheduler_cycle_ok", attrs...)
}
