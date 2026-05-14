package pulse_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/email"
	"offsite.com/hr-dashboard/internal/pulse"
)

// email_adapter_test.go — slice C tests for the pulse↔email
// adapter. Covers:
//
//   * Adapter computes sha256(RawToken) for the email_deliveries
//     row's token_digest. The raw token never crosses the wire to
//     email.Message.
//   * Adapter redacts the responder URL to "/pulse/[redacted]"
//     before handing to the inner mailer / logger.
//   * Adapter forwards AllowsPreviewURL from the inner mailer.
//   * Adapter's own log line carries the redacted URL only.
//   * Inner mailer's Send error surfaces as an error to the
//     caller (so pulse.InviteService.CreateInvitation's rollback
//     contract is preserved).
//   * Tripwire: there is no `type Mailer = email.Mailer` alias
//     in the pulse package (A3 binding).

// ---------- helpers ----------

// captureMailer records the email.Message the adapter hands to
// Send + returns a fixed delivery id or a configured error.
type captureMailer struct {
	allowsPreview bool
	returnErr     error
	captured      email.Message
	calls         int
}

func (c *captureMailer) Send(_ context.Context, msg email.Message) (uuid.UUID, error) {
	c.calls++
	c.captured = msg
	if c.returnErr != nil {
		return uuid.New(), c.returnErr
	}
	return uuid.New(), nil
}
func (c *captureMailer) AllowsPreviewURL() bool { return c.allowsPreview }
func (c *captureMailer) Name() string           { return "capture" }

// ---------- tests ----------

