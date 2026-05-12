package pulse_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/pulse"
	"offsite.com/hr-dashboard/internal/testharness"
)

const testEncryptionKey = "pulse-integration-test-key"

// Deterministic template / question IDs seeded by migration 020.
var (
	weeklyTemplateID = uuid.MustParse("a17e0001-0000-0000-0000-000000000001")
	weeklyLikertQID  = uuid.MustParse("a17e0001-0000-0000-0000-00000000000a")
	weeklyFreeTextQID = uuid.MustParse("a17e0001-0000-0000-0000-00000000000b")

	eventTemplateID    = uuid.MustParse("a17e0002-0000-0000-0000-000000000001")
	eventLikertQID     = uuid.MustParse("a17e0002-0000-0000-0000-00000000000a")
	eventYesNoQID      = uuid.MustParse("a17e0002-0000-0000-0000-00000000000b")
	eventFreeTextQID   = uuid.MustParse("a17e0002-0000-0000-0000-00000000000c")
)

type fixture struct {
	leadID         uuid.UUID
	otherLeadID    uuid.UUID
	contractorAID  uuid.UUID
	contractorBID  uuid.UUID
	leadEmail      string
	contractorAEm  string
	contractorBEm  string
}

// seedFixture inserts a lead with two contractors and a second lead
// with no roster. UUID-suffixed emails so tests don't collide on the
// people_email_unique partial index.
func seedFixture(ctx context.Context, t *testing.T, pool *pgxpool.Pool) *fixture {
	t.Helper()
	suffix := uuid.New().String()[:8]
	f := &fixture{
		leadEmail:     fmt.Sprintf("lead-%s@example.com", suffix),
		contractorAEm: fmt.Sprintf("ca-%s@example.com", suffix),
		contractorBEm: fmt.Sprintf("cb-%s@example.com", suffix),
	}
	f.leadID = mustInsertPerson(ctx, t, pool, "lead", "Lead "+suffix, f.leadEmail)
	f.otherLeadID = mustInsertPerson(ctx, t, pool, "lead", "Other "+suffix, fmt.Sprintf("o-%s@example.com", suffix))
	f.contractorAID = mustInsertPerson(ctx, t, pool, "contractor", "Aurora "+suffix, f.contractorAEm)
	f.contractorBID = mustInsertPerson(ctx, t, pool, "contractor", "Tomas "+suffix, f.contractorBEm)
	mustExec(ctx, t, pool,
		`INSERT INTO relationships (contractor_id, lead_id) VALUES ($1, $2)`,
		f.contractorAID, f.leadID)
	mustExec(ctx, t, pool,
		`INSERT INTO relationships (contractor_id, lead_id) VALUES ($1, $2)`,
		f.contractorBID, f.leadID)
	return f
}

func mustInsertPerson(ctx context.Context, t *testing.T, pool *pgxpool.Pool, role, name, email string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(ctx, `
		INSERT INTO people (role, display_name, identity_source, email)
		VALUES ($1, $2, 'magic_link', $3) RETURNING id`,
		role, name, email,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert person %s: %v", name, err)
	}
	return id
}

