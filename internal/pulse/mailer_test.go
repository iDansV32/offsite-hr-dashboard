package pulse

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestConsoleMailer_RendersEmailAndRedactsLog: the email body is
// written to the writer; the structured log line carries the redacted
// URL only, never the raw token.
func TestConsoleMailer_RendersEmailAndRedactsLog(t *testing.T) {
	var emailOut, logOut bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logOut, &slog.HandlerOptions{Level: slog.LevelInfo}))
	m := &ConsoleMailer{Writer: &emailOut, Logger: logger}

	const rawToken = "ZjJhMzhmMDRkZTllNDFmZmEwYzg3MzNlMzFlNzg1NDE" // 43-char URL-safe sample
	msg := Message{
		InvitationID:    uuid.New(),
		ContractorName:  "Aurora Sato",
		ContractorEmail: "aurora@example.com",
		LeadName:        "Lola Reyes",
		TemplateName:    "Weekly check-in",
		IntroCopy:       "Your lead sent you a short check-in.",
		ExpiresAt:       time.Date(2026, 5, 18, 17, 0, 0, 0, time.UTC),
		RawToken:        rawToken,
		ResponseURL:     "http://127.0.0.1:8090/pulse/" + rawToken,
	}
	if err := m.Send(context.Background(), msg); err != nil {
		t.Fatalf("Send: %v", err)
	}

	body := emailOut.String()
	if !strings.Contains(body, "BEGIN PULSE INVITATION EMAIL") {
		t.Errorf("email body missing BEGIN sentinel; got: %s", body)
	}
	if !strings.Contains(body, rawToken) {
		t.Errorf("email body should contain the raw token (it IS the dev delivery channel)")
	}
	if !strings.Contains(body, "Lola Reyes") {
		t.Errorf("email body should name the lead")
	}

	logLine := logOut.String()
	if strings.Contains(logLine, rawToken) {
		t.Errorf("structured log line MUST NOT contain raw token; got: %s", logLine)
	}
	if !strings.Contains(logLine, "response_url_redacted") {
		t.Errorf("structured log line should include the redacted URL key; got: %s", logLine)
	}
	if !strings.Contains(logLine, "[redacted]") {
		t.Errorf("structured log line should mention [redacted]; got: %s", logLine)
	}
}

// TestConsoleMailer_AllowsPreviewURL: the ConsoleMailer reports
// AllowsPreviewURL=true (it's the dev preview channel). The Server-
// level gate is responsible for the production check.
func TestConsoleMailer_AllowsPreviewURL(t *testing.T) {
	if got := NewConsoleMailer().AllowsPreviewURL(); !got {
		t.Errorf("ConsoleMailer.AllowsPreviewURL: got %v, want true", got)
	}
}

// TestRedactResponseURL: the last path segment is replaced with
// [redacted]; scheme + host + earlier-path are preserved.
func TestRedactResponseURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"http://x/pulse/abc", "http://x/pulse/[redacted]"},
		{"https://app.example.com/pulse/abc123", "https://app.example.com/pulse/[redacted]"},
		// Multi-segment path: only last segment redacted.
		{"http://x/api/pulse/abc", "http://x/api/pulse/[redacted]"},
	}
	for _, tc := range cases {
		if got := redactResponseURL(tc.in); got != tc.want {
			t.Errorf("redactResponseURL(%q): got %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestConsoleMailer_RequiresResponseURL: Send refuses to dispatch a
// message without a constructed URL.
func TestConsoleMailer_RequiresResponseURL(t *testing.T) {
	m := &ConsoleMailer{Writer: io.Discard, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := m.Send(context.Background(), Message{InvitationID: uuid.New()}); err == nil {
		t.Error("Send with empty ResponseURL should fail")
	}
}
