package team_test

// Service-layer tests for internal/team (audit PR-D). The API-layer
// tests in internal/api/team_test.go + kudos_test.go already pin the
// HTTP shapes, byte-identical 404s, and per-route audit deltas; this
// file pins the SERVICE contract from Doc 3's team read/write rows:
// exact decision + outcome codes on audit rows, keyed by request_id,
// for reads (team_view) and kudos writes (team_kudos_write).

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/team"
	"offsite.com/hr-dashboard/internal/testharness"
)

type teamFixture struct {
	lead        uuid.UUID
	otherLead   uuid.UUID
	contractorA uuid.UUID
	contractorB uuid.UUID
}

// seedTeamFixture inserts one lead with two active contractors plus a
// rosterless second lead, via the migration role (no RLS). UUID-suffixed
// emails so runs don't collide on the people email index.
func seedTeamFixture(ctx context.Context, t *testing.T, pool *pgxpool.Pool) *teamFixture {
	t.Helper()
	suffix := uuid.New().String()[:8]
	insert := func(role, name string) uuid.UUID {
		var id uuid.UUID
		err := pool.QueryRow(ctx, `
			INSERT INTO people (role, display_name, identity_source, email)
			VALUES ($1, $2, 'magic_link', $3) RETURNING id`,
			role, name+" "+suffix, fmt.Sprintf("%s-%s@example.com", name, suffix),
		).Scan(&id)
		if err != nil {
			t.Fatalf("insert person %s: %v", name, err)
		}
		return id
	}
	f := &teamFixture{
		lead:        insert("lead", "tlead"),
		otherLead:   insert("lead", "tother"),
		contractorA: insert("contractor", "tca"),
		contractorB: insert("contractor", "tcb"),
	}
	for _, c := range []uuid.UUID{f.contractorA, f.contractorB} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO relationships (contractor_id, lead_id) VALUES ($1, $2)`,
			c, f.lead,
		); err != nil {
			t.Fatalf("insert relationship: %v", err)
		}
	}
	return f
}

func countRows(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", sql, err)
	}
	return n
}

// TestTeamService_LeadReadsOwnPod_AuditPair: the self-scoped pod read
// by a lead is allowed and lands exactly one authorization row
// (decision=allow, record_type=team) plus one delivery row
// (outcome=delivered), joined by the caller's request_id (Doc 3 team
// read rows; Doc 1 principle 6).
func TestTeamService_LeadReadsOwnPod_AuditPair(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	f := seedTeamFixture(ctx, t, h.Migration)

	reqID := uuid.New()
	pod, err := team.ReadOwnPodAudited(ctx, h.App, team.PodInput{ActorID: f.lead, RequestID: reqID})
	if err != nil {
		t.Fatalf("ReadOwnPodAudited: %v", err)
	}
	if pod.TeamID != f.lead {
		t.Errorf("teamId: got %s, want the lead person id %s (Doc 3: teamId IS the lead id)", pod.TeamID, f.lead)
	}
	if pod.MemberCount != 3 {
		t.Errorf("member count: got %d, want 3 (lead + two contractors)", pod.MemberCount)
	}
	if pod.NoActiveTeam {
		t.Error("NoActiveTeam must be false for a lead with an active roster")
	}

	if n := countRows(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_authorization_decisions
		WHERE request_id = $1 AND actor_id = $2 AND purpose_name = 'team_view'
		  AND record_type = 'team' AND record_id = $3 AND decision = 'allow'`,
		reqID, f.lead, f.lead); n != 1 {
		t.Errorf("authorization rows: got %d, want exactly 1 allow", n)
	}
	if n := countRows(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_delivery_results
		WHERE request_id = $1 AND outcome = 'delivered'`,
		reqID); n != 1 {
		t.Errorf("delivery rows: got %d, want exactly 1 delivered", n)
	}
}

// TestTeamService_CrossLeadProbe_DenyAuthRowOnly: an explicit read of
// another lead's team returns the uniform sentinel, writes ONE
// deny_no_grant authorization row pinned to the PROBED team id, and
// writes NO delivery row (Doc 3: "auth row with the PROBED teamId; no
// delivery row"). A random-UUID probe must yield the identical
// sentinel error, so the service layer cannot leak existence.
func TestTeamService_CrossLeadProbe_DenyAuthRowOnly(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	f := seedTeamFixture(ctx, t, h.Migration)

	reqID := uuid.New()
	_, errCross := team.ReadExplicitPodAudited(ctx, h.App, team.PodInput{
		ActorID: f.lead, RequestID: reqID, TeamID: f.otherLead,
	})
	if !errors.Is(errCross, team.ErrUniformNotFound) {
		t.Fatalf("cross-lead probe: got %v, want ErrUniformNotFound", errCross)
	}

	_, errRandom := team.ReadExplicitPodAudited(ctx, h.App, team.PodInput{
		ActorID: f.lead, RequestID: uuid.New(), TeamID: uuid.New(),
	})
	if !errors.Is(errRandom, team.ErrUniformNotFound) {
		t.Fatalf("random-uuid probe: got %v, want ErrUniformNotFound", errRandom)
	}
	if errCross.Error() != errRandom.Error() {
		t.Errorf("deny sentinels differ between existing (%q) and random (%q) team probes", errCross, errRandom)
	}

	if n := countRows(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_authorization_decisions
		WHERE request_id = $1 AND actor_id = $2 AND purpose_name = 'team_view'
		  AND record_type = 'team' AND record_id = $3 AND decision = 'deny_no_grant'`,
		reqID, f.lead, f.otherLead); n != 1 {
		t.Errorf("deny authorization rows (probed teamId pinned): got %d, want 1", n)
	}
	if n := countRows(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_delivery_results WHERE request_id = $1`,
		reqID); n != 0 {
		t.Errorf("delivery rows on deny: got %d, want 0", n)
	}
}

// TestTeamService_CreateKudos_WriteAttemptInTx: a team member's kudos
// create lands the post AND a write_attempts row with
// purpose=team_kudos_write, decision=allow, outcome=created,
// record_id = the new post id (Doc 3 kudos write rows).
func TestTeamService_CreateKudos_WriteAttemptInTx(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	f := seedTeamFixture(ctx, t, h.Migration)

	reqID := uuid.New()
	post, err := team.CreateKudos(ctx, h.App, team.CreateKudosInput{
		ActorID:   f.contractorA,
		RequestID: reqID,
		TeamID:    f.lead,
		Body:      "big thanks for the onboarding help",
	})
	if err != nil {
		t.Fatalf("CreateKudos: %v", err)
	}
	if post.ID == uuid.Nil {
		t.Fatal("created post id is nil")
	}

	if n := countRows(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.write_attempts
		WHERE request_id = $1 AND actor_id = $2 AND purpose_name = 'team_kudos_write'
		  AND record_type = 'team_kudos_post' AND record_id = $3
		  AND decision = 'allow' AND outcome = 'created'`,
		reqID, f.contractorA, post.ID); n != 1 {
		t.Errorf("write_attempts created rows: got %d, want 1", n)
	}
}

