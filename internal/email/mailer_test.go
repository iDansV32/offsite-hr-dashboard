package email_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"log/slog"
	"net/smtp"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/email"
)

// mailer_test.go — slice C package-level tests for internal/email.
//
// Covers:
//   * ConsoleMailer inserts an email_deliveries row in 'queued',
//     flips it to 'sent', and writes the readable block.
//   * ConsoleMailer's structured log line carries redacted_url, not
//     the raw token.
//   * Row stores sha256 digest + redacted URL (never the raw token,
//     never the raw URL).
//   * ConsoleMailer reports AllowsPreviewURL() == true.
//   * SMTPMailer AllowsPreviewURL() == false.
//   * SMTPMailer.Send writes 'queued', flips to 'failed' on
//     transport error, and to 'sent' on transport success — with
//     the FAKE transport (no real socket).
//   * SMTPConfig.validate refuses RequireTLS=false.
//   * StartupCheck refuses ConsoleMailer in production.
//   * StartupCheck accepts ConsoleMailer in non-production.
//   * StartupCheck accepts SMTPMailer in production.
//   * Mailer interface's Send signature stays
//     (ctx, Message) (uuid.UUID, error) — caught by compile.

// ---------- StartupCheck ----------

func TestStartupCheck_RefusesConsoleInProduction(t *testing.T) {
	t.Parallel()
	cm := &email.ConsoleMailer{}
	for _, env := range []string{"production", "prod"} {
		if err := email.StartupCheck(env, cm); err == nil {
			t.Errorf("StartupCheck(%q, ConsoleMailer): want refusal, got nil", env)
		}
	}
}

func TestStartupCheck_AcceptsConsoleInNonProd(t *testing.T) {
	t.Parallel()
	cm := &email.ConsoleMailer{}
	for _, env := range []string{"", "development", "staging", "dev", "local"} {
		if err := email.StartupCheck(env, cm); err != nil {
			t.Errorf("StartupCheck(%q, ConsoleMailer): want nil, got %v", env, err)
		}
	}
}

func TestStartupCheck_AcceptsSMTPInProduction(t *testing.T) {
	t.Parallel()
	// Build an SMTPMailer with a valid config + fake transport so
	// we can probe StartupCheck without touching the network.
	cfg := email.SMTPConfig{
		Host:       "smtp.example.com",
		Port:       587,
		Username:   "u",
		Password:   "p",
		FromAddr:   "no-reply@offsite.com",
		RequireTLS: true,
	}
	mailer, err := email.NewSMTPMailer(nil_pool_for_startup_check(t), cfg)
	if err != nil {
		t.Fatalf("NewSMTPMailer: %v", err)
	}
	if err := email.StartupCheck("production", mailer); err != nil {
		t.Errorf("StartupCheck(production, SMTPMailer): want nil, got %v", err)
	}
}

// nil_pool_for_startup_check is a tiny accessory: StartupCheck never
// touches the pool (it just inspects Name()/AllowsPreviewURL()), so
// passing an unconnected pool is fine.
func nil_pool_for_startup_check(t *testing.T) *pgxpool.Pool {
	t.Helper()
	// pgxpool.New with an obviously-bad DSN doesn't dial until
	// Acquire; cheap to construct.
	p, err := pgxpool.New(context.Background(), "postgresql://unused:unused@127.0.0.1:1/unused?connect_timeout=1")
	if err != nil {
		t.Fatalf("pgxpool.New stub: %v", err)
	}
	return p
}

// ---------- SMTPConfig validation ----------

func TestSMTPConfig_RefusesPlaintext(t *testing.T) {
	t.Parallel()
	cfg := email.SMTPConfig{
		Host:       "smtp.example.com",
		Port:       587,
		Username:   "u",
		Password:   "p",
		FromAddr:   "no-reply@offsite.com",
		RequireTLS: false, // poison
	}
	if _, err := email.NewSMTPMailer(nil_pool_for_startup_check(t), cfg); err == nil {
		t.Error("NewSMTPMailer with RequireTLS=false: want error, got nil")
	} else if !strings.Contains(err.Error(), "TLS") {
		t.Errorf("NewSMTPMailer error: want TLS-related, got %v", err)
	}
}

