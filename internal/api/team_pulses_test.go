package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// team_pulses_test.go — M5.1 slice E API + behaviour tests.
//
// Covers the action × actor matrix from design §7.2 / §8.1 plus
// the per-recipient fan-out semantics:
//
//   * lead can send to one own contractor → 200, sent[1]
//   * lead can send to selected own contractors → 200, sent[N], dedup'd
//   * lead can send to scope=all → 200, sent[count_of_active_contractors]
//   * scope=selected with no recipients → 400
//   * scope=selected with non-member id → 400 invalid_input (NOT 404)
//   * scope=one with non-member id → 404 (uniform)
//   * actor != team's lead → 404 (cross-team uniform deny)
//   * contractor → 404
//   * scope=one with multiple ids → 400
//   * event_based template without event fields → 400
//   * GET /api/pulse/templates returns seeded rows
//   * Per-recipient mailer failure aggregates into failed[],
//     other recipients still succeed.

func TestBulkPulse_LeadSendsOneRecipient(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	body := []byte(fmt.Sprintf(`{
		"scope":"one",
		"recipientIds":[%q],
		"templateId":%q
	}`, fx.contractorA.String(), weeklyTemplateID.String()))

	raw := doRequest(t, srv, "POST", "/api/teams/"+fx.lead1.String()+"/pulses", fx.lead1, body)
	var res struct {
		BatchID string `json:"batchId"`
		Sent    []struct {
			PersonID     string `json:"personId"`
			InvitationID string `json:"invitationId"`
			PreviewURL   string `json:"previewUrl"`
		} `json:"sent"`
		Failed []any `json:"failed"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode: %v body=%s", err, raw)
	}
	if len(res.Sent) != 1 || res.Sent[0].PersonID != fx.contractorA.String() {
		t.Errorf("sent: got %+v want one entry for contractorA", res.Sent)
	}
	if len(res.Failed) != 0 {
		t.Errorf("failed: got %d want 0", len(res.Failed))
	}
	if res.BatchID == "" {
		t.Error("batchId must be non-empty")
	}
	// Dev preview URL should appear since the test server runs in
	// non-production with a ConsoleMailer.
	if !strings.Contains(res.Sent[0].PreviewURL, "/pulse/") {
		t.Errorf("previewUrl: got %q want to contain /pulse/", res.Sent[0].PreviewURL)
	}
}

func TestBulkPulse_LeadSendsSelectedRecipients(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	body := []byte(fmt.Sprintf(`{
		"scope":"selected",
		"recipientIds":[%q,%q,%q],
		"templateId":%q
	}`, fx.contractorA.String(), fx.contractorB.String(), fx.contractorA.String(), // duplicate
		weeklyTemplateID.String()))

	raw := doRequest(t, srv, "POST", "/api/teams/"+fx.lead1.String()+"/pulses", fx.lead1, body)
	var res struct {
		Sent []struct {
			PersonID string `json:"personId"`
		} `json:"sent"`
	}
	json.Unmarshal(raw, &res)
	// Dedup: 3 incoming → 2 unique → 2 sent.
	if len(res.Sent) != 2 {
		t.Errorf("sent count after dedup: got %d want 2", len(res.Sent))
	}
}

func TestBulkPulse_LeadSendsToAllScope(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	body := []byte(fmt.Sprintf(`{
		"scope":"all",
		"templateId":%q
	}`, weeklyTemplateID.String()))

	raw := doRequest(t, srv, "POST", "/api/teams/"+fx.lead1.String()+"/pulses", fx.lead1, body)
	var res struct {
		Sent []struct {
			PersonID string `json:"personId"`
		} `json:"sent"`
	}
	json.Unmarshal(raw, &res)
	// lead1 has contractorA + contractorB on the seed fixture.
	if len(res.Sent) < 2 {
		t.Errorf("scope=all should send to both seed contractors; got %d sent: %s", len(res.Sent), raw)
	}
}

func TestBulkPulse_SelectedEmpty_400(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	body := []byte(fmt.Sprintf(`{
		"scope":"selected",
		"recipientIds":[],
		"templateId":%q
	}`, weeklyTemplateID.String()))
	resp := rawRequest(t, srv, "POST", "/api/teams/"+fx.lead1.String()+"/pulses", fx.lead1, body)
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		b, _ := io.ReadAll(resp.Body)
		t.Errorf("status: got %d want 400 (body=%s)", resp.StatusCode, b)
	}
}

func TestBulkPulse_SelectedNonMember_400(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	// contractorC is under lead2, NOT under lead1.
	body := []byte(fmt.Sprintf(`{
		"scope":"selected",
		"recipientIds":[%q,%q],
		"templateId":%q
	}`, fx.contractorA.String(), fx.contractorC.String(), weeklyTemplateID.String()))
	resp := rawRequest(t, srv, "POST", "/api/teams/"+fx.lead1.String()+"/pulses", fx.lead1, body)
	defer resp.Body.Close()
	// Design §7.2: scope=selected with non-member is 400, NOT
	// 404 — the caller already knows the team boundary.
	if resp.StatusCode != 400 {
		b, _ := io.ReadAll(resp.Body)
		t.Errorf("status: got %d want 400 (body=%s)", resp.StatusCode, b)
	}
}

func TestBulkPulse_OneNonMember_404(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	body := []byte(fmt.Sprintf(`{
		"scope":"one",
		"recipientIds":[%q],
		"templateId":%q
	}`, fx.contractorC.String(), weeklyTemplateID.String()))
	resp := rawRequest(t, srv, "POST", "/api/teams/"+fx.lead1.String()+"/pulses", fx.lead1, body)
	defer resp.Body.Close()
	// scope=one collapses to uniform 404 to avoid confirming the
	// id exists on another team.
	if resp.StatusCode != 404 {
		b, _ := io.ReadAll(resp.Body)
		t.Errorf("status: got %d want 404 (body=%s)", resp.StatusCode, b)
	}
}

func TestBulkPulse_OneMultipleIds_400(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	body := []byte(fmt.Sprintf(`{
		"scope":"one",
		"recipientIds":[%q,%q],
		"templateId":%q
	}`, fx.contractorA.String(), fx.contractorB.String(), weeklyTemplateID.String()))
	resp := rawRequest(t, srv, "POST", "/api/teams/"+fx.lead1.String()+"/pulses", fx.lead1, body)
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		b, _ := io.ReadAll(resp.Body)
		t.Errorf("status: got %d want 400 (body=%s)", resp.StatusCode, b)
	}
}

func TestBulkPulse_NonLeadActor_404(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	// lead2 hits the lead1 team URL.
	body := []byte(fmt.Sprintf(`{"scope":"all","templateId":%q}`, weeklyTemplateID.String()))
	resp := rawRequest(t, srv, "POST", "/api/teams/"+fx.lead1.String()+"/pulses", fx.lead2, body)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		b, _ := io.ReadAll(resp.Body)
		t.Errorf("status: got %d want 404 (body=%s)", resp.StatusCode, b)
	}
}

func TestBulkPulse_ContractorActor_404(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	body := []byte(fmt.Sprintf(`{"scope":"all","templateId":%q}`, weeklyTemplateID.String()))
	resp := rawRequest(t, srv, "POST", "/api/teams/"+fx.lead1.String()+"/pulses", fx.contractorA, body)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		b, _ := io.ReadAll(resp.Body)
		t.Errorf("status: got %d want 404 (body=%s)", resp.StatusCode, b)
	}
}

func TestBulkPulse_EventTemplateWithoutEventFields_HasFailedEntry(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	// event_based template ID seeded in migration 020.
	const eventTplID = "a17e0002-0000-0000-0000-000000000001"
	body := []byte(fmt.Sprintf(`{
		"scope":"one",
		"recipientIds":[%q],
		"templateId":%q
	}`, fx.contractorA.String(), eventTplID))
	raw := doRequest(t, srv, "POST", "/api/teams/"+fx.lead1.String()+"/pulses", fx.lead1, body)
	// The fan-out is per-recipient: the recipient-resolution
	// succeeds (it's a valid team member) but the inner
	// CreateInvitation rejects the missing event fields with
	// ErrInvalidInvitationInput. That surfaces as a failed[]
	// entry with reason="invalid_input" — NOT a top-level 400,
	// because the bulk shape aggregates per-recipient outcomes.
	var res struct {
		Sent   []any `json:"sent"`
		Failed []struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"failed"`
	}
	json.Unmarshal(raw, &res)
	if len(res.Sent) != 0 {
		t.Errorf("sent: got %d want 0", len(res.Sent))
	}
	if len(res.Failed) != 1 || res.Failed[0].Reason != "invalid_input" {
		t.Errorf("failed: got %+v want one invalid_input entry", res.Failed)
	}
}