// TestTeamService_NonMemberKudos_DeniedWithAudit: a lead outside the
// team gets the uniform sentinel and a best-effort deny_no_grant
// write_attempts row; no post row is created.
func TestTeamService_NonMemberKudos_DeniedWithAudit(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	f := seedTeamFixture(ctx, t, h.Migration)

	reqID := uuid.New()
	_, err := team.CreateKudos(ctx, h.App, team.CreateKudosInput{
		ActorID:   f.otherLead,
		RequestID: reqID,
		TeamID:    f.lead,
		Body:      "should never land",
	})
	if !errors.Is(err, team.ErrUniformNotFound) {
		t.Fatalf("non-member create: got %v, want ErrUniformNotFound", err)
	}

	if n := countRows(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.write_attempts
		WHERE request_id = $1 AND actor_id = $2 AND purpose_name = 'team_kudos_write'
		  AND decision = 'deny_no_grant' AND outcome = 'denied'`,
		reqID, f.otherLead); n != 1 {
		t.Errorf("deny write_attempts rows: got %d, want 1", n)
	}
	if n := countRows(ctx, t, h.Migration, `
		SELECT count(*) FROM team_kudos_posts WHERE team_id = $1`,
		f.lead); n != 0 {
		t.Errorf("kudos rows after denied create: got %d, want 0", n)
	}
}

// TestTeamService_TombstoneKudos_Semantics: the author may tombstone
// their own post any time (default reason author_deleted), the lead
// may moderate a member's post (default reason lead_moderated), and a
// sibling team member gets ErrForbidden — the single 403 case in M4.1
// (Doc 3 kudos write rows). Tombstoning keeps the row: body empties,
// redaction triple populates, write_attempts records outcome=redacted.
func TestTeamService_TombstoneKudos_Semantics(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	f := seedTeamFixture(ctx, t, h.Migration)

	create := func(author uuid.UUID) uuid.UUID {
		t.Helper()
		post, err := team.CreateKudos(ctx, h.App, team.CreateKudosInput{
			ActorID: author, RequestID: uuid.New(), TeamID: f.lead, Body: "kudos body",
		})
		if err != nil {
			t.Fatalf("seed kudos: %v", err)
		}
		return post.ID
	}

	// Sibling contractor B may not tombstone A's post.
	postA := create(f.contractorA)
	_, err := team.TombstoneKudos(ctx, h.App, team.TombstoneKudosInput{
		ActorID: f.contractorB, RequestID: uuid.New(), TeamID: f.lead, PostID: postA,
	})
	if !errors.Is(err, team.ErrForbidden) {
		t.Fatalf("sibling tombstone: got %v, want ErrForbidden", err)
	}

	// Author tombstones their own post: reason defaults to author_deleted.
	reqAuthor := uuid.New()
	got, err := team.TombstoneKudos(ctx, h.App, team.TombstoneKudosInput{
		ActorID: f.contractorA, RequestID: reqAuthor, TeamID: f.lead, PostID: postA,
	})
	if err != nil {
		t.Fatalf("author tombstone: %v", err)
	}
	if got.Body != "" || got.RedactedAt == nil || got.RedactedReason != team.ReasonAuthorDeleted {
		t.Errorf("author tombstone shape: body=%q redactedAt=%v reason=%q", got.Body, got.RedactedAt, got.RedactedReason)
	}
	if n := countRows(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.write_attempts
		WHERE request_id = $1 AND record_id = $2 AND decision = 'allow' AND outcome = 'redacted'`,
		reqAuthor, postA); n != 1 {
		t.Errorf("author tombstone write_attempts: got %d, want 1", n)
	}
	// The row survives as a tombstone — never deleted.
	if n := countRows(ctx, t, h.Migration, `
		SELECT count(*) FROM team_kudos_posts WHERE id = $1`, postA); n != 1 {
		t.Errorf("tombstoned row presence: got %d, want 1", n)
	}

	// Lead moderates a member's post: reason defaults to lead_moderated.
	postB := create(f.contractorB)
	got, err = team.TombstoneKudos(ctx, h.App, team.TombstoneKudosInput{
		ActorID: f.lead, RequestID: uuid.New(), TeamID: f.lead, PostID: postB,
	})
	if err != nil {
		t.Fatalf("lead moderation: %v", err)
	}
	if got.RedactedReason != team.ReasonLeadModerated {
		t.Errorf("lead moderation reason: got %q, want %q", got.RedactedReason, team.ReasonLeadModerated)
	}
}

