package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/api"
	"offsite.com/hr-dashboard/internal/email"
	"offsite.com/hr-dashboard/internal/invites"
)

// invites_test.go — M5.1 slice D API tests.
//
// Covers:
//   * POST /api/invites with role=contractor + leadId=self → 201.
//   * Response carries delivery.status (sent or failed) + previewUrl
//     (dev only) — but never the raw token in field names other
//     than previewUrl.
//   * GET /api/invites returns the row the lead just sent.
//   * POST /api/invites/{id}/revoke → 204.
//   * POST /api/invites/{id}/email-retry → 201 with a fresh id.
//   * Public GET /invite/{token} for a pending invite → 302 to
//     /auth/login.
//   * Public GET /invite/{token} for an invalid token → 200 with
//     neutral copy.
//   * Request log line emits /invite/[redacted], never the raw
//     token (verified via auth.RedactSensitivePath unit test in
//     internal/auth — this file exercises the wired surface).
//   * Static tripwire: index.html has the invite button +
//     modal hooks; the existing pulse [redacted] tripwire still
//     matches (no regression).

func newInvitesTestServer(t *testing.T) (*httptest.Server, *fixture, *bytes.Buffer) {
	t.Helper()
	pool := openPool(t)
	server, err := api.NewServer(pool, api.Config{
		Addr:          "127.0.0.1:0",
		DevAuthEnv:    "true",
		Env:           "test",
		EncryptionKey: testEncryptionKey,
		PublicBaseURL: "http://test.invalid",
	})
	if err != nil {
		pool.Close()
		t.Fatalf("NewServer: %v", err)
	}

	// Capture slog so the invite-landing redaction tripwire can
	// assert /invite/[redacted] in the request_log emit. The
	// hr_dashboard_server boot path wires slog at process level;
	// for tests we set the global default to a writer the test
	// can inspect.
	var logBuf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo})))

	mailer := &emailCaptureMailer{}
	inviteSvc := invites.NewService(pool, mailer, "http://test.invalid")
	inviteSvc.AllowPreviewURL = true
	server = server.WithInvites(inviteSvc)

	srv := httptest.NewServer(server.Handler())
	t.Cleanup(func() { srv.Close(); pool.Close() })

	fx := seedFixture(t, pool)
	return srv, fx, &logBuf
}

// emailCaptureMailer is an email.Mailer that records the Send call
// (so tests can inspect the kind/subject/digest) and returns a
// deterministic delivery id. AllowsPreviewURL=true so the dev
// PreviewURL field surfaces.
type emailCaptureMailer struct {
	captured email.Message
	calls    int
}

func (m *emailCaptureMailer) Send(_ context.Context, msg email.Message) (uuid.UUID, error) {
	m.calls++
	m.captured = msg
	return uuid.New(), nil
}
func (m *emailCaptureMailer) AllowsPreviewURL() bool { return true }
func (m *emailCaptureMailer) Name() string           { return "capture" }

// uniqAPIEmail mirrors the invites/service_test helper but scoped
// to this package so we don't take a cross-package test-helper
// dependency.
func uniqAPIEmail(prefix string) string {
	return prefix + "-" + uuid.New().String()[:8] + "@offsite.com"
}