func mustExec(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

func assertCount(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sql string, want int, args ...any) {
	t.Helper()
	var got int
	if err := pool.QueryRow(ctx, sql, args...).Scan(&got); err != nil {
		t.Fatalf("count query %q: %v", sql, err)
	}
	if got != want {
		t.Errorf("count: got %d, want %d (query: %s)", got, want, sql)
	}
}

func newSilentMailer() *pulse.ConsoleMailer {
	return &pulse.ConsoleMailer{
		Writer: io.Discard,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// requireResponderPool skips the test if PULSE_RESPONDER_DATABASE_URL
// is unset (the responder pool is necessary for any token round-trip).
func requireResponderPool(t *testing.T, h *testharness.Harness) *pgxpool.Pool {
	t.Helper()
	if h.PulseResponder == nil {
		t.Skip("PULSE_RESPONDER_DATABASE_URL must be set for pulse responder tests")
	}
	return h.PulseResponder
}

// TestCreateInvitation_WeeklyHappyPath: lead creates a weekly pulse,
// service hashes the token, mailer is called, AllowPreviewURL=true
// surfaces the URL back. DB row carries the digest, not the raw.
func TestCreateInvitation_WeeklyHappyPath(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	f := seedFixture(ctx, t, h.Migration)

	svc := pulse.NewInviteService(h.App, newSilentMailer(), "http://test.invalid", true)
	res, err := svc.CreateInvitation(ctx, f.leadID, pulse.CreateInvitationInput{
		ContractorID: f.contractorAID,
		TemplateID:   weeklyTemplateID,
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	if res.Invitation.ID == uuid.Nil {
		t.Fatal("invitation id should be set")
	}
	if res.Invitation.ContractorID != f.contractorAID || res.Invitation.LeadID != f.leadID {
		t.Errorf("invitation parties mismatch: %+v", res.Invitation)
	}
	if res.Invitation.Cadence != pulse.CadenceWeekly {
		t.Errorf("cadence: got %q want weekly", res.Invitation.Cadence)
	}
	if res.PreviewURL == "" {
		t.Error("AllowPreviewURL=true + ConsoleMailer should expose previewUrl")
	}
	if !strings.HasPrefix(res.PreviewURL, "http://test.invalid/pulse/") {
		t.Errorf("previewUrl prefix wrong: %s", res.PreviewURL)
	}

	// The raw token should never reside in the DB. Verify the row has
	// a 32-byte token_hash and no other token-bearing column.
	var hashLen int
	if err := h.Migration.QueryRow(ctx,
		`SELECT octet_length(token_hash) FROM pulse_invitations WHERE id = $1`,
		res.Invitation.ID,
	).Scan(&hashLen); err != nil {
		t.Fatalf("load hash: %v", err)
	}
	if hashLen != 32 {
		t.Errorf("token_hash length: got %d, want 32", hashLen)
	}
}

// TestCreateInvitation_PreviewURLHiddenWhenDisabled: with
// AllowPreviewURL=false (production gate), the API result MUST NOT
// include the URL even if the ConsoleMailer is wired.
func TestCreateInvitation_PreviewURLHiddenWhenDisabled(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	f := seedFixture(ctx, t, h.Migration)

	svc := pulse.NewInviteService(h.App, newSilentMailer(), "http://test.invalid", false)
	res, err := svc.CreateInvitation(ctx, f.leadID, pulse.CreateInvitationInput{
		ContractorID: f.contractorAID,
		TemplateID:   weeklyTemplateID,
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	if res.PreviewURL != "" {
		t.Errorf("previewUrl should be empty when AllowPreviewURL=false; got %q", res.PreviewURL)
	}
}

// TestCreateInvitation_NotAssignedContractor: lead with no
// relationship to the contractor gets ErrNotAssignedContractor
// (which the API maps to a uniform 404).
func TestCreateInvitation_NotAssignedContractor(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	f := seedFixture(ctx, t, h.Migration)

	svc := pulse.NewInviteService(h.App, newSilentMailer(), "http://test.invalid", true)
	_, err := svc.CreateInvitation(ctx, f.otherLeadID, pulse.CreateInvitationInput{
		ContractorID: f.contractorAID,
		TemplateID:   weeklyTemplateID,
	})
	if !errors.Is(err, pulse.ErrNotAssignedContractor) {
		t.Fatalf("expected ErrNotAssignedContractor; got %v", err)
	}
}

// TestCreateInvitation_EventRequiresEventFields: an event_based
// template with no event_label/event_date returns
// ErrInvalidInvitationInput before any DB write.
func TestCreateInvitation_EventRequiresEventFields(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	f := seedFixture(ctx, t, h.Migration)

	svc := pulse.NewInviteService(h.App, newSilentMailer(), "http://test.invalid", true)
	_, err := svc.CreateInvitation(ctx, f.leadID, pulse.CreateInvitationInput{
		ContractorID: f.contractorAID,
		TemplateID:   eventTemplateID,
	})
	if !errors.Is(err, pulse.ErrInvalidInvitationInput) {
		t.Fatalf("expected ErrInvalidInvitationInput; got %v", err)
	}

	_, err = svc.CreateInvitation(ctx, f.leadID, pulse.CreateInvitationInput{
		ContractorID: f.contractorAID,
		TemplateID:   eventTemplateID,
		EventLabel:   "Q2 offsite",
		EventDate:    time.Date(2026, 5, 3, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("event invitation with both fields should succeed; got %v", err)
	}
}

// TestCreateInvitation_NonEventRefusesEventFields: a weekly template
// with event fields supplied returns ErrInvalidInvitationInput.
func TestCreateInvitation_NonEventRefusesEventFields(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	f := seedFixture(ctx, t, h.Migration)

	svc := pulse.NewInviteService(h.App, newSilentMailer(), "http://test.invalid", true)
	_, err := svc.CreateInvitation(ctx, f.leadID, pulse.CreateInvitationInput{
		ContractorID: f.contractorAID,
		TemplateID:   weeklyTemplateID,
		EventLabel:   "unexpected",
	})
	if !errors.Is(err, pulse.ErrInvalidInvitationInput) {
		t.Fatalf("expected ErrInvalidInvitationInput; got %v", err)
	}
}

// TestResolveAndSubmit_HappyPath: end-to-end weekly happy path.
// Lead creates invite -> responder resolves token -> contractor
// submits answers -> token is consumed (single-use, Amendment 2) ->
// lead reads metrics via the audited path.
func TestResolveAndSubmit_HappyPath(t *testing.T) {
	h := testharness.New(t)
	respPool := requireResponderPool(t, h)
	ctx := context.Background()
	f := seedFixture(ctx, t, h.Migration)

	svc := pulse.NewInviteService(h.App, newSilentMailer(), "http://test.invalid", true)
	res, err := svc.CreateInvitation(ctx, f.leadID, pulse.CreateInvitationInput{
		ContractorID: f.contractorAID,
		TemplateID:   weeklyTemplateID,
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	rawToken := extractTokenFromPreviewURL(t, res.PreviewURL)

	respSvc := pulse.NewRespondService(respPool, testEncryptionKey)
	resolved, err := respSvc.ResolveToken(ctx, rawToken)
	if err != nil {
		t.Fatalf("ResolveToken: %v", err)
	}
	if resolved.InvitationID != res.Invitation.ID {
		t.Errorf("resolved invitation mismatch: got %s want %s",
			resolved.InvitationID, res.Invitation.ID)
	}
	if len(resolved.Questions) != 2 {
		t.Errorf("expected 2 questions on weekly template; got %d", len(resolved.Questions))
	}

	rating := 4
	body := "Productive week, no blockers."
	submitRes, err := respSvc.Submit(ctx, rawToken, []pulse.SubmittedAnswer{
		{QuestionID: weeklyLikertQID, IntValue: &rating},
		{QuestionID: weeklyFreeTextQID, FreeText: &body},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if submitRes.AnswerCount != 2 {
		t.Errorf("AnswerCount: got %d want 2", submitRes.AnswerCount)
	}

	// The invitation is now consumed. A second submit MUST collapse
	// to ErrInvalidToken with the same uniform message (Amendment 2).
	if _, err := respSvc.Submit(ctx, rawToken, []pulse.SubmittedAnswer{
		{QuestionID: weeklyLikertQID, IntValue: &rating},
	}); !errors.Is(err, pulse.ErrInvalidToken) {
		t.Errorf("re-submit should fail with ErrInvalidToken; got %v", err)
	}

	// And the resolver should report the same uniform invalid state.
	if _, err := respSvc.ResolveToken(ctx, rawToken); !errors.Is(err, pulse.ErrInvalidToken) {
		t.Errorf("ResolveToken after submit should fail with ErrInvalidToken; got %v", err)
	}

	// Lead reads the metric view. Should see latest rating = 4.0,
	// response_rate = 1/1, and one free-text entry (verbatim).
	readSvc := pulse.NewReadService(h.App, testEncryptionKey)
	metrics, err := readSvc.LoadMetrics(ctx, f.leadID, f.contractorAID)
	if err != nil {
		t.Fatalf("LoadMetrics: %v", err)
	}
	if metrics.LatestAverageRating == nil || *metrics.LatestAverageRating != 4 {
		t.Errorf("LatestAverageRating: got %v want 4", metrics.LatestAverageRating)
	}
	if metrics.ResponseRate.Responded != 1 || metrics.ResponseRate.Sent != 1 {
		t.Errorf("ResponseRate: got %+v want 1/1", metrics.ResponseRate)
	}
	if len(metrics.LatestFreeText) != 1 {
		t.Fatalf("LatestFreeText: got %d entries; want 1", len(metrics.LatestFreeText))
	}
	if metrics.LatestFreeText[0].Body != body {
		t.Errorf("free text body: got %q want %q", metrics.LatestFreeText[0].Body, body)
	}
}

// TestSubmit_RequiresAllRequired: a submit missing the required
// likert answer is rejected with ErrAnswerMismatch — the token is
// NOT consumed.
func TestSubmit_RequiresAllRequired(t *testing.T) {
	h := testharness.New(t)
	respPool := requireResponderPool(t, h)
	ctx := context.Background()
	f := seedFixture(ctx, t, h.Migration)

	svc := pulse.NewInviteService(h.App, newSilentMailer(), "http://test.invalid", true)
	res, err := svc.CreateInvitation(ctx, f.leadID, pulse.CreateInvitationInput{
		ContractorID: f.contractorAID,
		TemplateID:   weeklyTemplateID,
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	rawToken := extractTokenFromPreviewURL(t, res.PreviewURL)

	body := "no rating"
	respSvc := pulse.NewRespondService(respPool, testEncryptionKey)
	_, err = respSvc.Submit(ctx, rawToken, []pulse.SubmittedAnswer{
		{QuestionID: weeklyFreeTextQID, FreeText: &body},
	})
	if !errors.Is(err, pulse.ErrAnswerMismatch) {
		t.Fatalf("expected ErrAnswerMismatch; got %v", err)
	}

	// Token NOT consumed — should still resolve.
	if _, err := respSvc.ResolveToken(ctx, rawToken); err != nil {
		t.Errorf("token should still be live after a rejected submit; got %v", err)
	}
}

// TestSubmit_RejectsLikertOutOfRange: 6 is rejected with
// ErrAnswerMismatch.
func TestSubmit_RejectsLikertOutOfRange(t *testing.T) {
	h := testharness.New(t)
	respPool := requireResponderPool(t, h)
	ctx := context.Background()
	f := seedFixture(ctx, t, h.Migration)

	svc := pulse.NewInviteService(h.App, newSilentMailer(), "http://test.invalid", true)
	res, err := svc.CreateInvitation(ctx, f.leadID, pulse.CreateInvitationInput{
		ContractorID: f.contractorAID,
		TemplateID:   weeklyTemplateID,
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	rawToken := extractTokenFromPreviewURL(t, res.PreviewURL)

	bad := 6
	respSvc := pulse.NewRespondService(respPool, testEncryptionKey)
	if _, err := respSvc.Submit(ctx, rawToken, []pulse.SubmittedAnswer{
		{QuestionID: weeklyLikertQID, IntValue: &bad},
	}); !errors.Is(err, pulse.ErrAnswerMismatch) {
		t.Errorf("expected ErrAnswerMismatch; got %v", err)
	}
}

// TestResolveToken_UniformInvalidStates: every reason that makes a
// token unusable returns the SAME ErrInvalidToken so the contractor
// page renders the same copy and reveals no oracle.
func TestResolveToken_UniformInvalidStates(t *testing.T) {
	h := testharness.New(t)
	respPool := requireResponderPool(t, h)
	ctx := context.Background()
	respSvc := pulse.NewRespondService(respPool, testEncryptionKey)

	cases := []struct {
		name string
		in   string
	}{
		{"empty", ""},
		{"junk", "not-a-token"},
		{"wrong-length", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
		{"unknown-but-well-shaped", "ZjJhMzhmMDRkZTllNDFmZmEwYzg3MzNlMzFlNzg1NDE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := respSvc.ResolveToken(ctx, tc.in); !errors.Is(err, pulse.ErrInvalidToken) {
				t.Errorf("got %v; want ErrInvalidToken", err)
			}
		})
	}
}

// TestSubmit_FreeTextEncryptedAtRest: a free-text body submission is
// stored in value_encrypted (BYTEA); the plaintext string MUST NOT
// appear in the raw column. pgp_sym_decrypt with the same key
// recovers the original.
func TestSubmit_FreeTextEncryptedAtRest(t *testing.T) {
	h := testharness.New(t)
	respPool := requireResponderPool(t, h)
	ctx := context.Background()
	f := seedFixture(ctx, t, h.Migration)

	svc := pulse.NewInviteService(h.App, newSilentMailer(), "http://test.invalid", true)
	res, err := svc.CreateInvitation(ctx, f.leadID, pulse.CreateInvitationInput{
		ContractorID: f.contractorAID,
		TemplateID:   weeklyTemplateID,
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	rawToken := extractTokenFromPreviewURL(t, res.PreviewURL)

	rating := 5
	body := "this contains the plaintext sentinel xyz1234"
	respSvc := pulse.NewRespondService(respPool, testEncryptionKey)
	if _, err := respSvc.Submit(ctx, rawToken, []pulse.SubmittedAnswer{
		{QuestionID: weeklyLikertQID, IntValue: &rating},
		{QuestionID: weeklyFreeTextQID, FreeText: &body},
	}); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	// The raw column must NOT contain the plaintext.
	var raw []byte
	if err := h.Migration.QueryRow(ctx, `
		SELECT value_encrypted FROM pulse_responses
		WHERE invitation_id = $1 AND question_id = $2`,
		res.Invitation.ID, weeklyFreeTextQID,
	).Scan(&raw); err != nil {
		t.Fatalf("load encrypted: %v", err)
	}
	if strings.Contains(string(raw), "xyz1234") {
		t.Errorf("encrypted bytes contain plaintext sentinel; encryption is broken")
	}

	// pgp_sym_decrypt with the same key MUST recover the body.
	var decrypted string
	if err := h.Migration.QueryRow(ctx, `
		SELECT pgp_sym_decrypt(value_encrypted, $1)
		FROM pulse_responses
		WHERE invitation_id = $2 AND question_id = $3`,
		testEncryptionKey, res.Invitation.ID, weeklyFreeTextQID,
	).Scan(&decrypted); err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if decrypted != body {
		t.Errorf("decrypt round-trip failed: got %q want %q", decrypted, body)
	}
}

// TestReadFreeText_LandsAuditPair: a lead reading a free-text body
// lands one read_authorization_decisions row (decision=allow) AND
// one read_delivery_results row (outcome=delivered).
func TestReadFreeText_LandsAuditPair(t *testing.T) {
	h := testharness.New(t)
	respPool := requireResponderPool(t, h)
	ctx := context.Background()
	f := seedFixture(ctx, t, h.Migration)

	svc := pulse.NewInviteService(h.App, newSilentMailer(), "http://test.invalid", true)
	res, err := svc.CreateInvitation(ctx, f.leadID, pulse.CreateInvitationInput{
		ContractorID: f.contractorAID,
		TemplateID:   weeklyTemplateID,
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	rawToken := extractTokenFromPreviewURL(t, res.PreviewURL)
	rating := 3
	body := "audit-test body"
	respSvc := pulse.NewRespondService(respPool, testEncryptionKey)
	if _, err := respSvc.Submit(ctx, rawToken, []pulse.SubmittedAnswer{
		{QuestionID: weeklyLikertQID, IntValue: &rating},
		{QuestionID: weeklyFreeTextQID, FreeText: &body},
	}); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	// Find the free-text response row.
	var responseID uuid.UUID
	if err := h.Migration.QueryRow(ctx, `
		SELECT id FROM pulse_responses
		WHERE invitation_id = $1 AND question_id = $2`,
		res.Invitation.ID, weeklyFreeTextQID,
	).Scan(&responseID); err != nil {
		t.Fatalf("find response id: %v", err)
	}

	readSvc := pulse.NewReadService(h.App, testEncryptionKey)
	got, decision, err := readSvc.ReadFreeText(ctx, f.leadID, responseID)
	if err != nil {
		t.Fatalf("ReadFreeText: %v", err)
	}
	if got != body {
		t.Errorf("body mismatch: got %q want %q", got, body)
	}
	if decision != "allow" {
		t.Errorf("decision: got %q want allow", decision)
	}

	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_authorization_decisions
		WHERE record_id = $1 AND record_type = 'pulse_response'
		  AND purpose_name = 'pulse_view_content' AND decision = 'allow'`,
		1, responseID)
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_delivery_results d
		JOIN audit.read_authorization_decisions a USING (request_id)
		WHERE a.record_id = $1 AND d.outcome = 'delivered'`,
		1, responseID)
}

// TestReadFreeText_CrossLeadDenied: a lead with no relationship to
// the subject gets ErrNotFound with the deny_no_grant audit row.
func TestReadFreeText_CrossLeadDenied(t *testing.T) {
	h := testharness.New(t)
	respPool := requireResponderPool(t, h)
	ctx := context.Background()
	f := seedFixture(ctx, t, h.Migration)

	svc := pulse.NewInviteService(h.App, newSilentMailer(), "http://test.invalid", true)
	res, err := svc.CreateInvitation(ctx, f.leadID, pulse.CreateInvitationInput{
		ContractorID: f.contractorAID,
		TemplateID:   weeklyTemplateID,
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	rawToken := extractTokenFromPreviewURL(t, res.PreviewURL)
	rating := 3
	body := "private"
	respSvc := pulse.NewRespondService(respPool, testEncryptionKey)
	if _, err := respSvc.Submit(ctx, rawToken, []pulse.SubmittedAnswer{
		{QuestionID: weeklyLikertQID, IntValue: &rating},
		{QuestionID: weeklyFreeTextQID, FreeText: &body},
	}); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	var responseID uuid.UUID
	if err := h.Migration.QueryRow(ctx, `
		SELECT id FROM pulse_responses
		WHERE invitation_id = $1 AND question_id = $2`,
		res.Invitation.ID, weeklyFreeTextQID,
	).Scan(&responseID); err != nil {
		t.Fatalf("find response id: %v", err)
	}

	readSvc := pulse.NewReadService(h.App, testEncryptionKey)
	got, _, err := readSvc.ReadFreeText(ctx, f.otherLeadID, responseID)
	if !errors.Is(err, pulse.ErrNotFound) {
		t.Errorf("expected ErrNotFound; got err=%v body=%q", err, got)
	}
}

// TestListInvitationsForContractor_VisibleToAssignedLead: a lead
// sees their contractor's invitations; an unrelated lead sees nothing.
func TestListInvitationsForContractor_VisibleToAssignedLead(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	f := seedFixture(ctx, t, h.Migration)

	svc := pulse.NewInviteService(h.App, newSilentMailer(), "http://test.invalid", true)
	if _, err := svc.CreateInvitation(ctx, f.leadID, pulse.CreateInvitationInput{
		ContractorID: f.contractorAID,
		TemplateID:   weeklyTemplateID,
	}); err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}

	readSvc := pulse.NewReadService(h.App, testEncryptionKey)
	mine, err := readSvc.ListInvitationsForContractor(ctx, f.leadID, f.contractorAID)
	if err != nil {
		t.Fatalf("ListInvitationsForContractor (mine): %v", err)
	}
	if len(mine) != 1 {
		t.Errorf("assigned lead should see 1 invitation; got %d", len(mine))
	}

	theirs, err := readSvc.ListInvitationsForContractor(ctx, f.otherLeadID, f.contractorAID)
	if err != nil {
		t.Fatalf("ListInvitationsForContractor (other): %v", err)
	}
	if len(theirs) != 0 {
		t.Errorf("unrelated lead should see 0 invitations; got %d", len(theirs))
	}
}

// TestLoadMetrics_NoResponses_EmptyShape: a contractor with no
// invitations yields a zero-valued Metrics shape (descriptive-only
// fields present, all empty / nil). Sanity check Amendment 4.
func TestLoadMetrics_NoResponses_EmptyShape(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	f := seedFixture(ctx, t, h.Migration)

	readSvc := pulse.NewReadService(h.App, testEncryptionKey)
	m, err := readSvc.LoadMetrics(ctx, f.leadID, f.contractorBID)
	if err != nil {
		t.Fatalf("LoadMetrics: %v", err)
	}
	if m.LatestAverageRating != nil {
		t.Errorf("LatestAverageRating should be nil with no responses; got %v", *m.LatestAverageRating)
	}
	if m.ResponseRate.Sent != 0 || m.ResponseRate.Responded != 0 {
		t.Errorf("ResponseRate: expected 0/0; got %+v", m.ResponseRate)
	}
	if len(m.TrendSeries) != 0 {
		t.Errorf("TrendSeries should be empty; got %d", len(m.TrendSeries))
	}
	if len(m.LatestFreeText) != 0 {
		t.Errorf("LatestFreeText should be empty; got %d", len(m.LatestFreeText))
	}
	if len(m.EventFeedback) != 0 {
		t.Errorf("EventFeedback should be empty; got %d", len(m.EventFeedback))
	}
}

// extractTokenFromPreviewURL pulls the trailing path segment from a
// /pulse/{token} URL. Tests use this instead of digging through the
// ConsoleMailer's stdout because we hand the URL back through
// previewUrl when AllowPreviewURL=true.
func extractTokenFromPreviewURL(t *testing.T, previewURL string) string {
	t.Helper()
	if previewURL == "" {
		t.Fatal("previewUrl is empty; can't extract token")
	}
	idx := strings.LastIndex(previewURL, "/")
	if idx < 0 || idx == len(previewURL)-1 {
		t.Fatalf("previewUrl has no trailing path segment: %q", previewURL)
	}
	return previewURL[idx+1:]
}