func TestEmailMailerAdapter_TranslatesPulseMessage(t *testing.T) {
	t.Parallel()
	cap := &captureMailer{allowsPreview: true}
	var logOut bytes.Buffer
	a := &pulse.EmailMailerAdapter{
		Inner:  cap,
		Logger: slog.New(slog.NewTextHandler(&logOut, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}

	const rawToken = "RAW-TOKEN-SHOULD-NEVER-LEAK-INTO-EMAIL-MESSAGE"
	pulseMsg := pulse.Message{
		InvitationID:    uuid.MustParse("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"),
		ContractorName:  "Renata Vélez",
		ContractorEmail: "renata@offsite.com",
		LeadName:        "Madison Crane",
		TemplateName:    "Weekly check-in",
		IntroCopy:       "Your lead sent you a quick check-in.",
		ExpiresAt:       time.Date(2026, 5, 21, 0, 0, 0, 0, time.UTC),
		RawToken:        rawToken,
		ResponseURL:     "https://app.example/pulse/" + rawToken,
	}

	if err := a.Send(context.Background(), pulseMsg); err != nil {
		t.Fatalf("adapter Send: %v", err)
	}
	if cap.calls != 1 {
		t.Errorf("inner.Send calls: got %d want 1", cap.calls)
	}

	got := cap.captured

	// Kind + correlation translated.
	if got.Kind != email.KindPulseInvite {
		t.Errorf("Kind: got %q want %q", got.Kind, email.KindPulseInvite)
	}
	if got.CorrelatedRecordType != "pulse_invitations" {
		t.Errorf("CorrelatedRecordType: got %q want pulse_invitations", got.CorrelatedRecordType)
	}
	if got.CorrelatedRecordID != pulseMsg.InvitationID {
		t.Errorf("CorrelatedRecordID: got %v want %v", got.CorrelatedRecordID, pulseMsg.InvitationID)
	}

	// Token digest is sha256(raw_token), NOT the raw token.
	wantDigest := sha256.Sum256([]byte(rawToken))
	if !bytes.Equal(got.TokenDigest, wantDigest[:]) {
		t.Error("TokenDigest != sha256(RawToken)")
	}
	// And the raw token must NOT appear in any captured email.Message field.
	if strings.Contains(got.Subject, rawToken) {
		t.Error("Subject leaked raw token")
	}
	if strings.Contains(got.RedactedURL, rawToken) {
		t.Error("RedactedURL leaked raw token")
	}

	// Redacted URL must end with /pulse/[redacted].
	if !strings.HasSuffix(got.RedactedURL, "/pulse/[redacted]") {
		t.Errorf("RedactedURL: got %q want suffix /pulse/[redacted]", got.RedactedURL)
	}

	// Subject + body sanity. Body is the existing pulse renderer's
	// output — must contain the lead name and the URL (the URL
	// itself, raw, is the dev delivery channel; we don't redact
	// PlainBody — see slice C scope notes on why ConsoleMailer dev
	// path keeps the raw URL in its rendered block).
	if !strings.Contains(got.Subject, pulseMsg.LeadName) {
		t.Errorf("Subject should mention lead name; got %q", got.Subject)
	}

	// Adapter log line: redacted URL only, no raw token.
	logLine := logOut.String()
	if strings.Contains(logLine, rawToken) {
		t.Errorf("adapter log MUST NOT contain raw token; got %q", logLine)
	}
	if !strings.Contains(logLine, "[redacted]") {
		t.Errorf("adapter log should mention [redacted]; got %q", logLine)
	}
}

func TestEmailMailerAdapter_AllowsPreviewURL_ForwardsToInner(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		inner bool
		want  bool
	}{
		{true, true},
		{false, false},
	} {
		a := pulse.NewEmailMailerAdapter(&captureMailer{allowsPreview: tc.inner})
		if got := a.AllowsPreviewURL(); got != tc.want {
			t.Errorf("AllowsPreviewURL with inner=%v: got %v want %v", tc.inner, got, tc.want)
		}
	}
}

func TestEmailMailerAdapter_PropagatesInnerError(t *testing.T) {
	t.Parallel()
	cap := &captureMailer{returnErr: errors.New("smtp 550 rejected")}
	a := pulse.NewEmailMailerAdapter(cap)

	err := a.Send(context.Background(), pulse.Message{
		InvitationID:    uuid.New(),
		ContractorName:  "X",
		ContractorEmail: "x@offsite.com",
		LeadName:        "L",
		TemplateName:    "Weekly",
		IntroCopy:       "c",
		ExpiresAt:       time.Now().Add(time.Hour),
		RawToken:        "tok",
		ResponseURL:     "http://x/pulse/tok",
	})
	if err == nil {
		t.Fatal("adapter Send: want inner error, got nil")
	}
	if !strings.Contains(err.Error(), "smtp 550 rejected") {
		t.Errorf("error chain should include inner message; got %v", err)
	}
}

func TestEmailMailerAdapter_NilInnerRefused(t *testing.T) {
	t.Parallel()
	a := &pulse.EmailMailerAdapter{}
	if err := a.Send(context.Background(), pulse.Message{
		ResponseURL: "x", RawToken: "y", InvitationID: uuid.New(),
	}); err == nil {
		t.Error("Send with nil Inner: want error")
	}
}

// TestNoMailerAliasInPulse_StaticTripwire — A3 binding tripwire.
//
// Slice C explicitly forbids `type Mailer = email.Mailer` (a type
// alias collapse). The adapter is the safety valve; an alias would
// remove the seam and re-coupled pulse to email's struct layout. A
// future slice may collapse the alias, but ONLY after the adapter
// has shipped and stabilized.
//
// We grep the pulse package source for the alias form. A simple
// substring match suffices — there's no legitimate reason for that
// exact form to appear in pulse/.
func TestNoMailerAliasInPulse_StaticTripwire(t *testing.T) {
	t.Parallel()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read pulse dir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		// Skip the test file itself (this very file references the
		// alias form in its docstring; that's the intentional
		// negative space).
		if strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		body, err := os.ReadFile(e.Name())
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		for _, forbidden := range []string{
			"type Mailer = email.Mailer",
			"type Mailer  = email.Mailer", // double-space form
			"type Message = email.Message",
			"type ConsoleMailer = email.ConsoleMailer",
		} {
			if bytes.Contains(body, []byte(forbidden)) {
				t.Errorf("A3 binding violated: %s contains %q", e.Name(), forbidden)
			}
		}
	}
}