func TestSMTPConfig_RefusesMissingHost(t *testing.T) {
	t.Parallel()
	cfg := email.SMTPConfig{Port: 587, Username: "u", Password: "p", FromAddr: "x@offsite.com", RequireTLS: true}
	if _, err := email.NewSMTPMailer(nil_pool_for_startup_check(t), cfg); err == nil {
		t.Error("NewSMTPMailer with empty Host: want error")
	}
}

func TestSMTPConfig_RefusesFromAddrLineBreaks(t *testing.T) {
	t.Parallel()
	cfg := email.SMTPConfig{
		Host:       "smtp.example.com",
		Port:       587,
		Username:   "u",
		Password:   "p",
		FromAddr:   "no-reply@offsite.com\r\nBcc: attacker@example.com",
		RequireTLS: true,
	}
	if _, err := email.NewSMTPMailer(nil_pool_for_startup_check(t), cfg); err == nil {
		t.Fatal("NewSMTPMailer with newline-bearing FromAddr: want error")
	} else if !strings.Contains(err.Error(), "line breaks") {
		t.Fatalf("NewSMTPMailer error = %v, want line-break refusal", err)
	}
}

// ---------- SMTPMailer + fake transport ----------

// fakeSMTPTransport records the SendMail call shape + returns the
// configured outcome. Verifies SMTPMailer's queued→sent and
// queued→failed transitions without dialling a real server.
type fakeSMTPTransport struct {
	t               *testing.T
	wantTLSConfig   bool
	returnError     error
	returnPMsgID    string
	returnPResp     string
	sawAddr         string
	sawFrom         string
	sawTo           []string
	sawBody         string
	sawHadTLSConfig bool
}

func (f *fakeSMTPTransport) SendMail(_ context.Context, addr string, tlsConfig *tls.Config, _ smtp.Auth, from string, to []string, msg []byte) (string, string, error) {
	f.sawAddr = addr
	f.sawFrom = from
	f.sawTo = append([]string(nil), to...)
	f.sawBody = string(msg)
	f.sawHadTLSConfig = tlsConfig != nil
	if f.wantTLSConfig && tlsConfig == nil {
		f.t.Helper()
		f.t.Errorf("fakeSMTPTransport: expected non-nil tls.Config")
	}
	return f.returnPMsgID, f.returnPResp, f.returnError
}

func TestSMTPMailer_AllowsPreviewURL_False(t *testing.T) {
	t.Parallel()
	cfg := email.SMTPConfig{
		Host: "smtp.example.com", Port: 587, Username: "u", Password: "p",
		FromAddr: "no-reply@offsite.com", RequireTLS: true,
	}
	m, err := email.NewSMTPMailer(nil_pool_for_startup_check(t), cfg)
	if err != nil {
		t.Fatalf("NewSMTPMailer: %v", err)
	}
	if m.AllowsPreviewURL() {
		t.Error("SMTPMailer.AllowsPreviewURL: want false, got true")
	}
}

func TestSMTPMailer_RejectsHeaderLineBreaksBeforeQueue(t *testing.T) {
	t.Parallel()
	mailer := &email.SMTPMailer{}
	base := email.Message{
		ToEmail:   "renata@offsite.com",
		Subject:   "A short check-in",
		PlainBody: "body",
	}
	tests := []struct {
		name     string
		mutate   func(*email.Message)
		wantText string
	}{
		{
			name: "to email",
			mutate: func(msg *email.Message) {
				msg.ToEmail = "renata@offsite.com\r\nBcc: attacker@example.com"
			},
			wantText: "ToEmail",
		},
		{
			name: "subject",
			mutate: func(msg *email.Message) {
				msg.Subject = "Welcome\r\nBcc: attacker@example.com"
			},
			wantText: "Subject",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := base
			tt.mutate(&msg)
			_, err := mailer.Send(context.Background(), msg)
			if err == nil {
				t.Fatal("Send with newline-bearing header field: want error")
			}
			if !strings.Contains(err.Error(), tt.wantText) || !strings.Contains(err.Error(), "line breaks") {
				t.Fatalf("Send error = %v, want %s line-break refusal", err, tt.wantText)
			}
		})
	}
}

