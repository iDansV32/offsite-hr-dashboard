// hr_dashboard_seed inserts deterministic local-dev fixture data so the
// lead UI has something realistic to render without manual psql.
//
// Safety:
//   - Refuses to run when HR_ENV is "production" or "prod".
//   - Requires DATABASE_URL, APP_DATABASE_URL, HR_COACHING_NOTE_KEY.
//   - Idempotent: detects an existing seeded lead by deterministic UUID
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
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/clientsledger"
	"offsite.com/hr-dashboard/internal/coaching"
	"offsite.com/hr-dashboard/internal/meetings"
	"offsite.com/hr-dashboard/internal/profiles"
	"offsite.com/hr-dashboard/internal/pulse"
	"offsite.com/hr-dashboard/internal/team"
)

// Deterministic UUIDs. The "5eed" prefix makes seed data easy to spot
// in the database — a real UUID is overwhelmingly unlikely to start
// this way.
var (
	leadUUID        = uuid.MustParse("5eed1ead-0000-0000-0000-000000000001")
	contractorAUUID = uuid.MustParse("5eedc011-0000-0000-0000-00000000000a")
	contractorBUUID = uuid.MustParse("5eedc011-0000-0000-0000-00000000000b")
	contractorCUUID = uuid.MustParse("5eedc011-0000-0000-0000-00000000000c") // past stewardship
	policyOwnerUUID = uuid.MustParse("5eed0900-0000-0000-0000-000000000001")
	// adminUUID is the seeded admin that grants the M5.1 invite_manager
	// capability to the demo lead. The admin is the GRANTER only — the
	// demo walk operates as the lead. Email is `@offsite.com` so the
	// real Google OAuth path would link if anyone ever signed in as
	// the admin, but the demo does not require that.
	adminUUID = uuid.MustParse("5eed0ad1-0000-0000-0000-000000000001")
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("seed failed: %v", err)
	}
}

func run() error {
	// Normalise so casing/whitespace can't bypass the refusal:
	// HR_ENV="Production" or "prod " must still be treated as prod.
	switch strings.ToLower(strings.TrimSpace(os.Getenv("HR_ENV"))) {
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
		// M4 family fixtures (M4.1 team, M4.2 bios, M4.3
		// clients) are idempotent via per-section probes. The
		// seed binary re-runs them on already-seeded DBs so a
		// `make seed` over an existing M1–M3 fixture set picks
		// up the M4 demo data without a full reset.
		if err := seedM4(ctx, appPool, migPool); err != nil {
			return err
		}
		// M5.1 invite_manager grant. Idempotent — a re-run over
		// an older seed lands the capability without disturbing
		// the rest of the fixture. Requires the admin row to
		// exist too; if it doesn't, log a hint pointing at
		// `make db-reset` rather than silently break the demo.
		if err := ensureAdminExistsForCapability(ctx, migPool); err != nil {
			return err
		}
		if err := insertCapabilities(ctx, migPool); err != nil {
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
	if err := seedM4(ctx, appPool, migPool); err != nil {
		return err
	}
	if err := insertCapabilities(ctx, migPool); err != nil {
		return err
	}

	printSummary()
	return nil
}

// ensureAdminExistsForCapability is called only on the
// already-seeded reseed path. The admin row was added by the
// M5.1 demo-prep slice; an older DB that was seeded before
// that change won't have it. We INSERT idempotently here so
// `insertCapabilities` can find a non-self granter.
//
// In the fresh-seed path the admin row is inserted via
// `insertPersonnel` and this helper is not called.
func ensureAdminExistsForCapability(ctx context.Context, pool *pgxpool.Pool) error {
	var exists bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM people WHERE id = $1)`, adminUUID,
	).Scan(&exists); err != nil {
		return fmt.Errorf("probe admin: %w", err)
	}
	if exists {
		return nil
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO people (id, role, display_name, identity_source, email)
		VALUES ($1, 'admin', 'Offsite Admin', 'magic_link', 'admin@offsite.com')`,
		adminUUID,
	); err != nil {
		return fmt.Errorf("insert admin: %w", err)
	}
	return nil
}