// TestEmailMailerAdapter_WritesDeliveryRowEndToEnd: drive the
// adapter with a REAL email.ConsoleMailer backed by APP_DATABASE_URL.
// Confirms the full pulse → adapter → email.ConsoleMailer →
// email_deliveries round trip writes a row tagged kind='pulse_invite'
// and record_type='pulse_invitations', with sha256(raw_token) in
// token_digest.
func TestEmailMailerAdapter_WritesDeliveryRowEndToEnd(t *testing.T) {
	pool := requirePool(t)
	migPool := requireMigPool(t)
	sender := seedPersonPulse(t, migPool, "lead", "M5.1C adapter-snd")
	recipient := seedPersonPulse(t, migPool, "contractor", "M5.1C adapter-rcp")

	var bodyOut bytes.Buffer
	console := &email.ConsoleMailer{Pool: pool, Writer: &bodyOut, Logger: slog.Default()}
	adapter := pulse.NewEmailMailerAdapter(console).WithSentBy(sender)

	const rawToken = "ADAPTER-E2E-TOKEN-XYZ"
	invID := uuid.New()
	if err := adapter.Send(context.Background(), pulse.Message{
		InvitationID:    invID,
		ContractorID:    recipient,
		ContractorName:  "Renata",
		ContractorEmail: "renata@offsite.com",
		LeadID:          sender,
		LeadName:        "Madison",
		TemplateName:    "Weekly",
		IntroCopy:       "c",
		ExpiresAt:       time.Now().Add(time.Hour),
		RawToken:        rawToken,
		ResponseURL:     "https://app.example/pulse/" + rawToken,
	}); err != nil {
		t.Fatalf("adapter Send: %v", err)
	}

	// Find the email_deliveries row keyed by correlation. Use the
	// migration pool to avoid the SELECT purpose gate.
	var kind, recordType, redacted string
	var gotDigest []byte
	row := migPool.QueryRow(context.Background(),
		`SELECT kind::text, record_type, redacted_url, token_digest
		   FROM email_deliveries
		  WHERE record_id=$1 AND record_type='pulse_invitations'`,
		invID)
	if err := row.Scan(&kind, &recordType, &redacted, &gotDigest); err != nil {
		t.Fatalf("scan delivery row: %v", err)
	}
	if kind != "pulse_invite" {
		t.Errorf("kind: got %q want pulse_invite", kind)
	}
	if recordType != "pulse_invitations" {
		t.Errorf("record_type: got %q want pulse_invitations", recordType)
	}
	if !strings.Contains(redacted, "/pulse/[redacted]") {
		t.Errorf("redacted_url: got %q want to contain /pulse/[redacted]", redacted)
	}
	wantDigest := sha256.Sum256([]byte(rawToken))
	if !bytes.Equal(gotDigest, wantDigest[:]) {
		t.Error("token_digest != sha256(raw_token)")
	}

	// Cleanup the delivery row.
	_, _ = migPool.Exec(context.Background(),
		`DELETE FROM email_deliveries WHERE record_id=$1`, invID)
}

// ---------- pulse-side test helpers ----------

func requirePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	appURL := os.Getenv("APP_DATABASE_URL")
	if appURL == "" {
		t.Skip("APP_DATABASE_URL not set; skipping DB-bound adapter tests")
	}
	pool, err := pgxpool.New(context.Background(), appURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(func() { pool.Close() })
	return pool
}

func requireMigPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	migURL := os.Getenv("DATABASE_URL")
	if migURL == "" {
		t.Skip("DATABASE_URL not set; skipping DB-bound adapter tests")
	}
	pool, err := pgxpool.New(context.Background(), migURL)
	if err != nil {
		t.Fatalf("mig pool: %v", err)
	}
	t.Cleanup(func() { pool.Close() })
	return pool
}

func seedPersonPulse(t *testing.T, migPool *pgxpool.Pool, role, display string) uuid.UUID {
	t.Helper()
	uniq := display + "-" + uuid.New().String()[:8]
	var id uuid.UUID
	if err := migPool.QueryRow(context.Background(), `
		INSERT INTO people (role, display_name, identity_source, external_identity, auth_active)
		VALUES ($1, $2, 'magic_link', $3, true) RETURNING id`,
		role, display, uniq).Scan(&id); err != nil {
		t.Fatalf("seed person: %v", err)
	}
	t.Cleanup(func() {
		_, _ = migPool.Exec(context.Background(), `DELETE FROM email_deliveries WHERE to_person_id=$1 OR sent_by=$1`, id)
		_, _ = migPool.Exec(context.Background(), `DELETE FROM people WHERE id=$1`, id)
	})
	return id
}
