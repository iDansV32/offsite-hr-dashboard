package invites_test

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/email"
	"offsite.com/hr-dashboard/internal/invites"
)

// service_test.go — M5.1 slice D service-level tests.
//
// Covers:
//   * admin invites lead succeeds (admin can invite any role).
//   * invite_manager (capability-bearing lead) invites lead succeeds.
//   * lead invites own contractor succeeds.
//   * lead cannot invite contractor under another lead — RLS denial.
//   * lead-without-capability cannot invite a non-contractor role.
//   * non-@offsite.com email rejected with ErrInvalidInput.
//   * duplicate pending invite returns ErrInvitePending.
//   * already-active person returns ErrPersonActive.
//   * mailer failure leaves invite persisted with delivery=failed.
//   * email retry creates a fresh row + revokes prior.
//   * revoke moves to status='revoked'.
//   * landing pending state for valid token; neutral for others.
//   * claim-pending-by-email succeeds for matching pending; refuses
//     expired / revoked / unknown.

// ---- harness ----

type fxt struct {
	migPool  *pgxpool.Pool
	appPool  *pgxpool.Pool
	mailer   *captureEmailMailer
	svc      *invites.Service
	admin    uuid.UUID
	leadA    uuid.UUID
	leadB    uuid.UUID
	leadCap  uuid.UUID // lead with invite_manager
	contractor uuid.UUID // existing contractor under leadA
}

func newFxt(t *testing.T) *fxt {
	t.Helper()
	migURL := os.Getenv("DATABASE_URL")
	appURL := os.Getenv("APP_DATABASE_URL")
	if migURL == "" || appURL == "" {
		t.Skip("DATABASE_URL + APP_DATABASE_URL required for invites service tests")
	}
	ctx := context.Background()
	migPool, err := pgxpool.New(ctx, migURL)
	if err != nil {
		t.Fatalf("mig pool: %v", err)
	}
	appPool, err := pgxpool.New(ctx, appURL)
	if err != nil {
		migPool.Close()
		t.Fatalf("app pool: %v", err)
	}
	t.Cleanup(func() { migPool.Close(); appPool.Close() })

	f := &fxt{migPool: migPool, appPool: appPool}
	f.admin = seedPerson(t, migPool, "admin", "M5.1D admin")
	f.leadA = seedPerson(t, migPool, "lead", "M5.1D leadA")
	f.leadB = seedPerson(t, migPool, "lead", "M5.1D leadB")
	f.leadCap = seedPerson(t, migPool, "lead", "M5.1D leadCap")
	f.contractor = seedPerson(t, migPool, "contractor", "M5.1D contractor")
	mustExec(t, migPool, `
		INSERT INTO relationships (lead_id, contractor_id) VALUES ($1, $2)`,
		f.leadA, f.contractor)
	// Grant invite_manager to leadCap so the capability branch is testable.
	mustExec(t, migPool, `
		INSERT INTO person_capabilities (person_id, capability, granted_by, granted_reason)
		VALUES ($1, 'invite_manager', $2, 'test fixture')`,
		f.leadCap, f.admin)

	f.mailer = &captureEmailMailer{}
	f.svc = invites.NewService(appPool, f.mailer, "https://test.example")
	return f
}

func (f *fxt) cleanup(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	_, _ = f.migPool.Exec(ctx, `DELETE FROM email_deliveries WHERE to_person_id IN (SELECT id FROM people WHERE display_name LIKE 'M5.1D %')`)
	_, _ = f.migPool.Exec(ctx, `DELETE FROM audit.write_attempts WHERE actor_id IN (SELECT id FROM people WHERE display_name LIKE 'M5.1D %')`)
	_, _ = f.migPool.Exec(ctx, `DELETE FROM account_invites WHERE inviter_id IN (SELECT id FROM people WHERE display_name LIKE 'M5.1D %') OR invitee_person_id IN (SELECT id FROM people WHERE display_name LIKE 'M5.1D %')`)
	_, _ = f.migPool.Exec(ctx, `DELETE FROM person_capabilities WHERE granted_by IN (SELECT id FROM people WHERE display_name LIKE 'M5.1D %') OR person_id IN (SELECT id FROM people WHERE display_name LIKE 'M5.1D %')`)
	_, _ = f.migPool.Exec(ctx, `DELETE FROM person_identities WHERE person_id IN (SELECT id FROM people WHERE display_name LIKE 'M5.1D %')`)
	_, _ = f.migPool.Exec(ctx, `DELETE FROM relationships r USING people p WHERE (r.lead_id = p.id OR r.contractor_id = p.id) AND p.display_name LIKE 'M5.1D %'`)
	_, _ = f.migPool.Exec(ctx, `DELETE FROM people WHERE display_name LIKE 'M5.1D %'`)
}

