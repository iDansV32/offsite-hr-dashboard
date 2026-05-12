// hr_dashboard_seed inserts deterministic local-dev fixture data so the
// lead UI has something realistic to render without manual psql.
//
// Safety:
//   * Refuses to run when HR_ENV is "production" or "prod".
//   * Requires DATABASE_URL, APP_DATABASE_URL, HR_COACHING_NOTE_KEY.
//   * Idempotent: detects an existing seeded lead by deterministic UUID
//     and exits without changes if already applied.
//
// Service-layer paths are used wherever they exist (note writes,
// corrections, redaction requests, redactions), so seed data respects
// the same RLS, encryption, grant, and audit invariants as production
// writes. Personnel rows (people, relationships, consents) are inserted
// directly via the migration role because no service layer for those
// exists yet.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/coaching"
	"offsite.com/hr-dashboard/internal/meetings"
	"offsite.com/hr-dashboard/internal/pulse"
)

// Deterministic UUIDs. The "5eed" prefix makes seed data easy to spot
// in the database — a real UUID is overwhelmingly unlikely to start
// this way.
var (
	leadUUID         = uuid.MustParse("5eed1ead-0000-0000-0000-000000000001")
	contractorAUUID  = uuid.MustParse("5eedc011-0000-0000-0000-00000000000a")
	contractorBUUID  = uuid.MustParse("5eedc011-0000-0000-0000-00000000000b")
	contractorCUUID  = uuid.MustParse("5eedc011-0000-0000-0000-00000000000c") // past stewardship
	policyOwnerUUID  = uuid.MustParse("5eed0900-0000-0000-0000-000000000001")
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("seed failed: %v", err)
	}
}

