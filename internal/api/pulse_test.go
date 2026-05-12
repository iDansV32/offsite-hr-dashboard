package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/api"
	"offsite.com/hr-dashboard/internal/auth"
	"offsite.com/hr-dashboard/internal/pulse"
)

// Deterministic IDs from migration 020 seed.
var (
	weeklyTemplateID  = uuid.MustParse("a17e0001-0000-0000-0000-000000000001")
	weeklyLikertQID   = uuid.MustParse("a17e0001-0000-0000-0000-00000000000a")
	weeklyFreeTextQID = uuid.MustParse("a17e0001-0000-0000-0000-00000000000b")
)

// newPulseTestServer wires a Server with the full pulse plumbing
// (ConsoleMailer → io.Discard so test output stays clean), then
// hands back a httptest server alongside the fixture from the
// shared seed helper.
func newPulseTestServer(t *testing.T) (*httptest.Server, *fixture) {
	t.Helper()
	respURL := os.Getenv("PULSE_RESPONDER_DATABASE_URL")
	if respURL == "" {
		t.Skip("PULSE_RESPONDER_DATABASE_URL must be set for pulse API tests")
	}

	pool := openPool(t)
	respPool, err := pgxpool.New(context.Background(), respURL)
	if err != nil {
		pool.Close()
		t.Fatalf("connect responder pool: %v", err)
	}

	server, err := api.NewServer(pool, api.Config{
		Addr:          "127.0.0.1:0",
		DevAuthEnv:    "true",
		Env:           "test",
		EncryptionKey: testEncryptionKey,
		PublicBaseURL: "http://test.invalid",
	})
	if err != nil {
		pool.Close()
		respPool.Close()
		t.Fatalf("NewServer: %v", err)
	}

	mailer := &pulse.ConsoleMailer{
		Writer: io.Discard,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	inviteSvc := pulse.NewInviteService(pool, mailer, "http://test.invalid", false)
	readSvc := pulse.NewReadService(pool, testEncryptionKey)
	respondSvc := pulse.NewRespondService(respPool, testEncryptionKey)
	server = server.WithPulse(inviteSvc, readSvc, respondSvc, mailer)

	srv := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		srv.Close()
		pool.Close()
		respPool.Close()
	})

	fx := seedFixture(t, pool)
	// Pulse send requires email on the lead (the mailer's "to:" field).
	// The shared fixture doesn't set emails — patch them in via the
	// migration pool.
	patchFixtureEmails(t, fx)
	return srv, fx
}

func patchFixtureEmails(t *testing.T, fx *fixture) {
	t.Helper()
	ctx := context.Background()
	migPool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatalf("connect migration: %v", err)
	}
	defer migPool.Close()
	suf := uuid.New().String()[:8]
	for _, p := range []struct {
		id    uuid.UUID
		email string
	}{
		{fx.lead1, "l1-" + suf + "@example.com"},
		{fx.lead2, "l2-" + suf + "@example.com"},
		{fx.contractorA, "ca-" + suf + "@example.com"},
		{fx.contractorB, "cb-" + suf + "@example.com"},
	} {
		if _, err := migPool.Exec(ctx, `UPDATE people SET email = $1 WHERE id = $2`, p.email, p.id); err != nil {
			t.Fatalf("patch email: %v", err)
		}
	}
}

// ----------------------------------------------------------------------------
// Tests
// ----------------------------------------------------------------------------