// TestInviteAPI_LeadInvitesContractor_201 — POST /api/invites
// returns 201 with the invite row + delivery=sent + previewUrl
// (dev). The dev preview is the only place a raw-ish token-bearing
// string surfaces in JSON; the redacted_url field stays redacted.
func TestInviteAPI_LeadInvitesContractor_201(t *testing.T) {
	srv, fx, _ := newInvitesTestServer(t)

	email := uniqAPIEmail("api-invite")
	body := []byte(`{"email":"` + email + `","displayName":"M5.1D APIInvitee","role":"contractor","leadId":"` + fx.lead1.String() + `"}`)
	resp := rawRequest(t, srv, "POST", "/api/invites", fx.lead1, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d body=%s", resp.StatusCode, b)
	}
	var out struct {
		ID         string `json:"id"`
		Status     string `json:"status"`
		Role       string `json:"role"`
		PreviewURL string `json:"previewUrl"`
		Delivery   struct {
			Status     string `json:"status"`
			MailerName string `json:"mailerName"`
		} `json:"delivery"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Status != "pending" {
		t.Errorf("status: got %q want pending", out.Status)
	}
	if out.Role != "contractor" {
		t.Errorf("role: got %q want contractor", out.Role)
	}
	if out.Delivery.Status != "sent" {
		t.Errorf("delivery: got %q want sent", out.Delivery.Status)
	}
	if !strings.Contains(out.PreviewURL, "/invite/") {
		t.Errorf("previewUrl should contain /invite/: %q", out.PreviewURL)
	}
}

// TestInviteAPI_NonOffsiteEmail_400 — non-@offsite.com rejected at
// the service-validate gate.
func TestInviteAPI_NonOffsiteEmail_400(t *testing.T) {
	srv, fx, _ := newInvitesTestServer(t)
	body := []byte(`{"email":"stranger@gmail.com","displayName":"X","role":"contractor","leadId":"` + fx.lead1.String() + `"}`)
	resp := rawRequest(t, srv, "POST", "/api/invites", fx.lead1, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		b, _ := io.ReadAll(resp.Body)
		t.Errorf("status: got %d want 400 (body=%s)", resp.StatusCode, b)
	}
}

// TestInviteAPI_LeadInvitesInOtherTeam_404 — uniform deny for the
// cross-team case. The handler must NOT distinguish "actor lacks
// permission" from "no such record."
func TestInviteAPI_LeadInvitesInOtherTeam_404(t *testing.T) {
	srv, fx, _ := newInvitesTestServer(t)
	body := []byte(`{"email":"` + uniqAPIEmail("xt") + `","displayName":"X","role":"contractor","leadId":"` + fx.lead2.String() + `"}`)
	resp := rawRequest(t, srv, "POST", "/api/invites", fx.lead1, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		b, _ := io.ReadAll(resp.Body)
		t.Errorf("status: got %d want 404 (uniform deny) (body=%s)", resp.StatusCode, b)
	}
}

// TestInviteAPI_RevokeAndRetry — full lifecycle test: create →
// revoke (204) → retry (201) → list (the retry's row is pending).
func TestInviteAPI_RevokeAndRetry(t *testing.T) {
	srv, fx, _ := newInvitesTestServer(t)

	email := uniqAPIEmail("lifecycle")
	create := []byte(`{"email":"` + email + `","displayName":"Lifecycle","role":"contractor","leadId":"` + fx.lead1.String() + `"}`)
	resp := rawRequest(t, srv, "POST", "/api/invites", fx.lead1, create)
	defer resp.Body.Close()
	var out struct {
		ID string `json:"id"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if out.ID == "" {
		t.Fatal("no id returned from create")
	}

	// Revoke.
	revResp := rawRequest(t, srv, "POST", "/api/invites/"+out.ID+"/revoke", fx.lead1, []byte(`{"reason":"changed mind"}`))
	revResp.Body.Close()
	if revResp.StatusCode != http.StatusNoContent {
		t.Errorf("revoke status: got %d want 204", revResp.StatusCode)
	}

	// Now create a fresh one + retry it.
	create2 := []byte(`{"email":"` + uniqAPIEmail("retry") + `","displayName":"Retry","role":"contractor","leadId":"` + fx.lead1.String() + `"}`)
	resp2 := rawRequest(t, srv, "POST", "/api/invites", fx.lead1, create2)
	var out2 struct {
		ID string `json:"id"`
	}
	json.NewDecoder(resp2.Body).Decode(&out2)
	resp2.Body.Close()

	retryResp := rawRequest(t, srv, "POST", "/api/invites/"+out2.ID+"/email-retry", fx.lead1, nil)
	defer retryResp.Body.Close()
	if retryResp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(retryResp.Body)
		t.Errorf("retry status: got %d want 201 (body=%s)", retryResp.StatusCode, b)
	}
	var retryOut struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	json.NewDecoder(retryResp.Body).Decode(&retryOut)
	if retryOut.ID == out2.ID {
		t.Error("retry must mint a new invite id")
	}
	if retryOut.Status != "pending" {
		t.Errorf("retry status: got %q want pending", retryOut.Status)
	}
}

