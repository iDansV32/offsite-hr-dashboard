package team

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
)

// pulse.go — M4.1 slice E.
//
// Team-aggregate pulse projection (§5). Three quantities:
//
//   * Latest team average — mean of responded likert answers in
//     the latest weekly window. Suppressed (nil) when the cohort
//     floor of 5 contributing responses is not met.
//   * Response rate — responded / (responded + expired) over
//     the last 8 weeks. Never-sent invitations are NOT in the
//     denominator (§5.1).
//   * 8-week trend series — one bar per week, suppressed below
//     the cohort floor.
//
// No free-text bodies. No sentiment / risk / ranking. Reads
// happen entirely under purpose=team_view, so RLS (migration
// 033) gates row-set visibility to team members and the audit
// shape stays as one team_view auth + delivery pair per fetch
// (A3 binding — no new audit purpose).
//
// Per §5.4: contractors never see per-member metrics. The
// service enforces this at the entry point — any MemberFilterID
// supplied by a contractor returns uniform 404 to keep the
// teammate-data surface closed.

// ReadTeamPulse loads the team's pulse projection, wrapped in
// the audit.ReadRecord two-event protocol under purpose
// team_view. Membership + role gates:
//
//   * Caller MUST be a current member of the team
//     (`assertMembership`); otherwise uniform 404.
//   * If MemberFilterID is set:
//     - Caller MUST be the team's lead (contractor with a
//       member filter → uniform 404 per §5.4).
//     - MemberFilterID MUST be a current active contractor on
//       the team.
//
// The fetcher loads invitation + response rows under
// team_view, filters by lead_id == teamID (the row's lead_id is
// the team identity in v1 per A1), and computes the three
// descriptive metrics. Free-text bodies are never touched.
func ReadTeamPulse(ctx context.Context, pool *pgxpool.Pool, in ReadTeamPulseInput) (*TeamPulse, error) {
	if in.ActorID == uuid.Nil || in.RequestID == uuid.Nil || in.TeamID == uuid.Nil {
		return nil, fmt.Errorf("%w: ActorID + RequestID + TeamID required", ErrInvalidInput)
	}

	var loaded *TeamPulse
	var loadErr error

	decide := func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) {
		p, err := loadTeamPulse(ctx, pool, in)
		if err != nil {
			if errors.Is(err, ErrUniformNotFound) {
				return audit.DenyNoGrant, audit.DeciderExtras{}, nil
			}
			loadErr = err
			return "", audit.DeciderExtras{}, err
		}
		loaded = p
		return audit.Allow, audit.DeciderExtras{}, nil
	}
	fetch := func(_ context.Context) (audit.Outcome, []byte, error) {
		return audit.Delivered, nil, nil
	}

	req := audit.ReadRequest{
		ActorID:     in.ActorID,
		PurposeName: "team_view",
		RequestID:   in.RequestID,
		RecordType:  "team",
		RecordID:    in.TeamID,
	}
	res, err := audit.ReadRecord(ctx, pool, req, decide, fetch)
	if loadErr != nil {
		return nil, loadErr
	}
	if err != nil {
		return nil, fmt.Errorf("team: audited pulse read: %w", err)
	}
	if res == nil || !res.Decision.IsAllow() {
		return nil, ErrUniformNotFound
	}
	if loaded == nil {
		return nil, fmt.Errorf("team: pulse read: allow without payload")
	}
	return loaded, nil
}