func TestSMTPMailer_FakeTransport_Sent(t *testing.T) {
	pool := requirePool(t)
	migPool := requireMigPool(t)
	recipient := seedPerson(t, migPool, "contractor", "M5.1C smtp-sent-rcp")
	sender := seedPerson(t, migPool, "lead", "M5.1C smtp-sent-snd")

	cfg := email.SMTPConfig{
		Host: "smtp.example.com", Port: 587, Username: "u", Password: "p",
		FromAddr: "no-reply@offsite.com", RequireTLS: true,
	}
	m, err := email.NewSMTPMailer(pool, cfg)
	if err != nil {
		t.Fatalf("NewSMTPMailer: %v", err)
	}
	fake := &fakeSMTPTransport{t: t, wantTLSConfig: true, returnPMsgID: "queue-id-123", returnPResp: "250 OK"}
	m.Transport = fake

	digest := sha256.Sum256([]byte("supersecret"))
	msg := email.Message{
		Kind:                 email.KindPulseInvite,
		ToEmail:              "renata@offsite.com",
		ToPersonID:           recipient,
		Subject:              "A short check-in from Madison",
		PlainBody:            "Open your pulse: https://app.example/pulse/SUPERSECRET\n",
		CorrelatedRecordID:   uuid.New(),
		CorrelatedRecordType: "pulse_invitations",
		TokenDigest:          digest[:],
		RedactedURL:          "https://app.example/pulse/[redacted]",
		SentBy:               sender,
	}

	id, err := m.Send(context.Background(), msg)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if id == uuid.Nil {
		t.Error("delivery id must be non-nil")
	}
	if !fake.sawHadTLSConfig {
		t.Error("transport did not receive a TLS config")
	}
	if fake.sawFrom != cfg.FromAddr {
		t.Errorf("MAIL FROM: got %q want %q", fake.sawFrom, cfg.FromAddr)
	}

	// Row must be 'sent', token_digest must equal sha256, no body
	// must be persisted. Use the migration pool for the read so
	// the assertion isn't gated by the email_deliveries_select
	// purpose-bound predicate.
	row := migPool.QueryRow(context.Background(),
		`SELECT status, token_digest, subject_snapshot, redacted_url, provider_message_id
		   FROM email_deliveries WHERE id=$1`, id)
	var status, subject, redacted string
	var gotDigest []byte
	var pmsgID *string
	if err := row.Scan(&status, &gotDigest, &subject, &redacted, &pmsgID); err != nil {
		t.Fatalf("scan row: %v", err)
	}
	if status != "sent" {
		t.Errorf("status: got %q want sent", status)
	}
	if !bytes.Equal(gotDigest, digest[:]) {
		t.Errorf("token_digest mismatch — must equal sha256(raw_token)")
	}
	if !strings.Contains(redacted, "[redacted]") {
		t.Errorf("redacted_url: got %q, want to include [redacted]", redacted)
	}
	if pmsgID == nil || *pmsgID != "queue-id-123" {
		t.Errorf("provider_message_id: got %v, want queue-id-123", pmsgID)
	}
	// No raw URL should appear in the row.
	if strings.Contains(redacted, "SUPERSECRET") {
		t.Error("redacted_url leaked the raw token")
	}

	cleanupDelivery(t, pool, id)
}

