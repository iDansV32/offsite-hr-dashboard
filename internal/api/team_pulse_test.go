package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// team_pulse_test.go — M4.1 slice E HTTP layer + static tripwires.
//
// Service / API tests:
//   * team with no pulse data → noData=true shape
//   * lead-only team (no active contractors) → needsTeammate=true
//   * aggregate computed from responded ratings only
//   * response-rate denominator = responded + expired
//   * cohort floor suppression (latest-average + trend bar)
//   * lead per-member filter on an active teammate
//   * lead filter on stranger → uniform 404
//   * contractor get → aggregate only, perMemberAvailable=false
//   * contractor passes ?memberId → uniform 404
//   * raw response carries no free-text/value_encrypted/score
//     leakage
//   * team_view audit pair lands per fetch
//   * no pulse_view_content audit rows emitted on team pulse fetch
//
// Static tripwires:
//   * pulse DOM hooks + renderer functions present
//   * no banned vocabulary in pulse section
//   * no new audit purpose string in M4.1 team code

// seedPulseData seeds N responded weekly pulses (and optionally M
// expired-no-response ones) for the supplied contractor. Returns
// the invitation ids in chronological order.
//
// The seed runs under the migration role so it can directly
// insert into pulse_invitations + pulse_responses (RLS is open
// for that role per migration 020).
func seedPulseData(t *testing.T, pool *pgxpool.Pool, leadID, contractorID uuid.UUID, ratings []int, expired int) []uuid.UUID {
	t.Helper()
	ctx := context.Background()
	weeklyTemplate := uuid.MustParse("a17e0001-0000-0000-0000-000000000001")
	weeklyLikertQID := uuid.MustParse("a17e0001-0000-0000-0000-00000000000a")
	now := time.Now().UTC()
	var invs []uuid.UUID

	for i, r := range ratings {
		// All responded invitations land inside the CURRENT
		// ISO week so they fall in the latest trend bucket.
		// Without this, a 5-day spread can straddle the Monday
		// boundary and split the cohort across two buckets —
		// dropping the latest bucket below floor.
		sentAt := now.Add(-time.Hour * time.Duration(i+1))
		expiresAt := sentAt.Add(time.Hour * 24 * 14)
		respondedAt := sentAt.Add(time.Minute * 30)

		var invID uuid.UUID
		token := fmt.Sprintf("%s-%d-%d", contractorID.String()[:8], i, time.Now().UnixNano()%1e9)
		err := pool.QueryRow(ctx, `
			INSERT INTO pulse_invitations
				(person_id, lead_id, template_id, cadence, token_hash,
				 sent_at, expires_at, responded_at, status)
			VALUES ($1, $2, $3, 'weekly', sha256($4::bytea),
			        $5, $6, $7, 'responded')
			RETURNING id`,
			contractorID, leadID, weeklyTemplate, token,
			sentAt, expiresAt, respondedAt,
		).Scan(&invID)
		if err != nil {
			t.Fatalf("seed invitation: %v", err)
		}
		invs = append(invs, invID)

		// Likert response.
		if _, err := pool.Exec(ctx, `
			INSERT INTO pulse_responses
				(invitation_id, question_id, value_int, submitted_at)
			VALUES ($1, $2, $3, $4)`,
			invID, weeklyLikertQID, r, respondedAt,
		); err != nil {
			t.Fatalf("seed response: %v", err)
		}
	}

	// Expired-no-response invitations (sent within window but
	// expired before the contractor replied). These count to
	// the denominator but not the average.
	for i := 0; i < expired; i++ {
		sentAt := now.Add(-time.Hour * 24 * 21)              // 3 weeks ago
		expiresAt := sentAt.Add(time.Hour * 24 * 7)          // expired 2 weeks ago
		token := fmt.Sprintf("%s-exp-%d-%d", contractorID.String()[:8], i, time.Now().UnixNano()%1e9)
		var invID uuid.UUID
		err := pool.QueryRow(ctx, `
			INSERT INTO pulse_invitations
				(person_id, lead_id, template_id, cadence, token_hash,
				 sent_at, expires_at, status)
			VALUES ($1, $2, $3, 'weekly', sha256($4::bytea),
			        $5, $6, 'expired')
			RETURNING id`,
			contractorID, leadID, weeklyTemplate, token,
			sentAt, expiresAt,
		).Scan(&invID)
		if err != nil {
			t.Fatalf("seed expired invitation: %v", err)
		}
		_ = invID
	}
	return invs
}