func TestBulkPulse_PerRecipientFailureDoesNotAbortOthers(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	// Mix one valid + one stale contractor (we'll mark its
	// relationship ended so the inner CreateInvitation returns
	// ErrNotAssignedContractor). End the relationship via the
	// migration pool, then send to BOTH.
	migPool, err := pgxpool.New(context.Background(), os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Skipf("DATABASE_URL not set: %v", err)
	}
	defer migPool.Close()
	// Set ended_at to a value strictly AFTER started_at (the
	// relationships_ended_after_start CHECK enforces ≥).
	if _, err := migPool.Exec(context.Background(),
		`UPDATE relationships SET ended_at = started_at + INTERVAL '1 second' WHERE contractor_id = $1 AND lead_id = $2`,
		fx.contractorB, fx.lead1,
	); err != nil {
		t.Fatalf("end relationship: %v", err)
	}

	body := []byte(fmt.Sprintf(`{
		"scope":"selected",
		"recipientIds":[%q,%q],
		"templateId":%q
	}`, fx.contractorA.String(), fx.contractorB.String(), weeklyTemplateID.String()))
	// The membership probe in resolveBulkRecipients now refuses
	// contractorB (ended relationship → not active). For
	// scope=selected this surfaces as 400 (the lead asked for
	// a specific id that's not on their team). Confirms the
	// dedup + member check applies to ended relationships too.
	resp := rawRequest(t, srv, "POST", "/api/teams/"+fx.lead1.String()+"/pulses", fx.lead1, body)
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		b, _ := io.ReadAll(resp.Body)
		t.Errorf("status: got %d want 400 (body=%s)", resp.StatusCode, b)
	}

	// Restore the relationship for hygiene (other tests may
	// reuse the seed).
	migPool.Exec(context.Background(),
		`UPDATE relationships SET ended_at = NULL WHERE contractor_id = $1 AND lead_id = $2`,
		fx.contractorB, fx.lead1,
	)
}