func run() error {
	switch os.Getenv("HR_ENV") {
	case "production", "prod":
		return errors.New("refusing to seed in HR_ENV=production/prod")
	}

	ctx := context.Background()

	migURL := os.Getenv("DATABASE_URL")
	appURL := os.Getenv("APP_DATABASE_URL")
	respURL := os.Getenv("PULSE_RESPONDER_DATABASE_URL")
	encKey := os.Getenv("HR_COACHING_NOTE_KEY")
	if migURL == "" || appURL == "" {
		return errors.New("DATABASE_URL and APP_DATABASE_URL are required")
	}
	if encKey == "" {
		return errors.New("HR_COACHING_NOTE_KEY is required")
	}

	migPool, err := pgxpool.New(ctx, migURL)
	if err != nil {
		return fmt.Errorf("connect migration pool: %w", err)
	}
	defer migPool.Close()

	appPool, err := pgxpool.New(ctx, appURL)
	if err != nil {
		return fmt.Errorf("connect app pool: %w", err)
	}
	defer appPool.Close()

	// Pulse responder pool is OPTIONAL — when missing, the seed
	// skips the pulse fixtures (and prints a hint). Real dev
	// environments set PULSE_RESPONDER_DATABASE_URL via .env.example
	// after migration 019/020 land.
	var respPool *pgxpool.Pool
	if respURL != "" {
		respPool, err = pgxpool.New(ctx, respURL)
		if err != nil {
			return fmt.Errorf("connect responder pool: %w", err)
		}
		defer respPool.Close()
	}

	// Idempotency: if the lead row exists already, skip everything.
	var leadExists bool
	if err := migPool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM people WHERE id = $1)`, leadUUID,
	).Scan(&leadExists); err != nil {
		return fmt.Errorf("check existing seed: %w", err)
	}
	if leadExists {
		fmt.Println("seed: already applied, skipping personnel + notes")
		// Meetings are idempotent (UNIQUE on fireflies_meeting_id); rerun
		// them even on already-seeded DBs so M3.1a fixtures land for an
		// older personnel seed.
		if err := seedMeetings(ctx, appPool); err != nil {
			return err
		}
		if err := seedPulses(ctx, appPool, respPool, migPool, encKey); err != nil {
			return err
		}
		printSummary()
		return nil
	}

	fmt.Println("seed: applying...")

	if err := insertPersonnel(ctx, migPool); err != nil {
		return err
	}
	if err := insertRelationships(ctx, migPool); err != nil {
		return err
	}
	if err := insertConsents(ctx, migPool); err != nil {
		return err
	}

	// Notes about contractor A — the main demo surface. Order matters
	// because we'll create a correction referencing one of these.
	if _, err := writeNote(ctx, appPool, encKey, contractorAUUID,
		"Strong 1:1 this week — clear on the new accountability rubric. Following up on the dashboard concerns from Q2.",
		"shared", uuid.Nil); err != nil {
		return err
	}
	if _, err := writeNote(ctx, appPool, encKey, contractorAUUID,
		"Heads-up only: I'm watching how she handles the partner escalation. Not a concern yet, just noting it.",
		"private", uuid.Nil); err != nil {
		return err
	}
	noteWithCorrection, err := writeNote(ctx, appPool, encKey, contractorAUUID,
		"Pairing call today went well. She walked through the renewal pipeline confidently.",
		"shared", uuid.Nil)
	if err != nil {
		return err
	}
	if _, err := writeNote(ctx, appPool, encKey, contractorAUUID,
		"Correction: the pairing call was about churn analysis, not renewals — I mis-stated the topic.",
		"shared", noteWithCorrection.RecordID); err != nil {
		return err
	}

	// A note that will become a redacted tombstone.
	noteToRedact, err := writeNote(ctx, appPool, encKey, contractorAUUID,
		"This entry contains content that shouldn't be on the record. Will request redaction.",
		"shared", uuid.Nil)
	if err != nil {
		return err
	}
	// Request + resolve via the policy owner.
	requested, err := requestRedaction(ctx, appPool, encKey, noteToRedact.RecordID, "inaccurate", "demo: inaccurate content")
	if err != nil {
		return err
	}
	if err := resolveRedaction(ctx, appPool, noteToRedact.RecordID, requested.RedactionRequestID, encKey); err != nil {
		return err
	}

	// A note with a still-pending redaction request — UI should show
	// the "redaction requested · pending" banner.
	notePending, err := writeNote(ctx, appPool, encKey, contractorAUUID,
		"This one will sit with a pending redaction request so the UI shows the pending banner.",
		"shared", uuid.Nil)
	if err != nil {
		return err
	}
	if _, err := requestRedaction(ctx, appPool, encKey, notePending.RecordID,
		"subject_request", "demo: pending request for UI"); err != nil {
		return err
	}

	// Seed a single note for Tomás before revoking consent — this row
	// stays in the DB but, after the next statement, the lead can't
	// read it. Consent revocation invalidates reads of pre-revocation
	// data (the deny_consent_missing rule from Doc 3 / step 5), so the
	// v0.5 lead timeline for Tomás returns zero visible notes after
	// this seed completes. The composer is paused via the canWrite
	// flag too. The row exists for completeness (it's there if a
	// future policy-review surface ever needs to see it) but the lead
	// UI does not surface it.
	if _, err := writeNote(ctx, appPool, encKey, contractorBUUID,
		"Initial sync with Tomás. He's ramping on the new account playbook.",
		"shared", uuid.Nil); err != nil {
		return err
	}
	if _, err := migPool.Exec(ctx, `
		UPDATE consents SET revoked_at = NOW()
		WHERE person_id = $1 AND purpose_name = 'manual_coaching_note'`,
		contractorBUUID,
	); err != nil {
		return fmt.Errorf("revoke B consent: %w", err)
	}

	if err := seedMeetings(ctx, appPool); err != nil {
		return err
	}
	if err := seedPulses(ctx, appPool, respPool, migPool, encKey); err != nil {
		return err
	}

	printSummary()
	return nil
}

// seedMeetings drives meetings.Sync against a deterministic FakeClient
// so the dev UI lands on populated meeting intelligence. Uses the real
// sync path (RLS, service principal, classification, idempotent
// upsert) — same code that production runs.
func seedMeetings(ctx context.Context, pool *pgxpool.Pool) error {
	const (
		leadEmail        = "lola.reyes@example.com"
		contractorAEmail = "aurora.sato@example.com"
		contractorBEmail = "tomas.albright@example.com"
	)
	transcripts := []meetings.FirefliesTranscript{
		{
			ID:             "seed-ff-001",
			Title:          "1:1 — performance review",
			DateString:     time.Now().UTC().Add(-72 * time.Hour).Format(time.RFC3339),
			Duration:       45,
			OrganizerEmail: leadEmail,
			TranscriptURL:  "https://app.fireflies.ai/view/seed-001",
			MeetingLink:    "https://zoom.us/j/seed001",
			Attendees: []meetings.FirefliesAttendee{
				{Email: leadEmail, DisplayName: "Lola Reyes"},
				{Email: contractorAEmail, DisplayName: "Aurora Sato"},
			},
		},
		{
			ID:             "seed-ff-002",
			Title:          "Renewal pipeline walkthrough",
			DateString:     time.Now().UTC().Add(-10 * 24 * time.Hour).Format(time.RFC3339),
			Duration:       30,
			OrganizerEmail: leadEmail,
			TranscriptURL:  "https://app.fireflies.ai/view/seed-002",
			Attendees: []meetings.FirefliesAttendee{
				{Email: leadEmail, DisplayName: "Lola Reyes"},
				{Email: contractorAEmail, DisplayName: "Aurora Sato"},
			},
		},
		{
			ID:             "seed-ff-003",
			Title:          "Q2 team sync",
			DateString:     time.Now().UTC().Add(-17 * 24 * time.Hour).Format(time.RFC3339),
			Duration:       60,
			OrganizerEmail: leadEmail,
			TranscriptURL:  "https://app.fireflies.ai/view/seed-003",
			MeetingLink:    "https://meet.google.com/abc-defg-hij",
			Attendees: []meetings.FirefliesAttendee{
				{Email: leadEmail, DisplayName: "Lola Reyes"},
				{Email: contractorAEmail, DisplayName: "Aurora Sato"},
				{Email: contractorBEmail, DisplayName: "Tomas Albright"},
			},
		},
	}
	client := &meetings.FakeClient{Pages: [][]meetings.FirefliesTranscript{transcripts, {}}}
	// Silent logger — seed already prints its own summary.
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := meetings.Sync(ctx, pool, client, meetings.SyncOptions{Logger: logger}); err != nil {
		return fmt.Errorf("seed meetings: %w", err)
	}
	return nil
}

// seedPulses lands two pulse fixtures on Aurora's profile so the dev
// UI has populated pulse metrics:
//
//  1. One responded weekly invitation: lead creates → resolves
//     token → submits answers (likert + free text). Goes through
//     the real services so RLS, encryption, audit all exercise.
//  2. One expired weekly invitation: created via the app role, then
//     bumped via the migration role so its expires_at is in the past.
//     Surfaces in the UI as "expired" / contributes to the response-
//     rate denominator without inflating the responded count.
//
// The pulse responder pool is optional. When it's missing the
// function prints a hint and skips; this keeps `make seed` working
// on machines that haven't picked up the PULSE_RESPONDER_DATABASE_URL
// env yet.
//
// Idempotent: a marker query (looking for Aurora's existing pulse
// invitations) short-circuits the work, so re-running the seed
// doesn't accumulate test pulses.
func seedPulses(ctx context.Context, appPool, respPool, migPool *pgxpool.Pool, encKey string) error {
	if respPool == nil {
		fmt.Println("seed: PULSE_RESPONDER_DATABASE_URL not set; skipping pulse fixtures")
		return nil
	}

	// Idempotency check.
	var existing int
	if err := migPool.QueryRow(ctx,
		`SELECT count(*) FROM pulse_invitations WHERE person_id = $1`, contractorAUUID,
	).Scan(&existing); err != nil {
		return fmt.Errorf("count pulses: %w", err)
	}
	if existing > 0 {
		fmt.Println("seed: pulse fixtures already present, skipping")
		return nil
	}

	mailer := &pulse.ConsoleMailer{
		Writer: io.Discard, // silence the seed's stdout
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	inviteSvc := pulse.NewInviteService(appPool, mailer, "http://127.0.0.1:8090", true)
	respSvc := pulse.NewRespondService(respPool, encKey)

	// 1) Responded invitation. Tokens never leave the seed
	// process — we extract from the InviteService result, hand it
	// straight to the responder, and submit.
	weeklyTemplate := uuid.MustParse("a17e0001-0000-0000-0000-000000000001")
	weeklyLikertQ := uuid.MustParse("a17e0001-0000-0000-0000-00000000000a")
	weeklyFreeTextQ := uuid.MustParse("a17e0001-0000-0000-0000-00000000000b")

	respondedRes, err := inviteSvc.CreateInvitation(ctx, leadUUID, pulse.CreateInvitationInput{
		ContractorID: contractorAUUID,
		TemplateID:   weeklyTemplate,
	})
	if err != nil {
		return fmt.Errorf("seed responded pulse: create: %w", err)
	}
	rawToken := extractTokenFromURL(respondedRes.PreviewURL)
	rating := 4
	body := "Solid week. Renewal pipeline feels under control."
	if _, err := respSvc.Submit(ctx, rawToken, []pulse.SubmittedAnswer{
		{QuestionID: weeklyLikertQ, IntValue: &rating},
		{QuestionID: weeklyFreeTextQ, FreeText: &body},
	}); err != nil {
		return fmt.Errorf("seed responded pulse: submit: %w", err)
	}

	// 2) Expired invitation: create via app role, then nudge
	// expires_at into the past via migration role + manually flip
	// status='expired'. The token_hash stays untouched — the row
	// just isn't resolvable any more.
	expiredRes, err := inviteSvc.CreateInvitation(ctx, leadUUID, pulse.CreateInvitationInput{
		ContractorID: contractorAUUID,
		TemplateID:   weeklyTemplate,
	})
	if err != nil {
		return fmt.Errorf("seed expired pulse: create: %w", err)
	}
	if _, err := migPool.Exec(ctx, `
		UPDATE pulse_invitations
		SET expires_at = NOW() - INTERVAL '1 day',
		    sent_at    = NOW() - INTERVAL '8 days',
		    status     = 'expired'
		WHERE id = $1`,
		expiredRes.Invitation.ID,
	); err != nil {
		return fmt.Errorf("seed expired pulse: backdate: %w", err)
	}

	fmt.Println("seed: 2 pulse invitations landed (1 responded, 1 expired)")
	return nil
}

func extractTokenFromURL(u string) string {
	if u == "" {
		return ""
	}
	for i := len(u) - 1; i >= 0; i-- {
		if u[i] == '/' {
			return u[i+1:]
		}
	}
	return u
}

// ---- inserts ----

func insertPersonnel(ctx context.Context, pool *pgxpool.Pool) error {
	// Email is populated so the SSO link-by-email flow (Step 8) has
	// something to match against in local dev. Domains are unowned
	// (example.com / example.org) — these never resolve to a real
	// Google Workspace; they exist purely so the lookup paths can
	// exercise both branches (sub match vs first-time link).
	stmts := []struct {
		id    uuid.UUID
		role  string
		name  string
		email string
	}{
		{leadUUID, "lead", "Lola Reyes", "lola.reyes@example.com"},
		{contractorAUUID, "contractor", "Aurora Sato", "aurora.sato@example.com"},
		{contractorBUUID, "contractor", "Tomás Albright", "tomas.albright@example.com"},
		{contractorCUUID, "contractor", "Renata Pell", "renata.pell@example.com"},
		{policyOwnerUUID, "policy_owner", "Policy Review", "policy@example.org"},
	}
	for _, p := range stmts {
		if _, err := pool.Exec(ctx, `
			INSERT INTO people (id, role, display_name, identity_source, email)
			VALUES ($1, $2, $3, 'magic_link', $4)`, p.id, p.role, p.name, p.email); err != nil {
			return fmt.Errorf("insert person %s: %w", p.name, err)
		}
	}
	return nil
}

func insertRelationships(ctx context.Context, pool *pgxpool.Pool) error {
	// Active for A and B; past for C (ended 30 days ago, started 200
	// days ago).
	if _, err := pool.Exec(ctx, `
		INSERT INTO relationships (contractor_id, lead_id, started_at)
		VALUES ($1, $2, NOW() - INTERVAL '60 days')`, contractorAUUID, leadUUID); err != nil {
		return fmt.Errorf("rel A: %w", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO relationships (contractor_id, lead_id, started_at)
		VALUES ($1, $2, NOW() - INTERVAL '14 days')`, contractorBUUID, leadUUID); err != nil {
		return fmt.Errorf("rel B: %w", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO relationships (contractor_id, lead_id, started_at, ended_at)
		VALUES ($1, $2, NOW() - INTERVAL '200 days', NOW() - INTERVAL '30 days')`,
		contractorCUUID, leadUUID); err != nil {
		return fmt.Errorf("rel C: %w", err)
	}
	return nil
}

func insertConsents(ctx context.Context, pool *pgxpool.Pool) error {
	// Active manual_coaching_note consent for A, B, C.
	for _, p := range []uuid.UUID{contractorAUUID, contractorBUUID, contractorCUUID} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO consents (person_id, source, purpose_name)
			VALUES ($1, 'direct', 'manual_coaching_note')`, p); err != nil {
			return fmt.Errorf("consent: %w", err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO consents (person_id, source, purpose_name)
			VALUES ($1, 'direct', 'timeline_view')`, p); err != nil {
			return fmt.Errorf("consent timeline_view: %w", err)
		}
	}
	return nil
}

// ---- service-layer paths (notes + redaction requests + redactions) ----

func writeNote(ctx context.Context, pool *pgxpool.Pool, key string, subjectID uuid.UUID, body, kind string, correctsID uuid.UUID) (*coaching.WriteResult, error) {
	res, err := coaching.WriteManualCoachingNote(ctx, pool, coaching.WriteRequest{
		ActorID:       leadUUID,
		SubjectID:     subjectID,
		RequestID:     uuid.New(),
		Body:          body,
		Kind:          kind,
		CorrectsID:    correctsID,
		EncryptionKey: key,
	})
	if err != nil {
		return nil, fmt.Errorf("write note: %w", err)
	}
	return res, nil
}

func requestRedaction(ctx context.Context, pool *pgxpool.Pool, key string, recordID uuid.UUID, category, justification string) (*coaching.RequestRedactionResult, error) {
	res, err := coaching.RequestRedaction(ctx, pool, coaching.RequestRedactionRequest{
		ActorID:        leadUUID,
		RecordID:       recordID,
		RequestID:      uuid.New(),
		ReasonCategory: category,
		Justification:  justification,
		EncryptionKey:  key,
	})
	if err != nil {
		return nil, fmt.Errorf("request redaction: %w", err)
	}
	return res, nil
}

func resolveRedaction(ctx context.Context, pool *pgxpool.Pool, recordID, requestID uuid.UUID, encKey string) error {
	if _, err := coaching.RedactCoachingNote(ctx, pool, coaching.RedactRequest{
		ActorID:            policyOwnerUUID,
		RecordID:           recordID,
		RequestID:          uuid.New(),
		Reason:             "demo: resolution via seed",
		RedactionRequestID: requestID,
		ResolutionCategory: "record_inaccurate",
		EncryptionKey:      encKey,
	}); err != nil {
		return fmt.Errorf("redact: %w", err)
	}
	return nil
}

func printSummary() {
	fmt.Println()
	fmt.Println("=========================================================")
	fmt.Println("  HR Coaching Dashboard — local-dev seed applied")
	fmt.Println("=========================================================")
	fmt.Println()
	fmt.Printf("  Lead UUID:        %s\n", leadUUID)
	fmt.Println("  (Paste this into the dev actor selector in the UI.)")
	fmt.Println()
	fmt.Println("  Lead name:        Lola Reyes")
	fmt.Println("  Active crew:      Aurora Sato, Tomás Albright")
	fmt.Println("  Past stewardship: Renata Pell")
	fmt.Println()
	fmt.Println("  Aurora's record contains:")
	fmt.Println("    · shared notes")
	fmt.Println("    · a restricted note")
	fmt.Println("    · a correction entry")
	fmt.Println("    · a redacted tombstone")
	fmt.Println("    · a note with a pending redaction request")
	fmt.Println()
	fmt.Println("  Tomás has a seeded note in the DB, but revoked")
	fmt.Println("  manual_coaching_note consent means the v0.5 lead timeline")
	fmt.Println("  returns no visible notes and the composer is paused.")
	fmt.Println()
	fmt.Println("  Renata has no notes (past stewardship, demo only).")
	fmt.Println()
	fmt.Println("  Aurora's profile also has 3 Fireflies meeting records")
	fmt.Println("  ingested via the meetings.Sync path (M3.1a).")
	fmt.Println()
	fmt.Println("  Aurora also has 2 pulse invitations (M3.2a):")
	fmt.Println("    · 1 responded (likert=4, free-text body)")
	fmt.Println("    · 1 expired (sent 8 days ago, never responded)")
	fmt.Println("  Pulse fixtures need PULSE_RESPONDER_DATABASE_URL set.")
	fmt.Println("=========================================================")
}