func teamPulseGet(t *testing.T, srv *httptest.Server, actor, teamID uuid.UUID, memberID string) (int, []byte) {
	t.Helper()
	path := "/api/teams/" + teamID.String() + "/pulse"
	if memberID != "" {
		path += "?memberId=" + memberID
	}
	resp := rawRequest(t, srv, "GET", path, actor, nil)
	defer resp.Body.Close()
	buf, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, buf
}

type pulseDecoded struct {
	Status                  string `json:"status"`
	LatestAverageRating     *float64 `json:"latestAverageRating"`
	LatestAverageSuppressed bool   `json:"latestAverageSuppressed"`
	ResponseRateResponded   int    `json:"responseRateResponded"`
	ResponseRateDenominator int    `json:"responseRateDenominator"`
	TrendSeries             []struct {
		WeekStart  string  `json:"weekStart"`
		Average    float64 `json:"average"`
		Suppressed bool    `json:"suppressed"`
	} `json:"trendSeries"`
	PerMemberAvailable bool `json:"perMemberAvailable"`
	MemberFilterID     string `json:"memberFilterId,omitempty"`
	MemberOptions      []struct {
		PersonID    string `json:"personId"`
		DisplayName string `json:"displayName"`
	} `json:"memberOptions"`
	NeedsTeammate bool `json:"needsTeammate"`
	NoData        bool `json:"noData"`
}

func decodePulse(t *testing.T, body []byte) pulseDecoded {
	t.Helper()
	var p pulseDecoded
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatalf("decode pulse: %v body=%s", err, body)
	}
	return p
}

// TestPulse_NoData: a fresh team has no pulse rows; the lead's
// pulse fetch returns noData=true and zero metrics.
func TestPulse_NoData(t *testing.T) {
	srv, fx := newTestServer(t)
	status, body := teamPulseGet(t, srv, fx.lead1, fx.lead1, "")
	if status != 200 {
		t.Fatalf("status %d body=%s", status, body)
	}
	got := decodePulse(t, body)
	if !got.NoData {
		t.Errorf("noData: got false; want true on empty pulse")
	}
	if got.LatestAverageRating != nil {
		t.Errorf("latestAverageRating: got %v on noData", *got.LatestAverageRating)
	}
}

// TestPulse_NeedsTeammate: a lead with zero active contractors
// returns needsTeammate=true (§5.5).
func TestPulse_NeedsTeammate(t *testing.T) {
	srv, fx := newTestServer(t)
	// End both A and B's relationships so L1 has zero
	// active contractors.
	migPool := openMigrationPool(t)
	defer migPool.Close()
	mustExecAPI(t, migPool, `
		UPDATE relationships SET ended_at = NOW()
		 WHERE lead_id = $1`, fx.lead1)

	status, body := teamPulseGet(t, srv, fx.lead1, fx.lead1, "")
	if status != 200 {
		t.Fatalf("status %d body=%s", status, body)
	}
	got := decodePulse(t, body)
	if !got.NeedsTeammate {
		t.Errorf("needsTeammate: got false; want true on lead-only team")
	}
}

// TestPulse_AggregateLeadAboveFloor: with 5 responded likert
// answers (all rating 4) the latest average is 4.0 and the
// trend's latest bar populates.
func TestPulse_AggregateLeadAboveFloor(t *testing.T) {
	srv, fx := newTestServer(t)
	migPool := openMigrationPool(t)
	defer migPool.Close()
	// 5 responded ratings of 4 from contractor A. Cohort floor = 5.
	seedPulseData(t, migPool, fx.lead1, fx.contractorA, []int{4, 4, 4, 4, 4}, 0)

	status, body := teamPulseGet(t, srv, fx.lead1, fx.lead1, "")
	if status != 200 {
		t.Fatalf("status %d body=%s", status, body)
	}
	got := decodePulse(t, body)
	if got.NoData || got.NeedsTeammate {
		t.Fatalf("unexpected empty state; body=%s", body)
	}
	if got.LatestAverageRating == nil || *got.LatestAverageRating != 4.0 {
		t.Errorf("latestAverageRating: got %v, want 4.0", got.LatestAverageRating)
	}
	if got.ResponseRateResponded != 5 || got.ResponseRateDenominator != 5 {
		t.Errorf("response rate: got %d/%d, want 5/5",
			got.ResponseRateResponded, got.ResponseRateDenominator)
	}
}

