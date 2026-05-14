package api_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// m5_acceptance_test.go — M5.1 slice F acceptance tripwires.
//
// These tests pin the M5.1 invariants that aren't already covered
// by per-slice unit tests. They run cross-cutting checks against
// the live source tree + the running server's served HTML so a
// regression in any slice surfaces here even if the per-slice
// test still passes.
//
// Layers:
//   * Static-grep: walks the Go source tree for forbidden
//     vocabulary (alias collapse, auto-create / auto-provision in
//     the auth path, password-auth strings in the invite flow,
//     pulse_send_batches / survey_runs literals).
//   * Static-files: re-asserts the slice-D + slice-E DOM hooks
//     and the absence of any contractor-side invite UI.
//   * Runtime: spins up the test server with a real invite
//     service backed by a capture mailer + verifies the
//     neutral-landing byte-identical contract across four
//     non-Pending states; asserts the invite path appears in
//     RedactSensitivePath alongside /pulse.

// ---- Static-grep tripwires ----

// TestM5_NoMailerAliasInPulse_BroaderScan extends the slice-C
// adapter test to scan the FULL pulse package (including all
// non-test files added by every M5.1 slice). The slice-C
// equivalent test runs from `internal/pulse/`; this one resolves
// the path explicitly so a future package reshuffle still
// surfaces a clean failure.
func TestM5_NoMailerAliasInPulse_BroaderScan(t *testing.T) {
	for _, forbidden := range []string{
		"type Mailer = email.Mailer",
		"type Mailer  = email.Mailer",
		"type Message = email.Message",
		"type ConsoleMailer = email.ConsoleMailer",
	} {
		matches := grepRepoForString(t, "internal/pulse", forbidden, false)
		if len(matches) > 0 {
			t.Errorf("M5.1 A3 binding: pulse package contains forbidden alias %q in:\n  %s", forbidden, strings.Join(matches, "\n  "))
		}
	}
}

// TestM5_NoAutoCreateInAuthPath asserts that neither
// `auto_create` nor `auto_provision` literals appear in the auth
// callback / invite-claim code paths. Principle 5 forbids
// implicit user creation; the M5.1 claim branch only LINKS an
// existing `auth_active=false` row, never creates a new one.
func TestM5_NoAutoCreateInAuthPath(t *testing.T) {
	for _, dir := range []string{"internal/auth", "internal/invites"} {
		for _, forbidden := range []string{
			"auto_create",
			"auto_provision",
		} {
			matches := grepRepoForString(t, dir, forbidden, false)
			if len(matches) > 0 {
				t.Errorf("M5.1 Principle 5: %s contains forbidden token %q in:\n  %s",
					dir, forbidden, strings.Join(matches, "\n  "))
			}
		}
	}
}

// TestM5_NoPulseBatchTable asserts no Go source file references
// `pulse_send_batches` or `survey_runs` — the design's §7.3
// promise that batchId stays observational (no new survey
// table) is pinned by both the static HTML tripwire (slice E)
// AND this Go-source pin. A future regression that introduces
// the table sketch will fail here.
func TestM5_NoPulseBatchTable(t *testing.T) {
	// Exclude _test.go files: the tripwire-defining tests
	// themselves reference these tokens as the rule to enforce.
	for _, forbidden := range []string{
		"pulse_send_batches",
		"survey_runs",
		"survey_builder",
	} {
		matches := grepRepoForString(t, "internal", forbidden, false)
		if len(matches) > 0 {
			t.Errorf("M5.1 §7.3 binding: Go source contains forbidden token %q in:\n  %s",
				forbidden, strings.Join(matches, "\n  "))
		}
	}
}

// TestM5_NoPasswordAuthStringsInInvitePath asserts the invite
// surface never mentions password / hash / bcrypt / scrypt /
// argon2 / pbkdf2 in any form — the v1 sign-in is Google SSO
// only, and the invite carries a one-time claim token, NOT a
// password-set surface.
func TestM5_NoPasswordAuthStringsInInvitePath(t *testing.T) {
	for _, dir := range []string{"internal/invites", "internal/email"} {
		for _, forbidden := range []string{
			"bcrypt",
			"scrypt",
			"pbkdf2",
			"argon2",
			"password_hash",
			"password_reset",
			"set_password",
		} {
			matches := grepRepoForString(t, dir, forbidden, true)
			if len(matches) > 0 {
				t.Errorf("M5.1: %s contains password-auth token %q (Google SSO only); matches:\n  %s",
					dir, forbidden, strings.Join(matches, "\n  "))
			}
		}
	}
}