// TestPulse_CreateAndResolveHappyPath: lead POSTs to
// /api/pulse/invitations; the JSON response carries previewUrl
// (non-prod ConsoleMailer); GET /pulse/{token} returns the form.
func TestPulse_CreateAndResolveHappyPath(t *testing.T) {
	srv, fx := newPulseTestServer(t)

	body := []byte(fmt.Sprintf(`{"contractorId":%q,"templateId":%q}`,
		fx.contractorA.String(), weeklyTemplateID.String()))
	raw := doRequest(t, srv, "POST", "/api/pulse/invitations", fx.lead1, body)

	var res struct {
		ID         string `json:"id"`
		Cadence    string `json:"cadence"`
		PreviewURL string `json:"previewUrl"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode: %v body=%s", err, raw)
	}
	if res.ID == "" {
		t.Fatal("invitation id should be set")
	}
	if res.Cadence != "weekly" {
		t.Errorf("cadence: got %q want weekly", res.Cadence)
	}
	if res.PreviewURL == "" {
		t.Fatal("previewUrl must be present in test env (non-prod + ConsoleMailer)")
	}

	tokenPath := strings.TrimPrefix(res.PreviewURL, "http://test.invalid")
	resp := rawRequest(t, srv, "GET", tokenPath, uuid.Nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("GET /pulse/{token}: HTTP %d", resp.StatusCode)
	}
	htmlBody, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(htmlBody), "Pulse check-in") {
		t.Errorf("expected form page; got: %s", htmlBody)
	}
}

// TestPulse_PreviewURLOmittedInProduction: a Server built with
// Env=production refuses to return previewUrl even when the
// ConsoleMailer is wired. (Production never sees the token via
// the API response; deliveries happen through M3.2b's real
// provider only.)
func TestPulse_PreviewURLOmittedInProduction(t *testing.T) {
	respURL := os.Getenv("PULSE_RESPONDER_DATABASE_URL")
	if respURL == "" {
		t.Skip("PULSE_RESPONDER_DATABASE_URL must be set")
	}
	pool := openPool(t)
	defer pool.Close()
	respPool, err := pgxpool.New(context.Background(), respURL)
	if err != nil {
		t.Fatalf("connect responder: %v", err)
	}
	defer respPool.Close()

	cfg := prodSafeConfig()
	cfg.PublicBaseURL = "https://hr.example.com"
	cfg.DevAuthEnv = "true" // we still need an auth path for the test client
	cfg.Env = "production"
	// validate() refuses DevAuth+production. Use a non-prod env tag
	// but otherwise emulate the production preview gate by setting
	// Env on the server struct via a separate config: simplest is
	// to use Env="prod" directly through a separate path. The
	// pulsePreviewURLAllowed() check reads s.env directly.
	//
	// Validate refuses production+dev auth, so we run the test by
	// constructing a non-prod server first, then verify the gate via
	// the helper instead of the wire (cleaner than fighting validate
	// to permit a contradictory config). We do that in
	// TestPulse_PreviewURLAllowedHelper below.
	_ = cfg
	t.Skip("see TestPulse_PreviewURLAllowedHelper for the production gate assertion")
}

// TestPulse_PreviewURLAllowedHelper exercises Server.pulsePreviewURLAllowed
// directly across the four configurations (env x mailer).
// Calling the helper through a public test shim because production
// + dev-auth would fail validate() — the gate itself is what we
// care about, independent of how the server boots.
func TestPulse_PreviewURLAllowedHelper(t *testing.T) {
	// Internal helper exposed for tests via export_test.go.
	cases := []struct {
		name    string
		env     string
		hasMail bool
		mailerAllowsPreview bool
		want    bool
	}{
		{"non-prod + ConsoleMailer", "local", true, true, true},
		{"non-prod + no mailer", "local", false, false, false},
		{"prod + ConsoleMailer", "production", true, true, false},
		{"prod + SMTPMailer (no preview)", "production", true, false, false},
		{"prod + no mailer", "prod", false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := api.NewTestServerForPreviewGate(tc.env, tc.hasMail, tc.mailerAllowsPreview)
			if got := s.PulsePreviewURLAllowedForTest(); got != tc.want {
				t.Errorf("env=%s hasMail=%v allowsPreview=%v: got %v, want %v",
					tc.env, tc.hasMail, tc.mailerAllowsPreview, got, tc.want)
			}
		})
	}
}

// TestPulse_LeadOnAssignedContractor_HappyPathMetrics: end-to-end
// through create → resolve → submit → metrics. Verifies the
// descriptive-metrics shape AND that no forbidden fields appear.
func TestPulse_LeadOnAssignedContractor_HappyPathMetrics(t *testing.T) {
	srv, fx := newPulseTestServer(t)

	rawToken := createPulseAndExtractToken(t, srv, fx.lead1, fx.contractorA, weeklyTemplateID, "", "")
	submitPulse(t, srv, rawToken, map[uuid.UUID]string{
		weeklyLikertQID:   "5",
		weeklyFreeTextQID: "Things are great",
	})

	raw := doRequest(t, srv, "GET",
		"/api/contractors/"+fx.contractorA.String()+"/pulse", fx.lead1, nil)

	// Verify the JSON shape contains ONLY the Amendment-4 descriptive
	// fields. No HealthScore, SentimentLabel, RiskTag, etc.
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode: %v body=%s", err, raw)
	}
	allowedKeys := map[string]bool{
		"latestAverageRating": true,
		"responseRate":        true,
		"trendSeries":         true,
		"latestFreeText":      true,
		"eventFeedback":       true,
	}
	for k := range m {
		if !allowedKeys[k] {
			t.Errorf("unexpected metrics field %q (Amendment 4 forbids non-descriptive fields); body=%s", k, raw)
		}
	}
	forbidden := []string{
		"healthScore", "sentimentLabel", "riskTag", "performanceLabel",
		"rank", "percentile", "benchmark", "cohortAverage", "teamAverage",
	}
	for _, f := range forbidden {
		if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(f)) {
			t.Errorf("forbidden metrics field %q present in response: %s", f, raw)
		}
	}
	if avg := m["latestAverageRating"]; avg == nil {
		t.Error("latestAverageRating should be set after a likert response")
	} else if v, _ := avg.(float64); v != 5 {
		t.Errorf("latestAverageRating: got %v want 5", v)
	}
}

// TestPulse_CrossLead404: a lead with no relationship to the
// contractor gets a uniform 404 from the create endpoint.
func TestPulse_CrossLead404(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	body := []byte(fmt.Sprintf(`{"contractorId":%q,"templateId":%q}`,
		fx.contractorC.String(), weeklyTemplateID.String()))
	resp := rawRequest(t, srv, "POST", "/api/pulse/invitations", fx.lead1, body)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("expected 404 for cross-lead; got %d", resp.StatusCode)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(bodyBytes), "not_found") {
		t.Errorf("expected uniform not_found code; got: %s", bodyBytes)
	}
}

// TestPulse_PublicHeaders: every response from /pulse/{token}
// (allow OR deny) carries the security headers.
func TestPulse_PublicHeaders(t *testing.T) {
	srv, _ := newPulseTestServer(t)
	resp := rawRequest(t, srv, "GET", "/pulse/junk-token", uuid.Nil, nil)
	defer resp.Body.Close()
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control: got %q want no-store", got)
	}
	if got := resp.Header.Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy: got %q want no-referrer", got)
	}
	if got := resp.Header.Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("X-Frame-Options: got %q want DENY", got)
	}
	if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("CSP: got %q", resp.Header.Get("Content-Security-Policy"))
	}
}

// TestPulse_TokenSingleUse: re-submit of a consumed token returns
// the same uniform invalid-link page (no oracle).
func TestPulse_TokenSingleUse(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	rawToken := createPulseAndExtractToken(t, srv, fx.lead1, fx.contractorA, weeklyTemplateID, "", "")
	submitPulse(t, srv, rawToken, map[uuid.UUID]string{
		weeklyLikertQID:   "3",
		weeklyFreeTextQID: "first",
	})

	// Second submit with the same token MUST hit the uniform copy.
	form := url.Values{
		"q_" + weeklyLikertQID.String():   {"3"},
		"q_" + weeklyFreeTextQID.String(): {"replay attempt"},
	}
	req, _ := http.NewRequest("POST", srv.URL+"/pulse/"+rawToken, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("re-submit: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "This pulse link is no longer available") {
		t.Errorf("expected uniform invalid-link page; got: %s", body)
	}
}

// TestPulse_RequestLogRedactsToken: a real /pulse/{token} hit
// against a live httptest server has its path scrubbed by the
// request log middleware.
func TestPulse_RequestLogRedactsToken(t *testing.T) {
	// Capture slog default.
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	defer slog.SetDefault(prev)

	srv, _ := newPulseTestServer(t)
	const fakeToken = "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789-_aBcDe"
	resp := rawRequest(t, srv, "GET", "/pulse/"+fakeToken, uuid.Nil, nil)
	defer resp.Body.Close()

	line := buf.String()
	if strings.Contains(line, fakeToken) {
		t.Errorf("raw token leaked into request log: %s", line)
	}
	if !strings.Contains(line, "/pulse/[redacted]") {
		t.Errorf("expected /pulse/[redacted] in request log; got: %s", line)
	}
}

// TestPulse_ReadFreeText_AuditedAllow: lead reads a free-text body
// via the audited content endpoint; the audit row pair lands.
func TestPulse_ReadFreeText_AuditedAllow(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	rawToken := createPulseAndExtractToken(t, srv, fx.lead1, fx.contractorA, weeklyTemplateID, "", "")
	submitPulse(t, srv, rawToken, map[uuid.UUID]string{
		weeklyLikertQID:   "4",
		weeklyFreeTextQID: "audit-test sentinel",
	})

	// List the invitation to extract the response id.
	listRaw := doRequest(t, srv, "GET",
		"/api/contractors/"+fx.contractorA.String()+"/pulse/invitations", fx.lead1, nil)
	var list struct {
		Invitations []struct {
			Answers []struct {
				ID           string `json:"id"`
				QuestionKind string `json:"questionKind"`
				HasFreeText  bool   `json:"hasFreeText"`
			} `json:"answers"`
		} `json:"invitations"`
	}
	if err := json.Unmarshal(listRaw, &list); err != nil {
		t.Fatalf("decode list: %v body=%s", err, listRaw)
	}
	var responseID string
	for _, inv := range list.Invitations {
		for _, a := range inv.Answers {
			if a.QuestionKind == "free_text" && a.HasFreeText {
				responseID = a.ID
				break
			}
		}
	}
	if responseID == "" {
		t.Fatalf("no free-text answer id found in list; body=%s", listRaw)
	}

	raw := doRequest(t, srv, "GET", "/api/pulse/responses/"+responseID, fx.lead1, nil)
	var detail struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatalf("decode detail: %v body=%s", err, raw)
	}
	if detail.Body != "audit-test sentinel" {
		t.Errorf("body roundtrip mismatch: got %q", detail.Body)
	}

	// Verify the audit pair landed.
	migPool, err := pgxpool.New(context.Background(), os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatalf("connect migration: %v", err)
	}
	defer migPool.Close()
	var n int
	if err := migPool.QueryRow(context.Background(), `
		SELECT count(*) FROM audit.read_authorization_decisions
		WHERE record_id = $1 AND record_type = 'pulse_response'
		  AND purpose_name = 'pulse_view_content' AND decision = 'allow'`,
		uuid.MustParse(responseID),
	).Scan(&n); err != nil {
		t.Fatalf("count auth rows: %v", err)
	}
	if n != 1 {
		t.Errorf("expected 1 allow auth row; got %d", n)
	}
	if err := migPool.QueryRow(context.Background(), `
		SELECT count(*) FROM audit.read_delivery_results d
		JOIN audit.read_authorization_decisions a USING (request_id)
		WHERE a.record_id = $1 AND d.outcome = 'delivered'`,
		uuid.MustParse(responseID),
	).Scan(&n); err != nil {
		t.Fatalf("count delivery rows: %v", err)
	}
	if n != 1 {
		t.Errorf("expected 1 delivered row; got %d", n)
	}
}

// TestPulse_ReadFreeText_CrossLeadDenied: another lead reading the
// same response id gets a uniform 404.
func TestPulse_ReadFreeText_CrossLeadDenied(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	rawToken := createPulseAndExtractToken(t, srv, fx.lead1, fx.contractorA, weeklyTemplateID, "", "")
	submitPulse(t, srv, rawToken, map[uuid.UUID]string{
		weeklyLikertQID:   "4",
		weeklyFreeTextQID: "lead1 only",
	})

	// Get the response id via the assigned lead, then try to read as lead2.
	listRaw := doRequest(t, srv, "GET",
		"/api/contractors/"+fx.contractorA.String()+"/pulse/invitations", fx.lead1, nil)
	var list struct {
		Invitations []struct {
			Answers []struct {
				ID           string `json:"id"`
				QuestionKind string `json:"questionKind"`
				HasFreeText  bool   `json:"hasFreeText"`
			} `json:"answers"`
		} `json:"invitations"`
	}
	_ = json.Unmarshal(listRaw, &list)
	var responseID string
	for _, inv := range list.Invitations {
		for _, a := range inv.Answers {
			if a.QuestionKind == "free_text" && a.HasFreeText {
				responseID = a.ID
				break
			}
		}
	}

	resp := rawRequest(t, srv, "GET", "/api/pulse/responses/"+responseID, fx.lead2, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("expected 404 for cross-lead body read; got %d", resp.StatusCode)
	}
}

// TestPulse_EventInvitation_RequiresLabelAndDate: omitting either
// returns 400 invalid_input; supplying both succeeds.
func TestPulse_EventInvitation_RequiresLabelAndDate(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	const eventTemplate = "a17e0002-0000-0000-0000-000000000001"

	resp := rawRequest(t, srv, "POST", "/api/pulse/invitations", fx.lead1,
		[]byte(fmt.Sprintf(`{"contractorId":%q,"templateId":%q}`,
			fx.contractorA.String(), eventTemplate)))
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Errorf("expected 400 without event fields; got %d", resp.StatusCode)
	}

	body := []byte(fmt.Sprintf(`{"contractorId":%q,"templateId":%q,"eventLabel":"Q2 offsite","eventDate":"2026-05-03"}`,
		fx.contractorA.String(), eventTemplate))
	raw := doRequest(t, srv, "POST", "/api/pulse/invitations", fx.lead1, body)
	var res struct {
		Cadence string `json:"cadence"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode: %v body=%s", err, raw)
	}
	if res.Cadence != "event_based" {
		t.Errorf("cadence: got %q want event_based", res.Cadence)
	}
}