func TestSMTPMailer_FakeTransport_Failed(t *testing.T) {
	pool := requirePool(t)
	migPool := requireMigPool(t)
	recipient := seedPerson(t, migPool, "contractor", "M5.1C smtp-fail-rcp")
	sender := seedPerson(t, migPool, "lead", "M5.1C smtp-fail-snd")

	cfg := email.SMTPConfig{
		Host: "smtp.example.com", Port: 587, Username: "u", Password: "p",
		FromAddr: "no-reply@offsite.com", RequireTLS: true,
	}
	m, err := email.NewSMTPMailer(pool, cfg)
	if err != nil {
		t.Fatalf("NewSMTPMailer: %v", err)
	}
	m.Transport = &fakeSMTPTransport{t: t, wantTLSConfig: true, returnError: errors.New("relay refused")}

	digest := sha256.Sum256([]byte("tok"))
	msg := email.Message{
		Kind:                 email.KindAccountInvite,
		ToEmail:              "renata@offsite.com",
		ToPersonID:           recipient,
		Subject:              "Welcome",
		PlainBody:            "body",
		CorrelatedRecordID:   uuid.New(),
		CorrelatedRecordType: "account_invites",
		TokenDigest:          digest[:],
		RedactedURL:          "/invite/[redacted]",
		SentBy:               sender,
	}

	id, err := m.Send(context.Background(), msg)
	if err == nil {
		t.Fatal("Send: want error from transport, got nil")
	}
	if id == uuid.Nil {
		t.Fatal("delivery id should still be returned on failure (for retry)")
	}

	var status, providerResponse string
	row := migPool.QueryRow(context.Background(),
		`SELECT status, COALESCE(provider_response, '') FROM email_deliveries WHERE id=$1`, id)
	if err := row.Scan(&status, &providerResponse); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if status != "failed" {
		t.Errorf("status: got %q want failed", status)
	}
	if !strings.Contains(providerResponse, "relay refused") {
		t.Errorf("provider_response: got %q want to contain 'relay refused'", providerResponse)
	}

	cleanupDelivery(t, pool, id)
}

// ---------- ConsoleMailer ----------

func TestConsoleMailer_AllowsPreviewURL(t *testing.T) {
	t.Parallel()
	cm := &email.ConsoleMailer{}
	if !cm.AllowsPreviewURL() {
		t.Error("ConsoleMailer.AllowsPreviewURL: want true")
	}
	if cm.Name() != "console" {
		t.Errorf("Name: got %q want console", cm.Name())
	}
}