// TestPulse_BelowFloorSuppressed: 3 responded ratings < cohort
// floor of 5 → latestAverageRating is null, latestAverageSuppressed
// is true.
func TestPulse_BelowFloorSuppressed(t *testing.T) {
	srv, fx := newTestServer(t)
	migPool := openMigrationPool(t)
	defer migPool.Close()
	seedPulseData(t, migPool, fx.lead1, fx.contractorA, []int{5, 4, 3}, 0)

	status, body := teamPulseGet(t, srv, fx.lead1, fx.lead1, "")
	if status != 200 {
		t.Fatalf("status %d body=%s", status, body)
	}
	got := decodePulse(t, body)
	if got.LatestAverageRating != nil {
		t.Errorf("latestAverageRating: got %v, want nil (below floor)", *got.LatestAverageRating)
	}
	if !got.LatestAverageSuppressed {
		t.Errorf("latestAverageSuppressed: false; want true on below-floor")
	}
}

// TestPulse_ResponseRateDenominator: 2 responded + 3 expired in
// the window → denominator = 5, never-sent doesn't apply (every
// row we seed has sent_at).
func TestPulse_ResponseRateDenominator(t *testing.T) {
	srv, fx := newTestServer(t)
	migPool := openMigrationPool(t)
	defer migPool.Close()
	// 2 responded + 3 expired.
	seedPulseData(t, migPool, fx.lead1, fx.contractorA, []int{4, 4}, 3)

	status, body := teamPulseGet(t, srv, fx.lead1, fx.lead1, "")
	if status != 200 {
		t.Fatalf("status %d body=%s", status, body)
	}
	got := decodePulse(t, body)
	if got.ResponseRateResponded != 2 {
		t.Errorf("responseRateResponded: got %d, want 2", got.ResponseRateResponded)
	}
	if got.ResponseRateDenominator != 5 {
		t.Errorf("responseRateDenominator: got %d, want 5", got.ResponseRateDenominator)
	}
}

// TestPulse_LeadPerMemberFilter: lead requests memberId=
// contractorA → metrics scoped to A only.
func TestPulse_LeadPerMemberFilter(t *testing.T) {
	srv, fx := newTestServer(t)
	migPool := openMigrationPool(t)
	defer migPool.Close()
	// Seed 5 responses from A and 0 from B.
	seedPulseData(t, migPool, fx.lead1, fx.contractorA, []int{4, 4, 4, 4, 4}, 0)

	status, body := teamPulseGet(t, srv, fx.lead1, fx.lead1, fx.contractorA.String())
	if status != 200 {
		t.Fatalf("status %d body=%s", status, body)
	}
	got := decodePulse(t, body)
	if got.MemberFilterID != fx.contractorA.String() {
		t.Errorf("memberFilterId: got %q, want %s", got.MemberFilterID, fx.contractorA)
	}
	if got.LatestAverageRating == nil || *got.LatestAverageRating != 4.0 {
		t.Errorf("filtered avg: got %v, want 4.0", got.LatestAverageRating)
	}
}

// TestPulse_LeadFilterNonMember_404: lead asks for L2's
// contractor C → uniform 404.
func TestPulse_LeadFilterNonMember_404(t *testing.T) {
	srv, fx := newTestServer(t)
	status, body := teamPulseGet(t, srv, fx.lead1, fx.lead1, fx.contractorC.String())
	if status != 404 {
		t.Errorf("status %d body=%s; want 404", status, body)
	}
}

// TestPulse_ContractorGetsAggregateOnly: contractor reads
// /pulse and gets perMemberAvailable=false, empty memberOptions.
func TestPulse_ContractorGetsAggregateOnly(t *testing.T) {
	srv, fx := newTestServer(t)
	migPool := openMigrationPool(t)
	defer migPool.Close()
	seedPulseData(t, migPool, fx.lead1, fx.contractorA, []int{4, 4, 4, 4, 4}, 0)

	status, body := teamPulseGet(t, srv, fx.contractorA, fx.lead1, "")
	if status != 200 {
		t.Fatalf("status %d body=%s", status, body)
	}
	got := decodePulse(t, body)
	if got.PerMemberAvailable {
		t.Errorf("perMemberAvailable: true on contractor surface; want false (§5.4)")
	}
	if len(got.MemberOptions) != 0 {
		t.Errorf("memberOptions: got %d entries on contractor surface; want 0", len(got.MemberOptions))
	}
	// Aggregate still computes.
	if got.LatestAverageRating == nil || *got.LatestAverageRating != 4.0 {
		t.Errorf("contractor aggregate: got %v, want 4.0", got.LatestAverageRating)
	}
}