// captureEmailMailer is an email.Mailer that records the message
// and can be configured to fail on Send.
type captureEmailMailer struct {
	allowPreview bool
	sendErr      error
	captured     email.Message
	calls        int
}

func (m *captureEmailMailer) Send(_ context.Context, msg email.Message) (uuid.UUID, error) {
	m.calls++
	m.captured = msg
	if m.sendErr != nil {
		return uuid.New(), m.sendErr
	}
	return uuid.New(), nil
}
func (m *captureEmailMailer) AllowsPreviewURL() bool { return m.allowPreview }
func (m *captureEmailMailer) Name() string           { return "capture" }

// ---- tests ----

func TestInvites_LeadInvitesOwnContractor_Succeeds(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	res, err := f.svc.CreateInvite(context.Background(), invites.CreateInviteInput{
		ActorID:        f.leadA,
		RequestID:      uuid.New(),
		InviteeEmail:   uniqEmail("renata"),
		InviteeDisplay: "M5.1D Renata",
		InviteeRole:    invites.RoleContractor,
		LeadID:         f.leadA,
	})
	if err != nil {
		t.Fatalf("CreateInvite: %v", err)
	}
	if res.Invite.Status != invites.StatusPending {
		t.Errorf("status: got %q want pending", res.Invite.Status)
	}
	if f.mailer.calls != 1 {
		t.Errorf("mailer calls: got %d want 1", f.mailer.calls)
	}
	if f.mailer.captured.Kind != email.KindAccountInvite {
		t.Errorf("captured kind: got %q want account_invite", f.mailer.captured.Kind)
	}
	if !strings.HasSuffix(f.mailer.captured.RedactedURL, "/invite/[redacted]") {
		t.Errorf("redacted URL: got %q", f.mailer.captured.RedactedURL)
	}
}

func TestInvites_AdminInvitesLead_Succeeds(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	_, err := f.svc.CreateInvite(context.Background(), invites.CreateInviteInput{
		ActorID:        f.admin,
		RequestID:      uuid.New(),
		InviteeEmail:   uniqEmail("newlead"),
		InviteeDisplay: "M5.1D NewLead",
		InviteeRole:    invites.RoleLead,
	})
	if err != nil {
		t.Fatalf("CreateInvite admin→lead: %v", err)
	}
}

func TestInvites_InviteManagerLead_InvitesLead_Succeeds(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	_, err := f.svc.CreateInvite(context.Background(), invites.CreateInviteInput{
		ActorID:        f.leadCap,
		RequestID:      uuid.New(),
		InviteeEmail:   uniqEmail("anotherlead"),
		InviteeDisplay: "M5.1D AnotherLead",
		InviteeRole:    invites.RoleLead,
	})
	if err != nil {
		t.Fatalf("invite_manager lead→lead: %v", err)
	}
}

func TestInvites_LeadCannotInviteUnderOtherLead(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	// leadA tries to invite a contractor under leadB. The
	// account_invites_insert + relationships_invite_insert
	// policies both refuse: relationship.lead_id != actor.
	_, err := f.svc.CreateInvite(context.Background(), invites.CreateInviteInput{
		ActorID:        f.leadA,
		RequestID:      uuid.New(),
		InviteeEmail:   uniqEmail("xt"),
		InviteeDisplay: "M5.1D CrossTeam",
		InviteeRole:    invites.RoleContractor,
		LeadID:         f.leadB,
	})
	if err == nil {
		t.Fatal("expected uniform deny; got success")
	}
	if !errors.Is(err, invites.ErrUniformNotFound) {
		t.Errorf("got %v, want ErrUniformNotFound", err)
	}
}

func TestInvites_LeadWithoutCapabilityCannotInviteLead(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	_, err := f.svc.CreateInvite(context.Background(), invites.CreateInviteInput{
		ActorID:        f.leadA,
		RequestID:      uuid.New(),
		InviteeEmail:   uniqEmail("newlead2"),
		InviteeDisplay: "M5.1D NewLead2",
		InviteeRole:    invites.RoleLead,
	})
	if err == nil {
		t.Fatal("expected uniform deny; lead without invite_manager cannot invite lead")
	}
	if !errors.Is(err, invites.ErrUniformNotFound) {
		t.Errorf("got %v, want ErrUniformNotFound", err)
	}
}