func TestConsoleMailer_SendWritesQueuedThenSent(t *testing.T) {
	pool := requirePool(t)
	migPool := requireMigPool(t)
	recipient := seedPerson(t, migPool, "contractor", "M5.1C console-rcp")
	sender := seedPerson(t, migPool, "lead", "M5.1C console-snd")

	var bodyOut bytes.Buffer
	var logOut bytes.Buffer
	cm := &email.ConsoleMailer{
		Pool:   pool,
		Writer: &bodyOut,
		Logger: slog.New(slog.NewTextHandler(&logOut, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}

	const rawToken = "ZjJhMzhmMDRkZTllNDFmZmEwYzg3MzNlMzFlNzg1NDE"
	digest := sha256.Sum256([]byte(rawToken))
	msg := email.Message{
		Kind:                 email.KindPulseInvite,
		ToEmail:              "aurora@offsite.com",
		ToPersonID:           recipient,
		Subject:              "A short check-in",
		PlainBody:            "Open your pulse: https://app.example/pulse/" + rawToken + "\n",
		CorrelatedRecordID:   uuid.New(),
		CorrelatedRecordType: "pulse_invitations",
		TokenDigest:          digest[:],
		RedactedURL:          "https://app.example/pulse/[redacted]",
		SentBy:               sender,
	}

	id, err := cm.Send(context.Background(), msg)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	// Row exists at status='sent' with the digest we sent. Read
	// via the migration pool to avoid the email_deliveries_select
	// purpose gate.
	var status, redacted string
	var gotDigest []byte
	row := migPool.QueryRow(context.Background(),
		`SELECT status, token_digest, redacted_url FROM email_deliveries WHERE id=$1`, id)
	if err := row.Scan(&status, &gotDigest, &redacted); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if status != "sent" {
		t.Errorf("status: got %q want sent", status)
	}
	if !bytes.Equal(gotDigest, digest[:]) {
		t.Error("token_digest mismatch — must equal sha256(raw_token)")
	}
	if !strings.Contains(redacted, "[redacted]") {
		t.Errorf("redacted_url: got %q want to contain [redacted]", redacted)
	}

	// stdout block contains rendered body; structured log line is
	// redacted (no raw token in log line).
	if !strings.Contains(bodyOut.String(), "BEGIN EMAIL") {
		t.Errorf("stdout block missing sentinels; got %q", bodyOut.String())
	}
	logLine := logOut.String()
	if strings.Contains(logLine, rawToken) {
		t.Errorf("structured log MUST NOT contain raw token; got %q", logLine)
	}
	if !strings.Contains(logLine, "[redacted]") {
		t.Errorf("structured log MUST mention [redacted]; got %q", logLine)
	}

	cleanupDelivery(t, pool, id)
}

func TestConsoleMailer_NoRawTokenInRow(t *testing.T) {
	pool := requirePool(t)
	migPool := requireMigPool(t)
	recipient := seedPerson(t, migPool, "contractor", "M5.1C noraw-rcp")
	sender := seedPerson(t, migPool, "lead", "M5.1C noraw-snd")

	var bodyOut bytes.Buffer
	cm := &email.ConsoleMailer{Pool: pool, Writer: &bodyOut, Logger: slog.Default()}

	const rawToken = "ZG9OT1RTVE9SRVRISVNUT0tFTg" // base64-ish marker
	digest := sha256.Sum256([]byte(rawToken))
	msg := email.Message{
		Kind:                 email.KindPulseInvite,
		ToEmail:              "x@offsite.com",
		ToPersonID:           recipient,
		Subject:              "X",
		PlainBody:            "body",
		CorrelatedRecordID:   uuid.New(),
		CorrelatedRecordType: "pulse_invitations",
		TokenDigest:          digest[:],
		RedactedURL:          "/pulse/[redacted]",
		SentBy:               sender,
	}
	id, err := cm.Send(context.Background(), msg)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	// Pull every column to confirm raw token is nowhere. Read via
	// the migration pool to avoid the SELECT purpose gate.
	var rowDump string
	row := migPool.QueryRow(context.Background(),
		`SELECT kind || '|' || to_email || '|' || record_type || '|' || subject_snapshot || '|' || redacted_url || '|' || COALESCE(provider_message_id, '') || '|' || COALESCE(provider_response, '') FROM email_deliveries WHERE id=$1`, id)
	if err := row.Scan(&rowDump); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if strings.Contains(rowDump, rawToken) {
		t.Errorf("email_deliveries row contains raw token: %s", rowDump)
	}

	cleanupDelivery(t, pool, id)
}

// ---------- helpers ----------

func requirePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	appURL := os.Getenv("APP_DATABASE_URL")
	if appURL == "" {
		t.Skip("APP_DATABASE_URL not set; skipping DB-bound email tests")
	}
	pool, err := pgxpool.New(context.Background(), appURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(func() { pool.Close() })
	return pool
}

// requireMigPool returns the migration-role pool used to seed
// fixtures + clean up. Skips the test when DATABASE_URL is unset.
func requireMigPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	migURL := os.Getenv("DATABASE_URL")
	if migURL == "" {
		t.Skip("DATABASE_URL not set; skipping DB-bound email tests")
	}
	pool, err := pgxpool.New(context.Background(), migURL)
	if err != nil {
		t.Fatalf("migration pgxpool.New: %v", err)
	}
	t.Cleanup(func() { pool.Close() })
	return pool
}

// seedPerson inserts a person row via the migration pool and returns
// its id. Cleanup is registered via t.Cleanup so each test reverts
// its own rows.
func seedPerson(t *testing.T, migPool *pgxpool.Pool, role, display string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	uniq := display + "-" + uuid.New().String()[:8]
	if err := migPool.QueryRow(context.Background(), `
		INSERT INTO people (role, display_name, identity_source, external_identity, auth_active)
		VALUES ($1, $2, 'magic_link', $3, true) RETURNING id`,
		role, display, uniq).Scan(&id); err != nil {
		t.Fatalf("seed person %q: %v", display, err)
	}
	t.Cleanup(func() {
		_, _ = migPool.Exec(context.Background(), `DELETE FROM email_deliveries WHERE to_person_id=$1 OR sent_by=$1`, id)
		_, _ = migPool.Exec(context.Background(), `DELETE FROM people WHERE id=$1`, id)
	})
	return id
}

func cleanupDelivery(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) {
	t.Helper()
	migURL := os.Getenv("DATABASE_URL")
	if migURL == "" {
		return
	}
	migPool, err := pgxpool.New(context.Background(), migURL)
	if err != nil {
		return
	}
	defer migPool.Close()
	_, _ = migPool.Exec(context.Background(), `DELETE FROM email_deliveries WHERE id=$1`, id)
}
