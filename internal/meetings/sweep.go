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

// DefaultSweepRefuseRatio is the proportion of available rows that
// can be swept in a single sync run before the sanity gate refuses.
// At exactly the ratio the sweep is allowed; strictly above is
// refused (design §5, amendment 2 boundary semantics).
const DefaultSweepRefuseRatio = 0.5

// ErrSweepRefused is returned from Sync when the sanity gate
// refuses the end-of-run sweep. The CLI converts this to a
// non-zero exit so an operator notices that the mirror-on-deletion
// lifecycle did not complete, even though the metadata ingest
// itself may have succeeded (amendment 1, binding).
//
// Use errors.Is to detect this; callers should not parse strings.
var ErrSweepRefused = errors.New("meetings: sweep refused by sanity gate")

// sweepResult captures what happened during one end-of-run sweep
// invocation. The fields feed straight into SyncSummary so the
// CLI's exit banner and structured logs can surface the outcome.
type sweepResult struct {
	Ran              bool // true iff the UPDATE actually ran (no refusal, no skip)
	Refused          bool // true iff the sanity gate refused
	MarkedUnavailable int  // rows the UPDATE flipped
	Candidates       int  // rows the WHERE clause matched (== MarkedUnavailable on success)
	TotalAvailable   int  // denominator for the refusal ratio
}

// markUnavailableAfterSync runs the M3.6 end-of-sync sweep. Contract
// (binding from the design doc):
//
//   - Runs in ONE transaction as the service principal so the COUNT
//     and the UPDATE see a consistent snapshot.
//   - Sanity-gates first: if candidates / total_available is strictly
//     greater than refuseRatio, refuse (no UPDATE, log warning,
//     return ErrSweepRefused). The "exactly at threshold" case is
//     allowed (amendment 2).
//   - Otherwise runs the UPDATE flipping all matching rows to
//     availability_status='unavailable' with unavailable_since=now.
//   - Emits exactly one structured log line, carrying counts +
//     run_id + sync_start_time. NO meeting titles, NO participant
//     emails, NO Fireflies URLs (constraint 9).
//
// totalAvailable is computed BEFORE the UPDATE so the denominator
// reflects the pre-sweep state. Otherwise a successful sweep that
// flips N rows would have its denominator drop by N, distorting
// future runs' interpretation if anyone reads the log line.
//
// Empty corpus (totalAvailable=0): the predicate
// "candidates > ratio * 0 = 0" is false when candidates is also 0
// (which it must be in an empty corpus), so the sweep is allowed
// vacuously. No rows swept. SweepRan=true. This is the right
// behaviour — there's nothing dishonest about "no meetings yet."
//
// Single-meeting corpus where the only meeting was deleted:
// candidates=1, totalAvailable=1, ratio=0.5 → 1 > 0.5 → refused.
// The operator can override with HR_FIREFLIES_SWEEP_REFUSE_RATIO=1.0.
// Documented in the design doc; this is the trade-off of the strict
// ratio gate (it's over-cautious for tiny corpora).
func markUnavailableAfterSync(
	ctx context.Context,
	pool *pgxpool.Pool,
	actorID uuid.UUID,
	syncStartTime time.Time,
	refuseRatio float64,
	logger *slog.Logger,
	runID uuid.UUID,
	now time.Time,
) (sweepResult, error) {
	if refuseRatio < 0 || refuseRatio > 1 {
		return sweepResult{}, fmt.Errorf("meetings: sweep refuse ratio %v outside [0,1]", refuseRatio)
	}

	var result sweepResult

	err := runTx(ctx, pool, actorID, "fireflies_ingest", uuid.New(), func(tx pgx.Tx) error {
		// Snapshot the denominator BEFORE any UPDATE so the
		// log line + summary reflect the pre-sweep state.
		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*) FROM meeting_records WHERE availability_status = 'available'`,
		).Scan(&result.TotalAvailable); err != nil {
			return fmt.Errorf("count total available: %w", err)
		}

		// Candidates: rows we'd flip. Same predicate as the
		// eventual UPDATE so the count is accurate.
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM meeting_records
			WHERE last_seen_at < $1
			  AND availability_status = 'available'`,
			syncStartTime,
		).Scan(&result.Candidates); err != nil {
			return fmt.Errorf("count candidates: %w", err)
		}

		// Sanity gate. Strict-greater is the refusal predicate
		// (amendment 2 boundary semantics): at the threshold,
		// allowed; above, refused. The float comparison is fine
		// here because TotalAvailable is bounded by row count
		// and refuseRatio is bounded in [0,1] — no near-edge
		// precision issues at any plausible scale.
		if result.TotalAvailable > 0 &&
			float64(result.Candidates) > refuseRatio*float64(result.TotalAvailable) {
			result.Refused = true
			logger.Warn("fireflies_sync_sweep_refused",
				slog.String("run_id", runID.String()),
				slog.String("reason", "implausible_count"),
				slog.Int("candidates", result.Candidates),
				slog.Int("total_available", result.TotalAvailable),
				slog.Float64("threshold", refuseRatio),
				slog.String("sync_start_time", syncStartTime.Format(time.RFC3339)),
			)
			// Returning nil here so the tx commits the
			// COUNT-only view of the world. The caller still
			// gets ErrSweepRefused from the outer wrap.
			return nil
		}

		// Run the UPDATE. CommandTag.RowsAffected() is the
		// authoritative count of flipped rows. Should equal
		// result.Candidates (we just counted them inside this
		// same tx); we record both for log-line honesty so a
		// future bug that diverges them is observable.
		tag, err := tx.Exec(ctx, `
			UPDATE meeting_records
			SET availability_status = 'unavailable',
			    unavailable_since   = $1
			WHERE last_seen_at < $2
			  AND availability_status = 'available'`,
			now, syncStartTime,
		)
		if err != nil {
			return fmt.Errorf("mark unavailable: %w", err)
		}
		result.MarkedUnavailable = int(tag.RowsAffected())
		result.Ran = true
		return nil
	})
	if err != nil {
		return sweepResult{}, err
	}

	if result.Refused {
		return result, ErrSweepRefused
	}

	logger.Info("fireflies_sync_swept",
		slog.String("run_id", runID.String()),
		slog.Int("candidates", result.Candidates),
		slog.Int("marked_unavailable", result.MarkedUnavailable),
		slog.Int("total_available", result.TotalAvailable),
		slog.String("sync_start_time", syncStartTime.Format(time.RFC3339)),
	)
	return result, nil
}