// loadTeamPulse is the actual data load. Runs in a single tx
// under purpose=team_view (the migration-033 RLS policies are
// the wall on visibility). The flow:
//
//   1. Membership probe — caller must be on the team.
//   2. Lead / contractor role discrimination (per-member filter
//      is lead-only).
//   3. Active-contractor list — for the member-options dropdown
//      (lead only) AND the lead-only/no-teammate empty-state.
//   4. Pulse invitation + response rows for the last 8 weeks
//      (with the member filter, if set).
//   5. Aggregate computation: weekly buckets, cohort-floor
//      suppression, response-rate denominator (responded +
//      expired only).
func loadTeamPulse(ctx context.Context, pool *pgxpool.Pool, in ReadTeamPulseInput) (*TeamPulse, error) {
	var out *TeamPulse
	err := runTx(ctx, pool, in.ActorID, "team_view", in.RequestID, func(tx pgx.Tx) error {
		if err := assertMembership(ctx, tx, in.ActorID, in.TeamID); err != nil {
			return err
		}
		actorIsLead := in.ActorID == in.TeamID
		if in.MemberFilterID != uuid.Nil {
			// Per §5.4: per-member filter is lead-only in v1.
			// A contractor passing a member id → uniform 404
			// (don't acknowledge the existence of a teammate-
			// data surface).
			if !actorIsLead {
				return ErrUniformNotFound
			}
			// The filter target must be a current active
			// contractor on the team. Anything else → 404.
			if err := assertActiveContractorOf(ctx, tx, in.MemberFilterID, in.TeamID); err != nil {
				return err
			}
		}

		options, err := loadActiveContractorOptions(ctx, tx, in.TeamID)
		if err != nil {
			return err
		}

		pulse := TeamPulse{
			PerMemberAvailable: actorIsLead,
			MemberFilterID:     in.MemberFilterID,
		}
		if actorIsLead {
			pulse.MemberOptions = options
		}

		// Lead-only team (no active contractors). §5.5 — the
		// panel renders "needs at least one teammate to
		// compute." We return the shape without touching pulse
		// tables; the lead's own pulse data is M3.2a's surface,
		// not the team page.
		if len(options) == 0 {
			pulse.NeedsTeammate = true
			out = &pulse
			return nil
		}

		// The window: last 8 calendar weeks (Mon-anchored).
		// We use ISO weeks so a Sunday submission counts to
		// the week ending that Sunday; week 0 is the OLDEST.
		now := time.Now().UTC()
		windowStart := startOfWeek(now).AddDate(0, 0, -7*(teamPulseTrendWeeks-1))

		// Build the SQL filter target set. By default the
		// aggregate runs over every active contractor; with a
		// MemberFilterID we restrict to that contractor.
		var targets []uuid.UUID
		if in.MemberFilterID != uuid.Nil {
			targets = []uuid.UUID{in.MemberFilterID}
		} else {
			for _, o := range options {
				targets = append(targets, o.PersonID)
			}
		}

		invitations, responses, err := loadPulseDataForTargets(ctx, tx, in.TeamID, targets, windowStart)
		if err != nil {
			return err
		}
		if len(invitations) == 0 {
			pulse.NoData = true
			out = &pulse
			return nil
		}

		// Response-rate denominator: invitations with sent_at
		// inside the window that are responded OR expired
		// (status='expired' OR explicit-expires-with-no-
		// response). Never-sent are not in the denominator —
		// but every row we loaded was sent (sent_at is the
		// invitation's defining column), so we're really
		// filtering "responded OR (sent + past-expires-at +
		// no-response)".
		var responded, expiredOrUnresponded int
		for _, inv := range invitations {
			if !inv.SentAt.After(now.Add(-time.Hour * 24 * 7 * teamPulseTrendWeeks)) &&
				inv.SentAt.Before(windowStart) {
				continue
			}
			if inv.RespondedAt != nil {
				responded++
				continue
			}
			// Not responded — but we count it in the
			// denominator only if it has expired (status
			// 'expired' OR expires_at <= now). Never-sent
			// can't happen here (sent_at is NOT NULL).
			if inv.Status == "expired" || (!inv.ExpiresAt.IsZero() && !inv.ExpiresAt.After(now)) {
				expiredOrUnresponded++
			}
		}
		pulse.ResponseRateResponded = responded
		pulse.ResponseRateDenominator = responded + expiredOrUnresponded

		// Weekly bucket pass: per-week sum + count of likert
		// values from responded invitations, mapped onto the 8
		// trend slots. Use the invitation's responded_at as
		// the bucket anchor.
		buckets := make([]weeklyBucket, teamPulseTrendWeeks)
		for i := range buckets {
			buckets[i].WeekStart = windowStart.AddDate(0, 0, 7*i)
		}
		// Group responses by invitation_id for cheap join.
		invByID := make(map[uuid.UUID]*pulseInvitationRow, len(invitations))
		for i := range invitations {
			invByID[invitations[i].ID] = &invitations[i]
		}
		for _, resp := range responses {
			inv, ok := invByID[resp.InvitationID]
			if !ok {
				continue
			}
			if inv.RespondedAt == nil {
				continue // unresponded — doesn't contribute to average
			}
			weekIdx := weekIndexOf(*inv.RespondedAt, windowStart)
			if weekIdx < 0 || weekIdx >= teamPulseTrendWeeks {
				continue
			}
			buckets[weekIdx].sum += resp.LikertValue
			buckets[weekIdx].count++
		}

		// Trend series: project buckets into TeamPulseWeek.
		pulse.TrendSeries = make([]TeamPulseWeek, teamPulseTrendWeeks)
		for i, b := range buckets {
			tw := TeamPulseWeek{WeekStart: b.WeekStart}
			if b.count >= teamPulseCohortFloor {
				tw.Average = float64(b.sum) / float64(b.count)
			} else if b.count > 0 {
				tw.Suppressed = true
			}
			pulse.TrendSeries[i] = tw
		}

		// Latest-average: use the latest non-empty bucket. If
		// it has >= cohort floor, surface the average; if it
		// has any data but below floor, mark suppressed.
		for i := len(buckets) - 1; i >= 0; i-- {
			b := buckets[i]
			if b.count == 0 {
				continue
			}
			if b.count >= teamPulseCohortFloor {
				avg := float64(b.sum) / float64(b.count)
				pulse.LatestAverageRating = &avg
			} else {
				pulse.LatestAverageSuppressed = true
			}
			break
		}

		out = &pulse
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ---- helpers ----

// weeklyBucket is a per-week accumulator. WeekStart is the
// Monday at midnight UTC; sum + count carry the running likert
// values. The cohort-floor check (count >= 5) is applied at
// projection time.
type weeklyBucket struct {
	WeekStart time.Time
	sum       int
	count     int
}

// pulseInvitationRow is the minimal projection the team-pulse
// aggregate needs from pulse_invitations. We deliberately don't
// load token_hash, status enums, or any free-text-related
// metadata.
type pulseInvitationRow struct {
	ID          uuid.UUID
	PersonID    uuid.UUID // contractor
	LeadID      uuid.UUID // team identity
	SentAt      time.Time
	ExpiresAt   time.Time
	RespondedAt *time.Time
	Status      string // "sent" | "expired" | "responded"
}

// pulseResponseRow is the minimal projection for likert
// aggregation. We never SELECT value_encrypted (free-text body).
type pulseResponseRow struct {
	InvitationID uuid.UUID
	LikertValue  int
}

// loadActiveContractorOptions returns the team's current active
// contractors as dropdown options (alphabetical, lead excluded).
// Used by both lead-side filter dropdown and the "no teammate"
// empty-state check.
func loadActiveContractorOptions(ctx context.Context, tx pgx.Tx, teamID uuid.UUID) ([]TeamPulseMemberOption, error) {
	rows, err := tx.Query(ctx, `
		SELECT p.id, p.display_name
		  FROM relationships r
		  JOIN people p ON p.id = r.contractor_id
		 WHERE r.lead_id        = $1
		   AND r.ended_at  IS NULL
		   AND r.redacted_at IS NULL
		   AND p.auth_active = true
		   AND p.role = 'contractor'
		 ORDER BY lower(p.display_name)`,
		teamID,
	)
	if err != nil {
		return nil, fmt.Errorf("team: load contractor options: %w", err)
	}
	defer rows.Close()
	var out []TeamPulseMemberOption
	for rows.Next() {
		var o TeamPulseMemberOption
		if err := rows.Scan(&o.PersonID, &o.DisplayName); err != nil {
			return nil, fmt.Errorf("team: scan contractor option: %w", err)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// assertActiveContractorOf confirms personID is a current
// active contractor on the team whose lead is teamID. Returns
// ErrUniformNotFound on miss — a non-member id is the same
// deny class as a cross-team probe.
func assertActiveContractorOf(ctx context.Context, tx pgx.Tx, personID, teamID uuid.UUID) error {
	var ok bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM relationships r
			 WHERE r.lead_id        = $1
			   AND r.contractor_id  = $2
			   AND r.ended_at  IS NULL
			   AND r.redacted_at IS NULL
		)`,
		teamID, personID,
	).Scan(&ok)
	if err != nil {
		return fmt.Errorf("team: probe active contractor: %w", err)
	}
	if !ok {
		return ErrUniformNotFound
	}
	return nil
}

// loadPulseDataForTargets loads invitations + responses for the
// supplied contractor ids, scoped to the team (the row's
// lead_id) and the trend window. We pull invitations first and
// then responses joined by invitation_id; the migration-033 RLS
// policies gate both reads to team-member visibility.
//
// Returns invitations + likert responses (value_int) only.
// value_encrypted (free-text) is never read on this path.
func loadPulseDataForTargets(ctx context.Context, tx pgx.Tx, teamID uuid.UUID, targets []uuid.UUID, windowStart time.Time) ([]pulseInvitationRow, []pulseResponseRow, error) {
	if len(targets) == 0 {
		return nil, nil, nil
	}
	// Pulse invitations: filter by lead_id (team identity in v1)
	// AND person_id ANY(targets) AND sent_at >= windowStart.
	// status='expired' OR responded_at IS NOT NULL OR
	// (status='sent' AND expires_at <= NOW()) all count toward
	// the denominator computation later; this query loads
	// everything sent in the window.
	rows, err := tx.Query(ctx, `
		SELECT id, person_id, lead_id, sent_at, expires_at, responded_at, status::text
		  FROM pulse_invitations
		 WHERE lead_id = $1
		   AND person_id = ANY($2)
		   AND sent_at >= $3
		   AND redacted_at IS NULL`,
		teamID, targets, windowStart,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("team: load pulse invitations: %w", err)
	}
	var invs []pulseInvitationRow
	for rows.Next() {
		var r pulseInvitationRow
		var respondedAt *time.Time
		if err := rows.Scan(&r.ID, &r.PersonID, &r.LeadID, &r.SentAt, &r.ExpiresAt, &respondedAt, &r.Status); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("team: scan invitation: %w", err)
		}
		r.RespondedAt = respondedAt
		invs = append(invs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("team: iterate invitations: %w", err)
	}

	if len(invs) == 0 {
		return nil, nil, nil
	}
	invIDs := make([]uuid.UUID, 0, len(invs))
	for _, r := range invs {
		invIDs = append(invIDs, r.ID)
	}

	// Pulse responses: load only likert (value_int) values for
	// the invitations we found. value_encrypted (free-text) is
	// deliberately NOT in the SELECT list.
	rows, err = tx.Query(ctx, `
		SELECT r.invitation_id, r.value_int
		  FROM pulse_responses r
		  JOIN pulse_questions q ON q.id = r.question_id
		 WHERE r.invitation_id = ANY($1)
		   AND r.redacted_at IS NULL
		   AND q.kind = 'likert_1_5'
		   AND r.value_int IS NOT NULL`,
		invIDs,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("team: load pulse responses: %w", err)
	}
	defer rows.Close()
	var resps []pulseResponseRow
	for rows.Next() {
		var rr pulseResponseRow
		if err := rows.Scan(&rr.InvitationID, &rr.LikertValue); err != nil {
			return nil, nil, fmt.Errorf("team: scan response: %w", err)
		}
		resps = append(resps, rr)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("team: iterate responses: %w", err)
	}

	// Stable ordering for deterministic aggregates (test-
	// friendly; the math doesn't depend on order, but assertions
	// against fixture slices do).
	sort.Slice(invs, func(i, j int) bool {
		return invs[i].SentAt.Before(invs[j].SentAt)
	})
	return invs, resps, nil
}

// startOfWeek returns the start (Monday 00:00:00) of the week
// containing t, in UTC.
func startOfWeek(t time.Time) time.Time {
	t = t.UTC()
	wd := int(t.Weekday())
	if wd == 0 {
		wd = 7 // Sunday → 7 so Monday is day 1 of the week
	}
	day := t.AddDate(0, 0, -(wd - 1))
	return time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
}

// weekIndexOf returns the integer offset (0..N-1) of t's week
// from windowStart's week. Returns -1 if t is before
// windowStart. Caller filters out-of-range indices.
func weekIndexOf(t, windowStart time.Time) int {
	tw := startOfWeek(t)
	ws := startOfWeek(windowStart)
	diff := tw.Sub(ws)
	return int(diff.Hours() / 24 / 7)
}