// TestPulse_ContractorWithMemberId_404: contractor passes a
// teammate id → uniform 404, no per-member data revealed.
func TestPulse_ContractorWithMemberId_404(t *testing.T) {
	srv, fx := newTestServer(t)
	migPool := openMigrationPool(t)
	defer migPool.Close()
	seedPulseData(t, migPool, fx.lead1, fx.contractorB, []int{5, 5, 5, 5, 5}, 0)

	status, body := teamPulseGet(t, srv, fx.contractorA, fx.lead1, fx.contractorB.String())
	if status != 404 {
		t.Errorf("status %d body=%s; want 404 on contractor per-member filter", status, body)
	}
	if !strings.Contains(string(body), `"code":"not_found"`) {
		t.Errorf("uniform envelope: body=%s", body)
	}
}

// TestPulse_RawResponseNoFreeTextLeak: raw bytes from the pulse
// endpoint MUST NOT contain free-text keys or any value_encrypted
// trace. The wire shape was designed to never carry them; this
// test pins the contract at the byte level.
func TestPulse_RawResponseNoFreeTextLeak(t *testing.T) {
	srv, fx := newTestServer(t)
	migPool := openMigrationPool(t)
	defer migPool.Close()
	seedPulseData(t, migPool, fx.lead1, fx.contractorA, []int{4, 4, 4, 4, 4}, 0)

	_, body := teamPulseGet(t, srv, fx.lead1, fx.lead1, "")
	for _, banned := range []string{
		`"freeText"`, `"latestFreeText"`,
		`"valueEncrypted"`, `"body"`,
		`"sentiment"`, `"score"`, `"risk"`,
	} {
		if strings.Contains(string(body), banned) {
			t.Errorf("pulse response leaks %q; body=%s", banned, body)
		}
	}
}

// TestPulse_AuditPair: GET /pulse emits one team_view auth +
// delivery pair.
func TestPulse_AuditPair(t *testing.T) {
	srv, fx := newTestServer(t)
	beforeAuth := countAuditAuth(t, srv, "team", fx.lead1)
	beforeDeliv := countAuditDelivery(t, srv, "team", fx.lead1)
	if status, body := teamPulseGet(t, srv, fx.lead1, fx.lead1, ""); status != 200 {
		t.Fatalf("status %d body=%s", status, body)
	}
	afterAuth := countAuditAuth(t, srv, "team", fx.lead1)
	afterDeliv := countAuditDelivery(t, srv, "team", fx.lead1)
	if afterAuth-beforeAuth != 1 {
		t.Errorf("auth rows delta: %d, want 1", afterAuth-beforeAuth)
	}
	if afterDeliv-beforeDeliv != 1 {
		t.Errorf("delivery rows delta: %d, want 1", afterDeliv-beforeDeliv)
	}
}

// TestPulse_NoFreeTextAuditPurpose: the team pulse fetch MUST
// NOT emit a pulse_view_content audit row.
func TestPulse_NoFreeTextAuditPurpose(t *testing.T) {
	srv, fx := newTestServer(t)
	migPool := openMigrationPool(t)
	defer migPool.Close()
	seedPulseData(t, migPool, fx.lead1, fx.contractorA, []int{4, 4, 4, 4, 4}, 0)

	beforeContent := countAuditAuthByPurpose(t, "pulse_view_content")
	if status, body := teamPulseGet(t, srv, fx.lead1, fx.lead1, ""); status != 200 {
		t.Fatalf("status %d body=%s", status, body)
	}
	afterContent := countAuditAuthByPurpose(t, "pulse_view_content")
	if afterContent != beforeContent {
		t.Errorf("team pulse fetch emitted pulse_view_content audit row: delta %d (forbidden per §A3)",
			afterContent-beforeContent)
	}
}

func countAuditAuthByPurpose(t *testing.T, purpose string) int {
	t.Helper()
	pool, ok := migPoolForTests(t)
	if !ok {
		return 0
	}
	defer pool.Close()
	var n int
	if err := pool.QueryRow(t.Context(),
		`SELECT count(*) FROM audit.read_authorization_decisions WHERE purpose_name = $1`,
		purpose,
	).Scan(&n); err != nil {
		t.Fatalf("count auth by purpose: %v", err)
	}
	return n
}

// ---- static tripwires ----