// seedMeetings drives meetings.Sync against a deterministic FakeClient
// so the dev UI lands on populated meeting intelligence. Uses the real
// sync path (RLS, service principal, classification, idempotent
// upsert) — same code that production runs.
func seedMeetings(ctx context.Context, pool *pgxpool.Pool) error {
	const (
		leadEmail        = "madison.crane@offsite.com"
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
				{Email: leadEmail, DisplayName: "Madison Crane"},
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
				{Email: leadEmail, DisplayName: "Madison Crane"},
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
				{Email: leadEmail, DisplayName: "Madison Crane"},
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
	// Email is populated so the SSO link-by-email flow (M3.x +
	// M5.1) has something to match against in local dev.
	//
	// Madison (the lead) + Admin use `@offsite.com` so the real
	// Google OAuth path with HOSTED_DOMAIN=offsite.com will link
	// either of them on first sign-in. Contractors stay on
	// `example.com` — they're not signing in as part of the M5.1
	// demo walk (the walk INVITES a fresh @offsite.com account
	// during the demo; the seeded contractors exist to populate
	// the dashboard surfaces around the operator).
	stmts := []struct {
		id    uuid.UUID
		role  string
		name  string
		email string
	}{
		{leadUUID, "lead", "Madison Crane", "madison.crane@offsite.com"},
		{adminUUID, "admin", "Offsite Admin", "admin@offsite.com"},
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

// insertCapabilities grants Madison the M5.1 `invite_manager`
// capability so the demo walk exercises the lead+capability
// path (NOT the admin role). The grant is idempotent: on a
// re-run the unique partial index
// `person_capabilities_active` would refuse a duplicate
// active row, so we probe first.
//
// `granted_by` is the seeded admin (NOT Madison herself —
// the `pc_grantor_distinct` CHECK refuses self-grant of
// `invite_manager`). Reason is verbatim and meaningful
// because the row sticks around for audit.
func insertCapabilities(ctx context.Context, pool *pgxpool.Pool) error {
	var exists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM person_capabilities
			 WHERE person_id  = $1
			   AND capability = 'invite_manager'
			   AND revoked_at IS NULL
		)`, leadUUID,
	).Scan(&exists); err != nil {
		return fmt.Errorf("probe invite_manager: %w", err)
	}
	if exists {
		return nil
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO person_capabilities
		    (person_id, capability, granted_by, granted_reason)
		VALUES ($1, 'invite_manager', $2,
		        'Demo seed: granted to the team lead so the lead-with-capability path is exercisable end-to-end without promoting her to admin (M5.1 §4 binding).')`,
		leadUUID, adminUUID,
	); err != nil {
		return fmt.Errorf("grant invite_manager: %w", err)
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

// seedM4 lands the M4 family demo fixtures so the dev UI
// has something meaningful to render on /dashboard/team,
// /dashboard/clients, and /dashboard/contractors/{id}/profile.
//
// Three blocks, each idempotent via a per-section probe:
//
//  1. M4.2 profiles — populate Madison + Aurora + Tomás +
//     Renata with realistic position / location / hometown /
//     hire date so the M4.1 roster card and the M4.2 bio page
//     both show populated content. Madison's row gets
//     team_name = "dolphin pod" so the team header reads
//     something other than the derived "Madison's Pod"
//     fallback.
//
//  2. M4.3 APSM fixture — call clientsledger.SeedAPSMFixture
//     to create the client org + contact + event + draft
//     offer the M4.3 design's A12 binding describes. Then
//     send the offer (draft → sent) and assign Aurora so
//     the contractor surface has an event to read.
//
//  3. M4.1 kudos — three posts on Madison's team so the
//     kudos thread isn't empty: Madison welcomes Aurora,
//     Aurora thanks the team, and one mention chip to
//     demonstrate the @-mention rendering. Tombstones land
//     elsewhere via the test suite; we don't seed a
//     tombstone here so the demo thread looks alive.
//
// None of these are blocking for boot — a missing demo block
// prints a hint but continues; tests don't depend on the seed
// running.
func seedM4(ctx context.Context, appPool, migPool *pgxpool.Pool) error {
	if err := seedM4Profiles(ctx, appPool); err != nil {
		return fmt.Errorf("seedM4: profiles: %w", err)
	}
	apsmIDs, err := seedM4APSM(ctx, appPool, migPool)
	if err != nil {
		return fmt.Errorf("seedM4: APSM: %w", err)
	}
	if apsmIDs != nil {
		if err := seedM4Assignment(ctx, appPool, migPool, apsmIDs); err != nil {
			return fmt.Errorf("seedM4: assignment: %w", err)
		}
	}
	if err := seedM4Kudos(ctx, appPool, migPool); err != nil {
		return fmt.Errorf("seedM4: kudos: %w", err)
	}
	return nil
}

// seedM4Profiles upserts realistic M4.2 profile rows for the
// seeded personnel. Idempotent: probes for an existing
// position_title on Madison's row and short-circuits if
// present. The trigger on person_profiles writes one history
// row per INSERT/UPDATE; the seed exercises both paths.
func seedM4Profiles(ctx context.Context, appPool *pgxpool.Pool) error {
	// Idempotency probe: if Madison already has a position_title,
	// we've seeded M4.2 already.
	var leadPos *string
	if err := appPool.QueryRow(ctx, `
		SELECT pp.position_title
		  FROM person_profiles pp
		 WHERE pp.person_id = $1`, leadUUID,
	).Scan(&leadPos); err == nil && leadPos != nil && *leadPos != "" {
		fmt.Println("seed: M4.2 profiles already populated, skipping")
		return nil
	}

	type profileRow struct {
		actor      uuid.UUID
		position   string
		hometown   string
		currentLoc string
		timezone   string
		hireDate   string
		aboutMe    string
		teamName   string // only meaningful for leads
		photoURL   string // optional
	}
	rows := []profileRow{
		{
			actor:      leadUUID,
			position:   "Director of People Operations",
			hometown:   "Austin, TX",
			currentLoc: "Lisbon, PT",
			timezone:   "Europe/Lisbon",
			hireDate:   "2020-09-14",
			aboutMe:    "Long-time facilitator of offsites + small-group programming. Recently relocated to Lisbon; happiest with a whiteboard, a thermos of coffee, and the next agenda draft.",
			teamName:   "dolphin pod",
		},
		{
			actor:      contractorAUUID,
			position:   "Senior offsite planner",
			hometown:   "Lima, PE",
			currentLoc: "Berlin, DE",
			timezone:   "Europe/Berlin",
			hireDate:   "2024-03-04",
			aboutMe:    "Coming up on a year with the team. Operating mostly out of Berlin; previously ran retreat ops out of São Paulo.",
		},
		{
			actor:      contractorBUUID,
			position:   "Logistics + venue ops",
			hometown:   "Boulder, CO",
			currentLoc: "Mexico City, MX",
			timezone:   "America/Mexico_City",
			hireDate:   "2025-04-21",
			aboutMe:    "Two weeks in. Background in hotel-side conference ops; here to ramp on offsite-specific vendor flow.",
		},
	}

	for _, r := range rows {
		var (
			photoURL *string
			hireDate *string
			teamName *string
		)
		if r.photoURL != "" {
			photoURL = &r.photoURL
		}
		if r.hireDate != "" {
			hireDate = &r.hireDate
		}
		if r.teamName != "" {
			teamName = &r.teamName
		}
		if _, err := profiles.UpdateMyProfile(ctx, appPool, profiles.UpdateProfileInput{
			ActorID:         r.actor,
			RequestID:       uuid.New(),
			ProfilePhotoURL: photoURL,
			Hometown:        stringPtr(r.hometown),
			CurrentLocation: stringPtr(r.currentLoc),
			Timezone:        stringPtr(r.timezone),
			PositionTitle:   stringPtr(r.position),
			HireDate:        hireDate,
			AboutMe:         stringPtr(r.aboutMe),
			TeamName:        teamName,
		}); err != nil {
			return fmt.Errorf("upsert profile %s: %w", r.actor, err)
		}
	}
	fmt.Println("seed: M4.2 profiles populated (Madison/Aurora/Tomás + Madison's team_name='dolphin pod')")
	return nil
}

// seedM4APSM seeds the M4.3 A12 APSM fixture and transitions
// the draft offer to 'sent'. Returns the fixture IDs so the
// caller can chain an assignment.
//
// Idempotent via SeedAPSMFixture (which reuses an existing
// APSM org for the same lead). The SendOffer call swallows
// ErrOfferStateInvalid so a re-run on an already-sent offer
// is a no-op.
func seedM4APSM(ctx context.Context, appPool, migPool *pgxpool.Pool) (*clientsledger.APSMFixtureIDs, error) {
	_ = migPool // not used; SeedAPSMFixture is idempotent on its own
	ids, err := clientsledger.SeedAPSMFixture(ctx, appPool, leadUUID)
	if err != nil {
		return nil, fmt.Errorf("APSM fixture: %w", err)
	}
	if _, err := clientsledger.SendOffer(ctx, appPool, clientsledger.SendOfferInput{
		ActorID:   leadUUID,
		RequestID: uuid.New(),
		EventID:   ids.EventID,
		OfferID:   ids.OfferID,
	}); err != nil {
		if !errors.Is(err, clientsledger.ErrOfferStateInvalid) {
			return nil, fmt.Errorf("send APSM offer: %w", err)
		}
	}
	fmt.Println("seed: M4.3 APSM fixture landed (org + contact + sent offer)")
	return ids, nil
}

// seedM4Assignment assigns Aurora to the APSM event so the
// contractor's /dashboard/client-events surface has a row to
// render.
//
// Idempotent: probes via the migration pool (bypassing RLS)
// for an existing active assignment.
func seedM4Assignment(ctx context.Context, appPool, migPool *pgxpool.Pool, apsm *clientsledger.APSMFixtureIDs) error {
	var existing bool
	if err := migPool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM event_assignments
			 WHERE event_id = $1 AND contractor_id = $2
			   AND ended_at IS NULL
		)`,
		apsm.EventID, contractorAUUID,
	).Scan(&existing); err == nil && existing {
		fmt.Println("seed: APSM assignment for Aurora already present, skipping")
		return nil
	}

	if _, err := clientsledger.AssignContractor(ctx, appPool, clientsledger.AssignContractorInput{
		ActorID:      leadUUID,
		RequestID:    uuid.New(),
		EventID:      apsm.EventID,
		ContractorID: contractorAUUID,
		RoleLabel:    "Event Lead",
	}); err != nil {
		return fmt.Errorf("assign Aurora to APSM: %w", err)
	}
	fmt.Println("seed: Aurora assigned to APSM 2025 Offsite")
	return nil
}

// seedM4Kudos posts three kudos on Madison's team so the kudos
// thread has content on first render.
//
// Idempotent: probes via the migration pool (bypassing RLS)
// for any existing kudos on the team; if present, skips.
func seedM4Kudos(ctx context.Context, appPool, migPool *pgxpool.Pool) error {
	var existing int
	if err := migPool.QueryRow(ctx, `
		SELECT count(*) FROM team_kudos_posts WHERE team_id = $1`,
		leadUUID,
	).Scan(&existing); err == nil && existing > 0 {
		fmt.Println("seed: kudos thread already populated, skipping")
		return nil
	}

	type kudosRow struct {
		actor   uuid.UUID
		body    string
		mention uuid.UUID
	}
	rows := []kudosRow{
		{
			actor: leadUUID,
			body:  "Welcome to the pod, Tomás! Looking forward to ramping you in on the APSM run.",
		},
		{
			actor:   contractorAUUID,
			body:    "Big thanks to the team for the handoff doc on APSM headcount tracking. Saved me half a day.",
			mention: leadUUID,
		},
		{
			actor: contractorAUUID,
			body:  "Heads-up: confirmed venue walkthrough is the second week of October. I'll send around timings once flights are booked.",
		},
	}
	for _, r := range rows {
		in := team.CreateKudosInput{
			ActorID:   r.actor,
			RequestID: uuid.New(),
			TeamID:    leadUUID, // team_id == lead.person_id (M4.1 A1)
			Body:      r.body,
		}
		if r.mention != uuid.Nil {
			in.MentionedPersonID = r.mention
		}
		if _, err := team.CreateKudos(ctx, appPool, in); err != nil {
			return fmt.Errorf("post kudos: %w", err)
		}
	}
	fmt.Println("seed: 3 kudos posts landed on the dolphin pod thread")
	return nil
}

// stringPtr is a small helper for the seed's text fields.
func stringPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func printSummary() {
	fmt.Println()
	fmt.Println("=========================================================")
	fmt.Println("  HR Coaching Dashboard — local-dev seed applied")
	fmt.Println("=========================================================")
	fmt.Println()
	fmt.Printf("  Lead UUID:        %s\n", leadUUID)
	fmt.Println("  Lead name:        Madison Crane")
	fmt.Println("  Lead email:       madison.crane@offsite.com")
	fmt.Println("  Capability:       invite_manager (M5.1 §4)")
	fmt.Println("  (Paste the UUID into the dev actor selector; OR")
	fmt.Println("   sign in via Google as madison.crane@offsite.com")
	fmt.Println("   to exercise the real OAuth link-by-email branch.)")
	fmt.Println()
	fmt.Printf("  Admin UUID:       %s\n", adminUUID)
	fmt.Println("  Admin name:       Offsite Admin")
	fmt.Println("  Admin email:      admin@offsite.com")
	fmt.Println("  (Granter of Madison's invite_manager capability.")
	fmt.Println("   The demo walk DOES NOT sign in as the admin —")
	fmt.Println("   Madison + invite_manager is the operator path.)")
	fmt.Println()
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
	fmt.Println()
	fmt.Println("  M4 demo data (stabilization pass):")
	fmt.Println("    · M4.2 profiles for Madison / Aurora / Tomás")
	fmt.Println("      (position, hometown, current location, hire date,")
	fmt.Println("       about-me; no profile photos — generated avatars")
	fmt.Println("       render the initials.  M5.x: profile images can")
	fmt.Println("       now be uploaded via the editor; see")
	fmt.Println("       docs/M5.1-demo-checklist.md §profile-photo-upload.)")
	fmt.Println("    · M4.1 team_name='dolphin pod' on Madison's profile —")
	fmt.Println("      /dashboard/team header reads 'dolphin pod'")
	fmt.Println("    · M4.1 three kudos posts on the dolphin pod thread")
	fmt.Println("      (one with a mention chip; none tombstoned)")
	fmt.Println("    · M4.3 APSM fixture — client_orgs + contact + event")
	fmt.Println("      + sent offer ($1,560); Aurora assigned (Event Lead)")
	fmt.Println("    · /dashboard/clients (lead) and /dashboard/client-events")
	fmt.Println("      (contractor=Aurora) both surface the APSM event")
	fmt.Println()
	fmt.Println("  Next: see docs/M5.1-demo-checklist.md for the click-by-")
	fmt.Println("  click invite + bulk-pulse walk (Console + Real-email).")
	fmt.Println("=========================================================")
}
