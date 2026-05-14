package auth_test

import (
	"testing"

	"offsite.com/hr-dashboard/internal/auth"
)

// TestRedactSensitivePath_InviteToken — M5.1 slice D tripwire.
//
// The /invite/{token} URL slug is bearer-grade. The path-redaction
// scrubber must collapse it to /invite/[redacted] before any
// structured log line is emitted. We pin the contract here so a
// regression in sensitivePathPrefixes (or an accidental
// re-introduction of a raw-path log path) trips the test.
func TestRedactSensitivePath_InviteToken(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{
			"/invite/ZjJhMzhmMDRkZTllNDFmZmEwYzg3MzNlMzFlNzg1NDE",
			"/invite/[redacted]",
		},
		{
			"/invite/abc",
			"/invite/[redacted]",
		},
		{
			// Prefix-only (no trailing segment): returned
			// unchanged so the scrubber never falsely "redacts"
			// a non-token path.
			"/invite",
			"/invite",
		},
		{
			// A future surface that lands deeper paths under
			// /invite/ — only the first segment after /invite/
			// is redacted; downstream segments stay verbatim.
			"/invite/abc/details",
			"/invite/[redacted]/details",
		},
		{
			// Non-invite paths are untouched.
			"/dashboard/profile",
			"/dashboard/profile",
		},
	}
	for _, tc := range cases {
		got := auth.RedactSensitivePath(tc.in)
		if got != tc.want {
			t.Errorf("RedactSensitivePath(%q): got %q, want %q", tc.in, got, tc.want)
		}
	}
}