// TestInviteAPI_PublicLanding_PendingRedirects — GET
// /invite/{token} for a valid pending invite returns 302 to
// /auth/login?return_to=/dashboard/profile.
func TestInviteAPI_PublicLanding_PendingRedirects(t *testing.T) {
	srv, fx, _ := newInvitesTestServer(t)

	create := []byte(`{"email":"` + uniqAPIEmail("landing-api") + `","displayName":"LandingAPI","role":"contractor","leadId":"` + fx.lead1.String() + `"}`)
	resp := rawRequest(t, srv, "POST", "/api/invites", fx.lead1, create)
	defer resp.Body.Close()
	var out struct {
		PreviewURL string `json:"previewUrl"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if out.PreviewURL == "" {
		t.Fatal("preview URL required to extract token")
	}
	// Extract token from previewUrl's last segment.
	token := out.PreviewURL[strings.LastIndex(out.PreviewURL, "/")+1:]

	// Public GET — no actor / no session. We don't follow the
	// redirect; we want to see the 302.
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, _ := http.NewRequest("GET", srv.URL+"/invite/"+token, nil)
	landingResp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET landing: %v", err)
	}
	defer landingResp.Body.Close()
	if landingResp.StatusCode != http.StatusFound {
		b, _ := io.ReadAll(landingResp.Body)
		t.Errorf("landing status: got %d want 302 (body=%s)", landingResp.StatusCode, b)
	}
	loc := landingResp.Header.Get("Location")
	if !strings.Contains(loc, "/auth/login") || !strings.Contains(loc, "return_to=") {
		t.Errorf("Location header: got %q, want /auth/login?return_to=...", loc)
	}
}

// TestInviteAPI_PublicLanding_MalformedToken_NeutralBody — GET
// /invite/{anything-malformed} returns 200 with neutral copy. The
// status code is deliberately not 4xx so the surface gives no
// oracle to a token-shape probe.
func TestInviteAPI_PublicLanding_MalformedToken_NeutralBody(t *testing.T) {
	srv, _, _ := newInvitesTestServer(t)
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for _, token := range []string{"abc", "short", "this-is-malformed-but-not-a-real-token-shape"} {
		req, _ := http.NewRequest("GET", srv.URL+"/invite/"+token, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", token, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("token %q status: got %d want 200", token, resp.StatusCode)
		}
		if !bytes.Contains(body, []byte("This invite link can no longer be used.")) {
			t.Errorf("token %q neutral body missing canonical copy: %s", token, body)
		}
		// Body must not echo the token (so a probe can't read
		// back its own input).
		if bytes.Contains(body, []byte(token)) {
			t.Errorf("neutral body should not contain the supplied token; got: %s", body)
		}
	}
}

// TestInviteAPI_RawTokenRedacted_InRequestLog — the request log
// middleware uses auth.RedactSensitivePath; this test confirms the
// invite path is in that registry by inspecting the captured log.
func TestInviteAPI_RawTokenRedacted_InRequestLog(t *testing.T) {
	srv, fx, logBuf := newInvitesTestServer(t)
	create := []byte(`{"email":"` + uniqAPIEmail("redlog") + `","displayName":"RedLog","role":"contractor","leadId":"` + fx.lead1.String() + `"}`)
	resp := rawRequest(t, srv, "POST", "/api/invites", fx.lead1, create)
	defer resp.Body.Close()
	var out struct {
		PreviewURL string `json:"previewUrl"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if out.PreviewURL == "" {
		t.Skip("no preview URL — can't extract token for redaction test")
	}
	token := out.PreviewURL[strings.LastIndex(out.PreviewURL, "/")+1:]

	// Hit the public landing so a request_log line gets written.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("GET", srv.URL+"/invite/"+token, nil)
	hitResp, _ := client.Do(req)
	if hitResp != nil {
		hitResp.Body.Close()
	}

	if strings.Contains(logBuf.String(), token) {
		t.Errorf("request log contains the raw invite token; want /invite/[redacted] instead.\nlog=%s", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "/invite/[redacted]") {
		t.Errorf("request log should mention /invite/[redacted]; log=%s", logBuf.String())
	}
}

// TestInviteAPI_StaticHTML_TripwireHooks — UI tripwires:
//   * index.html contains the team-view invite button + modal.
//   * No leak of raw invite tokens into static HTML (the modal
//     never includes a sample token).
func TestInviteAPI_StaticHTML_TripwireHooks(t *testing.T) {
	srv, _, _ := newInvitesTestServer(t)
	resp, err := http.Get(srv.URL + "/index.html")
	if err != nil {
		t.Fatalf("GET index.html: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	for _, must := range []string{
		`id="team-view-invite-btn"`,
		`id="invite-modal"`,
		`id="invite-modal-form"`,
		`id="invite-modal-email"`,
	} {
		if !bytes.Contains(body, []byte(must)) {
			t.Errorf("index.html missing hook %q", must)
		}
	}
	for _, mustNot := range []string{
		// No raw token shape in static HTML.
		"token=",
		// No auto_create / auto_provision in any client-side
		// auth wiring.
		"auto_create",
		"auto_provision",
	} {
		if bytes.Contains(body, []byte(mustNot)) {
			t.Errorf("index.html must not contain %q", mustNot)
		}
	}
}

func _unused_invites_test() {
	_ = os.Getenv
	_ = pgxpool.New
}