// TestPulse_StaticTripwire_DOMHooks: pulse panel DOM is present.
func TestPulse_StaticTripwire_DOMHooks(t *testing.T) {
	html := readRepoFile(t, "internal/api/web/index.html")
	required := []string{
		`id="team-view-pulse"`,
		`id="team-view-pulse-average"`,
		`id="team-view-pulse-response-rate"`,
		`id="team-view-pulse-trend"`,
		`id="team-view-pulse-filter"`,
		`id="team-view-pulse-empty"`,
	}
	for _, want := range required {
		if !strings.Contains(html, want) {
			t.Errorf("index.html missing pulse hook %q", want)
		}
	}
}

// TestPulse_StaticTripwire_RenderFunctions: pulse renderer
// symbols present.
func TestPulse_StaticTripwire_RenderFunctions(t *testing.T) {
	js := readRepoFile(t, "internal/api/web/app.js")
	for _, want := range []string{
		`function renderTeamPulse(`,
		`function wireTeamPulseFilter(`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js missing pulse symbol %q", want)
		}
	}
}

// TestPulse_StaticTripwire_NoBannedVocabInPulseSection: pulse
// HTML + JS sections free of banned vocabulary.
func TestPulse_StaticTripwire_NoBannedVocabInPulseSection(t *testing.T) {
	html := readRepoFile(t, "internal/api/web/index.html")
	pulseHTML := sliceBetween(t, html,
		`<!-- M4.1 slice E — Team pulse aggregate.`,
		`</section>`)
	if pulseHTML == "" {
		t.Fatal("pulse HTML section not found")
	}
	js := readRepoFile(t, "internal/api/web/app.js")
	pulseJS := sliceBetween(t, js,
		`// ----- M4.1 slice E — Team pulse -----`,
		`// ----- M4.1 slice D — Kudos -----`)
	if pulseJS == "" {
		t.Fatal("pulse JS section not found")
	}
	banned := []string{
		"ranking", "leaderboard", "sentiment",
		"at-risk", "at_risk",
		"low-performer", "low_performer",
		"top-performer", "top_performer",
		"performance-score", "performance_score",
		"composite-score", "composite_score",
		"engagement-level", "engagement_level",
		"flagged",
		// Phrases used in product copy that could imply ranking:
		"best of", "worst of",
	}
	for _, tok := range banned {
		lower := strings.ToLower(tok)
		if strings.Contains(strings.ToLower(pulseHTML), lower) {
			t.Errorf("pulse HTML section contains forbidden token %q", tok)
		}
		if strings.Contains(strings.ToLower(pulseJS), lower) {
			t.Errorf("pulse JS section contains forbidden token %q", tok)
		}
	}
	// Standalone risk + score as whole words.
	for _, tok := range []string{"risk", "score"} {
		// Use surrounding-space-or-quote-or-punct boundaries to
		// avoid matching legitimate substrings (we don't have
		// any; this is paranoid). Implemented as a simple
		// substring search since the pulse section is small.
		if strings.Contains(strings.ToLower(pulseHTML), tok) {
			t.Errorf("pulse HTML section contains forbidden token %q", tok)
		}
		if strings.Contains(strings.ToLower(pulseJS), tok) {
			t.Errorf("pulse JS section contains forbidden token %q", tok)
		}
	}
}

// TestPulse_StaticTripwire_NoNewAuditPurpose: M4.1 team code
// must not reference a `team_pulse` audit purpose, and the team
// pulse handler must not run under pulse_view_content.
func TestPulse_StaticTripwire_NoNewAuditPurpose(t *testing.T) {
	for _, path := range []string{
		"internal/team/pulse.go",
		"internal/team/types.go",
		"internal/api/team.go",
	} {
		body := readRepoFile(t, path)
		// "team_pulse" as an audit purpose string is the
		// banned shape. The word "team pulse" in prose
		// comments is fine.
		if strings.Contains(body, `"team_pulse"`) {
			t.Errorf("%s contains forbidden audit purpose string \"team_pulse\"", path)
		}
		if strings.Contains(body, `'team_pulse'`) {
			t.Errorf("%s contains forbidden audit purpose string 'team_pulse'", path)
		}
		// pulse_view_content is the M3.2a per-body audit
		// purpose; the team pulse must never reference it.
		if strings.Contains(body, "pulse_view_content") {
			t.Errorf("%s references pulse_view_content (team pulse must never decrypt free-text)", path)
		}
	}
}