func TestInvites_NonOffsiteEmailRejected(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	_, err := f.svc.CreateInvite(context.Background(), invites.CreateInviteInput{
		ActorID:        f.leadA,
		RequestID:      uuid.New(),
		InviteeEmail:   "stranger@gmail.com",
		InviteeDisplay: "M5.1D Stranger",
		InviteeRole:    invites.RoleContractor,
		LeadID:         f.leadA,
	})
	if !errors.Is(err, invites.ErrInvalidInput) {
		t.Errorf("got %v, want ErrInvalidInput", err)
	}
}

// A display name carrying CR/LF (or any control char) is rejected at
// intake. The reachable downstream vector is the SMTP Subject header
// once an invited lead sends pulses; this is the intake-side
// complement to the mailer's CR/LF header guard.
func TestInvites_ControlCharDisplayNameRejected(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	for _, name := range []string{
		"Eve\r\nBcc: attacker@example.com",
		"Eve\nInjected",
		"Eve\tTabbed",
	} {
		_, err := f.svc.CreateInvite(context.Background(), invites.CreateInviteInput{
			ActorID:        f.leadA,
			RequestID:      uuid.New(),
			InviteeEmail:   uniqEmail("ctrl"),
			InviteeDisplay: name,
			InviteeRole:    invites.RoleContractor,
			LeadID:         f.leadA,
		})
		if !errors.Is(err, invites.ErrInvalidInput) {
			t.Errorf("display name %q: got %v, want ErrInvalidInput", name, err)
		}
	}
}

func TestInvites_DuplicatePending_Conflict(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	in := invites.CreateInviteInput{
		ActorID:        f.leadA,
		RequestID:      uuid.New(),
		InviteeEmail:   uniqEmail("dup"),
		InviteeDisplay: "M5.1D Dup",
		InviteeRole:    invites.RoleContractor,
		LeadID:         f.leadA,
	}
	if _, err := f.svc.CreateInvite(context.Background(), in); err != nil {
		t.Fatalf("first create: %v", err)
	}
	in.RequestID = uuid.New()
	_, err := f.svc.CreateInvite(context.Background(), in)
	if !errors.Is(err, invites.ErrInvitePending) {
		t.Errorf("got %v, want ErrInvitePending", err)
	}
}

func TestInvites_ActivePersonConflict(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	// Seed an active person with the same email. Both the seed
	// and the create use the SAME generated email so the conflict
	// probe trips ErrPersonActive.
	existingEmail := uniqEmail("existing")
	mustExec(t, f.migPool, `
		INSERT INTO people (role, display_name, identity_source, email, auth_active)
		VALUES ('contractor', 'M5.1D ExistingActive', 'magic_link', $1, true)`,
		existingEmail)
	_, err := f.svc.CreateInvite(context.Background(), invites.CreateInviteInput{
		ActorID:        f.leadA,
		RequestID:      uuid.New(),
		InviteeEmail:   existingEmail,
		InviteeDisplay: "M5.1D Whatever",
		InviteeRole:    invites.RoleContractor,
		LeadID:         f.leadA,
	})
	if !errors.Is(err, invites.ErrPersonActive) {
		t.Errorf("got %v, want ErrPersonActive", err)
	}
}

func TestInvites_MailerFailure_KeepsInvitePersistent(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	f.mailer.sendErr = errors.New("smtp 550 rejected")
	res, err := f.svc.CreateInvite(context.Background(), invites.CreateInviteInput{
		ActorID:        f.leadA,
		RequestID:      uuid.New(),
		InviteeEmail:   uniqEmail("failmail"),
		InviteeDisplay: "M5.1D FailMail",
		InviteeRole:    invites.RoleContractor,
		LeadID:         f.leadA,
	})
	if err != nil {
		t.Fatalf("CreateInvite: %v (A2 says the create must NOT roll back on mailer failure)", err)
	}
	if res.DeliveryRow.Status != "failed" {
		t.Errorf("delivery status: got %q want failed", res.DeliveryRow.Status)
	}
	// Confirm the invite row exists.
	var n int
	if err := f.migPool.QueryRow(context.Background(),
		`SELECT count(*) FROM account_invites WHERE id=$1`, res.Invite.ID,
	).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Errorf("account_invites count: got %d want 1 (A2: persist invite even on mail failure)", n)
	}
}