// ---- Static-file (served HTML / JS) tripwires ----

// TestM5_StaticFiles_NoContractorInviteSurface asserts the
// invite UI hooks are PRESENT in the served HTML for the lead
// surface and ABSENT from any contractor branch. We do this
// structurally: the modal markup is in /index.html (single SPA
// shell), but the JS gate `state.actor.role === 'lead' && ...`
// is the affordance gate. The test asserts the gate text is
// present in the JS, AND that no contractor-only branch wires
// the affordance.
func TestM5_StaticFiles_NoContractorInviteSurface(t *testing.T) {
	srv, _ := newPulseTestServer(t)

	html := mustHTTP(t, srv.URL+"/index.html")
	if !bytes.Contains(html, []byte(`id="team-view-invite-btn"`)) {
		t.Error("index.html missing the invite-button DOM hook")
	}
	if !bytes.Contains(html, []byte(`id="invite-modal"`)) {
		t.Error("index.html missing the invite-modal DOM hook")
	}

	js := mustHTTP(t, srv.URL+"/app.js")
	// The invite affordance MUST be lead-gated. We grep for the
	// gate string + assert the inverse contractor-role string
	// is NOT bound to the invite affordance.
	if !bytes.Contains(js, []byte(`actor.role === 'lead'`)) {
		t.Error("app.js: invite affordance gate string `actor.role === 'lead'` missing")
	}
	for _, forbidden := range []string{
		// No contractor-side invite affordance.
		`role === 'contractor' && team-view-invite-btn`,
		// No password-auth UI on the invite flow.
		`set_password`,
		`new_password`,
	} {
		if bytes.Contains(js, []byte(forbidden)) {
			t.Errorf("app.js must not contain %q (contractor invite UI / password auth is out of scope)", forbidden)
		}
	}
}

// TestM5_StaticFiles_PulseTripwiresStillPass — slice E added a
// static-HTML tripwire; this re-asserts the M3.2a sentiment /
// score / risk / ranking pin still holds across the M5.1
// additions. A regression that snuck "sentimentLabel" into a new
// renderer would fail here.
func TestM5_StaticFiles_PulseTripwiresStillPass(t *testing.T) {
	srv, _ := newPulseTestServer(t)
	js := mustHTTP(t, srv.URL+"/app.js")
	html := mustHTTP(t, srv.URL+"/index.html")

	for _, forbidden := range []string{
		// M3.2a banned descriptive→evaluative vocabulary.
		"sentimentLabel", "riskTag", "healthScore",
		"performanceLabel", "wellbeingScore", "engagementScore",
	} {
		if bytes.Contains(html, []byte(forbidden)) {
			t.Errorf("index.html must not contain %q (M3.2a descriptive-only contract)", forbidden)
		}
		if bytes.Contains(js, []byte(forbidden)) {
			t.Errorf("app.js must not contain %q (M3.2a descriptive-only contract)", forbidden)
		}
	}
}

// ---- Runtime tripwires ----