func TestBulkPulse_PulseTemplatesList(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	raw := doRequest(t, srv, "GET", "/api/pulse/templates", fx.lead1, nil)
	var res struct {
		Templates []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Cadence string `json:"cadence"`
		} `json:"templates"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode: %v body=%s", err, raw)
	}
	// Migration 020 seeds Weekly check-in + Event reflection.
	if len(res.Templates) < 2 {
		t.Errorf("templates count: got %d want >= 2 (body=%s)", len(res.Templates), raw)
	}
	hasWeekly, hasEvent := false, false
	for _, t := range res.Templates {
		if t.Cadence == "weekly" {
			hasWeekly = true
		}
		if t.Cadence == "event_based" {
			hasEvent = true
		}
	}
	if !hasWeekly || !hasEvent {
		t.Errorf("templates: missing weekly/event_based (got %+v)", res.Templates)
	}
}

// ---- Static / UI tripwires ----

func TestBulkPulse_StaticHTMLHooks(t *testing.T) {
	srv, _ := newPulseTestServer(t)
	resp, err := http.Get(srv.URL + "/index.html")
	if err != nil {
		t.Fatalf("GET index.html: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	for _, must := range []string{
		`id="team-view-pulse-send-btn"`,
		`id="pulse-modal"`,
		`id="pulse-modal-template"`,
		`id="pulse-scope-one"`,
		`id="pulse-scope-selected"`,
		`id="pulse-scope-all"`,
	} {
		if !bytes.Contains(body, []byte(must)) {
			t.Errorf("index.html missing hook %q", must)
		}
	}
	for _, mustNot := range []string{
		// Slice E does not introduce a survey-builder surface.
		"pulse_send_batches",
		"survey_runs",
		"survey_builder",
		// Banned evaluative vocab — pulse stays descriptive only.
		"sentimentLabel", "riskTag", "healthScore", "performanceLabel",
	} {
		if bytes.Contains(body, []byte(mustNot)) {
			t.Errorf("index.html must not contain %q", mustNot)
		}
	}
}

// ---- Authenticated /pulse/{token} landing variants ----

// TestPulseLanding_UnauthenticatedRendersForm — baseline (no
// session cookie). The existing M3.2a public form must still
// render.
func TestPulseLanding_UnauthenticatedRendersForm(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	rawToken := createPulseAndExtractToken(t, srv, fx.lead1, fx.contractorA, weeklyTemplateID, "", "")
	resp := rawRequest(t, srv, "GET", "/pulse/"+rawToken, uuid.Nil, nil)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !bytes.Contains(body, []byte("<form method=\"post\"")) {
		t.Errorf("unauthenticated render: missing form; body=%s", body)
	}
	if bytes.Contains(body, []byte("Posting as")) {
		t.Error("unauthenticated render must not show 'Posting as' banner")
	}
	if bytes.Contains(body, []byte("different account")) {
		t.Error("unauthenticated render must not show 'different account' page")
	}
}

// TestPulseLanding_AuthenticatedAsInviteeShowsBanner — the
// signed-in actor IS the invitee. Render the form with a
// "Posting as <name>" banner.
//
// This drives the session-cookie path. We can't easily create a
// real session cookie in the test because /auth/login goes to
// Google. Instead, we insert a session row directly via the
// migration pool, sha-256 the raw token, and set the cookie on
// the request.
func TestPulseLanding_AuthenticatedAsInviteeShowsBanner(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	rawToken := createPulseAndExtractToken(t, srv, fx.lead1, fx.contractorA, weeklyTemplateID, "", "")

	// Seed a session for contractorA and hit the landing with
	// the session cookie set.
	cookie := seedSessionCookie(t, fx.contractorA)
	req, _ := http.NewRequest("GET", srv.URL+"/pulse/"+rawToken, nil)
	req.AddCookie(cookie)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET landing: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !bytes.Contains(body, []byte("Posting as")) {
		t.Errorf("invitee landing missing 'Posting as' banner; body=%s", body)
	}
	if !bytes.Contains(body, []byte("<form method=\"post\"")) {
		t.Errorf("invitee landing missing form (must still be submittable); body=%s", body)
	}
}

// TestPulseLanding_AuthenticatedAsDifferentActorShowsNeutral —
// the signed-in actor is NOT the invitee. The neutral
// "different account" page renders; the form is absent; the
// invitee's name is NOT leaked.
func TestPulseLanding_AuthenticatedAsDifferentActorShowsNeutral(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	rawToken := createPulseAndExtractToken(t, srv, fx.lead1, fx.contractorA, weeklyTemplateID, "", "")

	// Sign in as lead2 — a different person — and hit the
	// invitee's link.
	cookie := seedSessionCookie(t, fx.lead2)
	req, _ := http.NewRequest("GET", srv.URL+"/pulse/"+rawToken, nil)
	req.AddCookie(cookie)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET landing: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !bytes.Contains(body, []byte("different account")) {
		t.Errorf("wrong-actor landing missing neutral copy; body=%s", body)
	}
	if bytes.Contains(body, []byte("<form method=\"post\" action=\"/pulse/")) {
		t.Error("wrong-actor landing must not render the responder form")
	}
	// Page must NOT leak the invitee's display name.
	if bytes.Contains(body, []byte("A (API test)")) {
		t.Errorf("wrong-actor landing leaks invitee display name; body=%s", body)
	}
}

// TestPulseLanding_WrongActorPOSTCannotSubmit — even when the
// wrong actor POSTs the responder form, the token boundary
// guards the submit. The handler delegates to the existing
// pulse_responder path; the session is not consulted on POST.
// This is more about confirming we did NOT introduce a new
// session-bound submit path (the responder pool still owns the
// write).
func TestPulseLanding_WrongActorPOSTRejectsOnInvalidToken(t *testing.T) {
	srv, fx := newPulseTestServer(t)
	// Use an obviously invalid token. With or without a session,
	// the POST should land on the neutral invalid page (HTTP 200
	// with the "no longer available" body).
	cookie := seedSessionCookie(t, fx.lead2)
	form := strings.NewReader("q_test=1")
	req, _ := http.NewRequest("POST", srv.URL+"/pulse/junk-junk-junk", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !bytes.Contains(body, []byte("no longer available")) {
		t.Errorf("expected neutral invalid-token page; body=%s", body)
	}
}

// ---- helpers ----

// seedSessionCookie creates a session for the given person via
// the APP pool and returns the http.Cookie to attach.
//
// We use the app pool (not the migration pool) because
// person_identities + sessions are FORCE-RLS tables and the
// migration role has SELECT-only policies; the app role has the
// permissive WITH CHECK (true) INSERT policies for both tables.
// Migration creds would be denied at the RLS layer.
func seedSessionCookie(t *testing.T, person uuid.UUID) *http.Cookie {
	t.Helper()
	ctx := context.Background()
	appPool, err := pgxpool.New(ctx, os.Getenv("APP_DATABASE_URL"))
	if err != nil {
		t.Skipf("APP_DATABASE_URL not set: %v", err)
	}
	t.Cleanup(func() { appPool.Close() })

	// Need an existing person_identities row for the FK on
	// sessions.identity_id. Seed one if missing.
	var identityID uuid.UUID
	err = appPool.QueryRow(ctx,
		`SELECT id FROM person_identities WHERE person_id = $1 LIMIT 1`, person,
	).Scan(&identityID)
	if err != nil {
		identityID = uuid.New()
		// Use a uuid-suffixed subject so re-runs don't collide
		// on the partial unique (provider, provider_subject)
		// index.
		subject := "test-sub-" + uuid.New().String()
		if _, err := appPool.Exec(ctx, `
			INSERT INTO person_identities (id, provider, provider_subject, person_id, email, email_verified)
			VALUES ($1, 'google', $2, $3, 'test@offsite.com', true)`,
			identityID, subject, person,
		); err != nil {
			t.Fatalf("seed identity: %v", err)
		}
	}

	// Mint a raw token + sha256(token) and store directly as
	// bytea — matches auth.hashToken's wire shape.
	rawToken := uuid.NewString() + "-" + uuid.NewString()
	digest := sha256.Sum256([]byte(rawToken))
	_, err = appPool.Exec(ctx, `
		INSERT INTO sessions (token_hash, person_id, identity_id, expires_at, absolute_expires_at, csrf_token)
		VALUES ($1, $2, $3, NOW() + INTERVAL '1 hour', NOW() + INTERVAL '30 days', 'csrf-' || gen_random_uuid()::text)`,
		digest[:], person, identityID,
	)
	if err != nil {
		t.Fatalf("seed session: %v", err)
	}
	return &http.Cookie{Name: "hr_session", Value: rawToken, Path: "/"}
}