// TestTeamService_PulseAggregate_BelowCohortFloor: with a roster far
// below the cohort floor of 5 (Doc 1 locked default), the aggregate
// must suppress the latest average, and the read still lands the
// team_view allow + delivered audit pair.
func TestTeamService_PulseAggregate_BelowCohortFloor(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	f := seedTeamFixture(ctx, t, h.Migration)

	reqID := uuid.New()
	tp, err := team.ReadTeamPulse(ctx, h.App, team.ReadTeamPulseInput{
		ActorID: f.lead, RequestID: reqID, TeamID: f.lead,
	})
	if err != nil {
		t.Fatalf("ReadTeamPulse: %v", err)
	}
	if tp.LatestAverageRating != nil {
		t.Errorf("latest average with 2 contractors (< cohort floor 5): got %v, want nil (suppressed)", *tp.LatestAverageRating)
	}

	if n := countRows(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_authorization_decisions
		WHERE request_id = $1 AND purpose_name = 'team_view' AND decision = 'allow'`,
		reqID); n != 1 {
		t.Errorf("pulse aggregate authorization rows: got %d, want 1", n)
	}
	if n := countRows(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_delivery_results
		WHERE request_id = $1 AND outcome = 'delivered'`,
		reqID); n != 1 {
		t.Errorf("pulse aggregate delivery rows: got %d, want 1", n)
	}
}