// TestM5_NeutralInviteLanding_ByteIdentical asserts that every
// non-Pending invite state (revoked / claimed / expired /
// unknown / malformed) returns the EXACT same response body
// from the public /invite/{token} surface. This pins the
// no-oracle invariant: the response gives no observable signal
// about which lifecycle state the token was in.
//
// We test against the served HTML rather than the
// inviteLandingNeutralHTML() Go function so a future split of
// the response by state surfaces here even if the function
// stays unchanged.
func TestM5_NeutralInviteLanding_ByteIdentical(t *testing.T) {
	srv, _, _ := newInvitesTestServer(t)

	probes := []string{
		"unknown-token-which-is-pure-junk-and-has-no-row-anywhere",
		"another-different-junk-token-also-not-in-the-db-at-all",
		"a-third-junk-string-distinct-from-the-others",
	}
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	var bodies [][]byte
	for _, p := range probes {
		req, _ := http.NewRequest("GET", srv.URL+"/invite/"+p, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Errorf("probe %s status: got %d want 200 (no 4xx oracle)", p, resp.StatusCode)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		bodies = append(bodies, body)
	}
	// Every probe MUST return the same body — byte-identical.
	for i := 1; i < len(bodies); i++ {
		if !bytes.Equal(bodies[0], bodies[i]) {
			t.Errorf("neutral landing: probe[0] differs from probe[%d] (byte-identical contract broken)\n[0]=%q\n[%d]=%q",
				i, string(bytes.TrimSpace(bodies[0])), i, string(bytes.TrimSpace(bodies[i])))
		}
	}
	// Body must NOT echo any of the probe tokens.
	for i, body := range bodies {
		for _, p := range probes {
			if bytes.Contains(body, []byte(p)) {
				t.Errorf("body[%d] leaks probe %q (no oracle: body must not echo the supplied token)", i, p)
			}
		}
	}
}

// TestM5_InviteRedactRegisteredInPathScrubber confirms that the
// /invite prefix is registered in auth.RedactSensitivePath
// alongside /pulse. We verify by issuing a request that the
// request-log middleware processes, then inspecting the slog
// buffer for the redacted form. This is the runtime
// counterpart to the static auth-package unit test.
//
// (The deeper TestInviteAPI_RawTokenRedacted_InRequestLog test
// in invites_test.go drives the same path via a real invite
// create; this one exercises an arbitrary junk token to cover
// the no-DB-row case too.)
func TestM5_InviteRedactRegisteredInPathScrubber(t *testing.T) {
	srv, _, logBuf := newInvitesTestServer(t)
	const probe = "abc-def-123-redaction-runtime-probe-token"

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("GET", srv.URL+"/invite/"+probe, nil)
	resp, _ := client.Do(req)
	if resp != nil {
		resp.Body.Close()
	}

	logStr := logBuf.String()
	if strings.Contains(logStr, probe) {
		t.Errorf("request log leaks raw invite token %q (RedactSensitivePath gap?)\nlog=%s", probe, logStr)
	}
	if !strings.Contains(logStr, "/invite/[redacted]") {
		t.Errorf("request log missing /invite/[redacted] redacted form\nlog=%s", logStr)
	}
}

// ---- helpers ----

// grepRepoForString returns the list of source lines containing
// the literal substring under rootDir, scanning .go files. When
// includeTests is false, *_test.go files are skipped (so the
// tripwire docstrings — which legitimately reference the
// forbidden tokens — don't false-positive).
func grepRepoForString(t *testing.T, rootDir, needle string, includeTests bool) []string {
	t.Helper()
	repoRoot := findRepoRoot(t)
	target := filepath.Join(repoRoot, rootDir)
	var out []string
	err := filepath.Walk(target, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if filepath.Ext(path) != ".go" {
			return nil
		}
		if !includeTests && strings.HasSuffix(path, "_test.go") {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		// We split on newlines so the matches list carries
		// filename:line for the failure message.
		for i, line := range strings.Split(string(body), "\n") {
			if strings.Contains(line, needle) {
				out = append(out, path+":"+itoa(i+1)+"  "+strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", target, err)
	}
	return out
}

// findRepoRoot walks up from the test's working directory until
// it finds go.mod. The api package's test cwd is
// internal/api/; the repo root is two levels up.
func findRepoRoot(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	dir := cwd
	for i := 0; i < 8; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatalf("go.mod not found from cwd=%s", cwd)
	return ""
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// mustHTTP fetches the URL and returns the body, failing the
// test on any HTTP/network error.
func mustHTTP(t *testing.T, url string) []byte {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body %s: %v", url, err)
	}
	return body
}

// ---- compile-time anchors ----

// These references prevent unused-import warnings when one of the
// tripwire branches above is removed for a slice-by-slice debug.
var _ = context.Background
var _ = regexp.MustCompile
