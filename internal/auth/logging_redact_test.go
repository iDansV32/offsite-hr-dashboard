package auth_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"offsite.com/hr-dashboard/internal/auth"
)

// TestRedactSensitivePath: the M3.2a pulse-token path gets its
// trailing segment scrubbed; unrelated paths pass through unchanged.
func TestRedactSensitivePath(t *testing.T) {
	const rawToken = "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789-_aBcDe"

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"pulse token redacted", "/pulse/" + rawToken, "/pulse/[redacted]"},
		{"pulse no segment unchanged", "/pulse", "/pulse"},
		{"pulse empty segment unchanged", "/pulse/", "/pulse/"},
		{"pulse with trailing suffix only redacts token", "/pulse/" + rawToken + "/preview", "/pulse/[redacted]/preview"},
		{"api meetings unrelated", "/api/contractors/abc/meetings", "/api/contractors/abc/meetings"},
		{"api meeting open unrelated (different surface, M2.6 audited)", "/api/meetings/abc/open", "/api/meetings/abc/open"},
		{"auth login unrelated", "/auth/login", "/auth/login"},
		{"prefix-collision pulse_other is NOT redacted", "/pulse_other/abc", "/pulse_other/abc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := auth.RedactSensitivePath(tc.in)
			if got != tc.want {
				t.Errorf("RedactSensitivePath(%q): got %q, want %q", tc.in, got, tc.want)
			}
			if strings.Contains(got, rawToken) {
				t.Errorf("raw token leaked through scrubber: %q", got)
			}
		})
	}
}

// TestRequestLogMiddleware_RedactsPulseToken: the request log line
// MUST NOT contain the raw token even when the request was a real
// /pulse/{token} hit.
func TestRequestLogMiddleware_RedactsPulseToken(t *testing.T) {
	const rawToken = "MNopQRstUVwxYZ0123456789-_aBcDeFgHIjKlMNOPQR"
	var logOut bytes.Buffer

	// Swap slog's default for this test.
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logOut, &slog.HandlerOptions{Level: slog.LevelInfo})))
	defer slog.SetDefault(prev)

	handler := auth.RequestLogMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// drain body so the recorder records the implicit 200
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))

	srv := httptest.NewServer(handler)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/pulse/" + rawToken)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()

	line := logOut.String()
	if strings.Contains(line, rawToken) {
		t.Errorf("request log line leaked raw pulse token; full line: %s", line)
	}
	if !strings.Contains(line, "/pulse/[redacted]") {
		t.Errorf("request log line should contain /pulse/[redacted]; got: %s", line)
	}
}