func TestInvites_EmailRetry_ReplacesPriorAndRevokes(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	res, err := f.svc.CreateInvite(context.Background(), invites.CreateInviteInput{
		ActorID:        f.leadA,
		RequestID:      uuid.New(),
		InviteeEmail:   uniqEmail("retry"),
		InviteeDisplay: "M5.1D Retry",
		InviteeRole:    invites.RoleContractor,
		LeadID:         f.leadA,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	priorID := res.Invite.ID
	// Simulate the lead clicking "Retry email."
	retryRes, err := f.svc.EmailRetry(context.Background(), f.leadA, uuid.New(), priorID)
	if err != nil {
		t.Fatalf("EmailRetry: %v", err)
	}
	if retryRes.Invite.ID == priorID {
		t.Error("retry should mint a NEW invite id, got same as prior")
	}

	// Prior should now be revoked with reason='superseded_by_resend'.
	var priorStatus, priorReason string
	if err := f.migPool.QueryRow(context.Background(),
		`SELECT status::text, COALESCE(revoked_reason,'') FROM account_invites WHERE id=$1`, priorID,
	).Scan(&priorStatus, &priorReason); err != nil {
		t.Fatalf("scan prior: %v", err)
	}
	if priorStatus != "revoked" {
		t.Errorf("prior status: got %q want revoked", priorStatus)
	}
	if priorReason != "superseded_by_resend" {
		t.Errorf("prior revoke reason: got %q want superseded_by_resend", priorReason)
	}

	// New invite should be pending.
	var newStatus string
	if err := f.migPool.QueryRow(context.Background(),
		`SELECT status::text FROM account_invites WHERE id=$1`, retryRes.Invite.ID,
	).Scan(&newStatus); err != nil {
		t.Fatalf("scan new: %v", err)
	}
	if newStatus != "pending" {
		t.Errorf("new status: got %q want pending", newStatus)
	}
}

func TestInvites_Revoke_MovesToRevoked(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	res, err := f.svc.CreateInvite(context.Background(), invites.CreateInviteInput{
		ActorID:        f.leadA,
		RequestID:      uuid.New(),
		InviteeEmail:   uniqEmail("revoke"),
		InviteeDisplay: "M5.1D Revoke",
		InviteeRole:    invites.RoleContractor,
		LeadID:         f.leadA,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := f.svc.RevokeInvite(context.Background(), f.leadA, uuid.New(), res.Invite.ID, "changed_my_mind"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	var status, reason string
	f.migPool.QueryRow(context.Background(),
		`SELECT status::text, COALESCE(revoked_reason,'') FROM account_invites WHERE id=$1`, res.Invite.ID,
	).Scan(&status, &reason)
	if status != "revoked" {
		t.Errorf("status: got %q want revoked", status)
	}
	if reason != "changed_my_mind" {
		t.Errorf("reason: got %q", reason)
	}
}

func TestInvites_Landing_PendingMarksSeen(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)

	// Capture the raw token by routing through ConsoleMailer's
	// dev preview — but our captureEmailMailer just records the
	// digest. We need a way to know the raw token; the only
	// public surface is via PreviewURL. Drive the service with
	// AllowPreviewURL=true and AllowsPreviewURL()=true.
	f.mailer.allowPreview = true
	f.svc.AllowPreviewURL = true

	res, err := f.svc.CreateInvite(context.Background(), invites.CreateInviteInput{
		ActorID:        f.leadA,
		RequestID:      uuid.New(),
		InviteeEmail:   uniqEmail("landing"),
		InviteeDisplay: "M5.1D Landing",
		InviteeRole:    invites.RoleContractor,
		LeadID:         f.leadA,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if res.PreviewURL == "" {
		t.Fatal("preview URL must be set for landing test")
	}
	rawToken := lastSegment(res.PreviewURL)

	state, err := invites.ResolveTokenAndMarkSeen(context.Background(), f.appPool, rawToken)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if state != invites.LandingPending {
		t.Errorf("state: got %q want pending", state)
	}

	// seen_at should now be set.
	var seenAt *time.Time
	f.migPool.QueryRow(context.Background(),
		`SELECT seen_at FROM account_invites WHERE id=$1`, res.Invite.ID,
	).Scan(&seenAt)
	if seenAt == nil {
		t.Error("seen_at not set after first landing view")
	}
}

func TestInvites_Landing_Malformed_Neutral(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	for _, tc := range []string{"", "abc", "not-a-valid-token-shape"} {
		st, err := invites.ResolveTokenAndMarkSeen(context.Background(), f.appPool, tc)
		if err != nil {
			t.Errorf("resolve(%q) err: %v", tc, err)
		}
		if st != invites.LandingInvalid {
			t.Errorf("resolve(%q): got %q want invalid", tc, st)
		}
	}
}

func TestInvites_Landing_Revoked_Neutral(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	f.mailer.allowPreview = true
	f.svc.AllowPreviewURL = true
	res, err := f.svc.CreateInvite(context.Background(), invites.CreateInviteInput{
		ActorID: f.leadA, RequestID: uuid.New(),
		InviteeEmail: uniqEmail("revoked-landing"), InviteeDisplay: "M5.1D Rev",
		InviteeRole: invites.RoleContractor, LeadID: f.leadA,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	rawToken := lastSegment(res.PreviewURL)
	if err := f.svc.RevokeInvite(context.Background(), f.leadA, uuid.New(), res.Invite.ID, "test"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	st, _ := invites.ResolveTokenAndMarkSeen(context.Background(), f.appPool, rawToken)
	if st != invites.LandingRevoked {
		t.Errorf("revoked state: got %q want revoked", st)
	}
}

func TestInvites_ClaimPending_MatchSucceeds(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	claimEmail := uniqEmail("claim")
	_, err := f.svc.CreateInvite(context.Background(), invites.CreateInviteInput{
		ActorID: f.leadA, RequestID: uuid.New(),
		InviteeEmail: claimEmail, InviteeDisplay: "M5.1D Claim",
		InviteeRole: invites.RoleContractor, LeadID: f.leadA,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	personID, identityID, inviteID, err := invites.ClaimPendingInviteByEmail(
		context.Background(), f.appPool, "google", claimEmail,
		"google-sub-"+uuid.New().String(),
		uuid.New(),
	)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if personID == uuid.Nil || identityID == uuid.Nil || inviteID == uuid.Nil {
		t.Error("claim returned zero ids")
	}

	// The invitee row must now be auth_active=true.
	var active bool
	f.migPool.QueryRow(context.Background(),
		`SELECT auth_active FROM people WHERE id=$1`, personID,
	).Scan(&active)
	if !active {
		t.Error("auth_active not flipped on claim (A1)")
	}

	// The invite must be claimed.
	var status string
	f.migPool.QueryRow(context.Background(),
		`SELECT status::text FROM account_invites WHERE id=$1`, inviteID,
	).Scan(&status)
	if status != "claimed" {
		t.Errorf("invite status: got %q want claimed", status)
	}

	// A person_identity row exists for the new identity id.
	var n int
	f.migPool.QueryRow(context.Background(),
		`SELECT count(*) FROM person_identities WHERE id=$1`, identityID,
	).Scan(&n)
	if n != 1 {
		t.Errorf("person_identities count: got %d want 1", n)
	}
}

func TestInvites_ClaimPending_NoMatch_Refused(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	_, _, _, err := invites.ClaimPendingInviteByEmail(
		context.Background(), f.appPool, "google", uniqEmail("ghost"), "no-such-sub",
		uuid.New(),
	)
	if !errors.Is(err, invites.ErrUniformNotFound) {
		t.Errorf("got %v, want ErrUniformNotFound", err)
	}
}

func TestInvites_ClaimPending_Revoked_Refused(t *testing.T) {
	f := newFxt(t)
	defer f.cleanup(t)
	claimRevEmail := uniqEmail("claimrev")
	res, err := f.svc.CreateInvite(context.Background(), invites.CreateInviteInput{
		ActorID: f.leadA, RequestID: uuid.New(),
		InviteeEmail: claimRevEmail, InviteeDisplay: "M5.1D ClaimRev",
		InviteeRole: invites.RoleContractor, LeadID: f.leadA,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	_ = f.svc.RevokeInvite(context.Background(), f.leadA, uuid.New(), res.Invite.ID, "test")

	_, _, _, err = invites.ClaimPendingInviteByEmail(
		context.Background(), f.appPool, "google", claimRevEmail, "subx",
		uuid.New(),
	)
	if !errors.Is(err, invites.ErrUniformNotFound) {
		t.Errorf("got %v, want ErrUniformNotFound", err)
	}
}

// ---- helpers ----

func seedPerson(t *testing.T, pool *pgxpool.Pool, role, display string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	uniq := display + "-" + uuid.New().String()[:8]
	if err := pool.QueryRow(context.Background(), `
		INSERT INTO people (role, display_name, identity_source, external_identity, auth_active)
		VALUES ($1, $2, 'magic_link', $3, true) RETURNING id`,
		role, display, uniq).Scan(&id); err != nil {
		t.Fatalf("seed %q: %v", display, err)
	}
	return id
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec: %v", err)
	}
}

// uniqEmail returns an @offsite.com email with a uuid suffix so
// concurrent / repeated test runs don't collide on the
// people_email_unique partial index. The prefix is preserved for
// human-readable failure messages.
func uniqEmail(prefix string) string {
	return prefix + "-" + uuid.New().String()[:8] + "@offsite.com"
}

func lastSegment(s string) string {
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[i+1:]
	}
	return s
}

var _ = slog.Default