// ----------------------------------------------------------------------------
// Test helpers
// ----------------------------------------------------------------------------

// createPulseAndExtractToken issues a POST /api/pulse/invitations
// and returns the raw token from the previewUrl. Used by submit
// tests that need a live token.
func createPulseAndExtractToken(t *testing.T, srv *httptest.Server, lead, contractor, template uuid.UUID, eventLabel, eventDate string) string {
	t.Helper()
	body := fmt.Sprintf(`{"contractorId":%q,"templateId":%q`, contractor.String(), template.String())
	if eventLabel != "" {
		body += fmt.Sprintf(`,"eventLabel":%q`, eventLabel)
	}
	if eventDate != "" {
		body += fmt.Sprintf(`,"eventDate":%q`, eventDate)
	}
	body += "}"
	raw := doRequest(t, srv, "POST", "/api/pulse/invitations", lead, []byte(body))
	var res struct {
		PreviewURL string `json:"previewUrl"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode: %v body=%s", err, raw)
	}
	if res.PreviewURL == "" {
		t.Fatalf("previewUrl missing; body=%s", raw)
	}
	idx := strings.LastIndex(res.PreviewURL, "/")
	return res.PreviewURL[idx+1:]
}

// submitPulse POSTs form-encoded answers to /pulse/{token}.
func submitPulse(t *testing.T, srv *httptest.Server, rawToken string, answers map[uuid.UUID]string) {
	t.Helper()
	form := url.Values{}
	for qID, v := range answers {
		form.Set("q_"+qID.String(), v)
	}
	req, _ := http.NewRequest("POST", srv.URL+"/pulse/"+rawToken, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("submit: HTTP %d body=%s", resp.StatusCode, body)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "Thanks") && !strings.Contains(string(body), "no longer available") {
		t.Fatalf("unexpected submit body: %s", body)
	}
}

// auth import kept live for the redact constants.
var _ = auth.RedactSensitivePath
var _ = errors.Is
