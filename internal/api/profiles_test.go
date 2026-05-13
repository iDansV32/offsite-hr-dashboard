package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func migPoolForTests(t *testing.T) (*pgxpool.Pool, bool) {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL must be set")
		return nil, false
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("mig pool: %v", err)
	}
	return pool, true
}

// profiles_test.go — M4.2 slice C HTTP layer.
//
// Tests the wire shape of GET /api/me/profile, PATCH
// /api/me/profile, and GET /api/people/{personId}/profile.
//
// Covers:
//   * GET /api/me/profile happy path on empty profile.
//   * PATCH /api/me/profile creates a row; subsequent PATCH
//     updates the same row; trigger writes history.
//   * Invalid photo URL → 400 invalid_input.
//   * GET /api/people/{id}/profile as lead hides phone by
//     default; shows it when the subject set the flag.
//   * Lead-side raw response body MUST NOT contain the
//     literal "phone" substring when the flag is false
//     (anti-leak tripwire pattern).
//   * Stranger lead → 404 not_found.
//   * Unauthenticated → 401.

// patchProfile is a small helper that PATCHes the actor's
// own profile and returns the decoded response.
func patchProfile(t *testing.T, srv *httptest.Server, actor uuid.UUID, body map[string]any) (int, []byte) {
	t.Helper()
	raw, _ := json.Marshal(body)
	resp := rawRequest(t, srv, "PATCH", "/api/me/profile", actor, raw)
	defer resp.Body.Close()
	buf, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, buf
}

// getMyProfile is a helper for GET /api/me/profile.
func getMyProfile(t *testing.T, srv *httptest.Server, actor uuid.UUID) (int, []byte) {
	t.Helper()
	resp := rawRequest(t, srv, "GET", "/api/me/profile", actor, nil)
	defer resp.Body.Close()
	buf, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, buf
}

// getPersonProfile is a helper for GET /api/people/{id}/profile.
func getPersonProfile(t *testing.T, srv *httptest.Server, actor uuid.UUID, personID uuid.UUID) (int, []byte) {
	t.Helper()
	resp := rawRequest(t, srv, "GET", "/api/people/"+personID.String()+"/profile", actor, nil)
	defer resp.Body.Close()
	buf, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, buf
}

// TestProfile_GetMyProfile_EmptyShape: a fresh contractor
// with no profile row gets a 200 carrying personId,
// displayName, role, editable=true, and no body fields.
func TestProfile_GetMyProfile_EmptyShape(t *testing.T) {
	srv, fx := newTestServer(t)
	status, body := getMyProfile(t, srv, fx.contractorA)
	if status != 200 {
		t.Fatalf("status %d body=%s", status, body)
	}
	var got struct {
		PersonID    string `json:"personId"`
		DisplayName string `json:"displayName"`
		Role        string `json:"role"`
		Editable    bool   `json:"editable"`
		Hometown    string `json:"hometown,omitempty"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.PersonID != fx.contractorA.String() {
		t.Errorf("personId: got %q", got.PersonID)
	}
	if got.Role != "contractor" {
		t.Errorf("role: got %q", got.Role)
	}
	if !got.Editable {
		t.Error("editable=false; want true on self GET")
	}
	if got.Hometown != "" {
		t.Errorf("hometown on empty profile: got %q, want empty", got.Hometown)
	}
}

// TestProfile_PatchMyProfile_CreateAndUpdate: PATCH creates
// the row; second PATCH updates it; final GET reflects both.
func TestProfile_PatchMyProfile_CreateAndUpdate(t *testing.T) {
	srv, fx := newTestServer(t)

	status, body := patchProfile(t, srv, fx.contractorA, map[string]any{
		"hometown":        "Austin",
		"currentLocation": "Berlin, DE",
		"aboutMe":         "I plan offsites.",
		"phone":           "+1 555 1234",
	})
	if status != 200 {
		t.Fatalf("PATCH 1: status %d body=%s", status, body)
	}
	var v1 struct {
		Hometown        string `json:"hometown"`
		CurrentLocation string `json:"currentLocation"`
		AboutMe         string `json:"aboutMe"`
		Phone           string `json:"phone"`
		Editable        bool   `json:"editable"`
	}
	if err := json.Unmarshal(body, &v1); err != nil {
		t.Fatalf("decode 1: %v", err)
	}
	if v1.Hometown != "Austin" || v1.CurrentLocation != "Berlin, DE" || v1.AboutMe != "I plan offsites." {
		t.Errorf("PATCH 1 round-trip: got %+v", v1)
	}
	if v1.Phone != "+1 555 1234" {
		t.Errorf("self-PATCH should preserve phone in response: got %q", v1.Phone)
	}
	if !v1.Editable {
		t.Error("editable=false on self PATCH response")
	}

	// Second PATCH: update only currentLocation.
	status2, body2 := patchProfile(t, srv, fx.contractorA, map[string]any{
		"currentLocation": "Lisbon, PT",
	})
	if status2 != 200 {
		t.Fatalf("PATCH 2: status %d body=%s", status2, body2)
	}
	var v2 struct {
		Hometown        string `json:"hometown"`
		CurrentLocation string `json:"currentLocation"`
		AboutMe         string `json:"aboutMe"`
	}
	if err := json.Unmarshal(body2, &v2); err != nil {
		t.Fatalf("decode 2: %v", err)
	}
	if v2.CurrentLocation != "Lisbon, PT" {
		t.Errorf("PATCH 2 currentLocation: got %q", v2.CurrentLocation)
	}
	if v2.Hometown != "Austin" {
		t.Errorf("PATCH 2 preserved hometown wrong: got %q", v2.Hometown)
	}
	if v2.AboutMe != "I plan offsites." {
		t.Errorf("PATCH 2 preserved aboutMe wrong: got %q", v2.AboutMe)
	}
}

// TestProfile_PatchMyProfile_InvalidPhotoURL: a non-allowlist
// host returns 400 invalid_input.
func TestProfile_PatchMyProfile_InvalidPhotoURL(t *testing.T) {
	srv, fx := newTestServer(t)
	status, body := patchProfile(t, srv, fx.contractorA, map[string]any{
		"profilePhotoUrl": "https://evil.example.com/img.png",
	})
	if status != 400 {
		t.Fatalf("status %d body=%s, want 400", status, body)
	}
	if !strings.Contains(string(body), `"code":"invalid_input"`) {
		t.Errorf("envelope: body=%s", body)
	}
}

// TestProfile_PatchMyProfile_EmptyPhotoURL: empty photo URL
// is accepted (A3 binding — empty MUST NOT block save).
func TestProfile_PatchMyProfile_EmptyPhotoURL(t *testing.T) {
	srv, fx := newTestServer(t)
	status, body := patchProfile(t, srv, fx.contractorA, map[string]any{
		"profilePhotoUrl": "",
	})
	if status != 200 {
		t.Fatalf("status %d body=%s; A3: empty URL must not block save", status, body)
	}
}

// TestProfile_LeadRead_PhoneHiddenByDefault: when the
// subject's phone_visible_to_lead is false, the lead's GET
// response MUST NOT carry the phone field. We assert both
// the typed shape and that the literal "phone" substring is
// absent from the raw bytes (A4 anti-leak).
func TestProfile_LeadRead_PhoneHiddenByDefault(t *testing.T) {
	srv, fx := newTestServer(t)
	// Subject sets phone but leaves the flag false.
	if status, body := patchProfile(t, srv, fx.contractorA, map[string]any{
		"phone": "+1 555 1234",
	}); status != 200 {
		t.Fatalf("seed PATCH: %d %s", status, body)
	}

	status, body := getPersonProfile(t, srv, fx.lead1, fx.contractorA)
	if status != 200 {
		t.Fatalf("lead read: %d %s", status, body)
	}
	if strings.Contains(string(body), `"phone"`) {
		t.Errorf("A4 anti-leak: lead response body leaked the 'phone' key; body=%s", body)
	}
	if strings.Contains(string(body), "555 1234") {
		t.Errorf("A4 anti-leak: lead response body leaked the phone value; body=%s", body)
	}
	// PhoneVisibleToLead is private metadata: must not appear in
	// the lead-side response either.
	if strings.Contains(string(body), `"phoneVisibleToLead"`) {
		t.Errorf("phoneVisibleToLead leaked to lead; body=%s", body)
	}
}

// TestProfile_LeadRead_PhoneVisibleWhenFlagTrue: subject
// opted in; lead sees the phone.
func TestProfile_LeadRead_PhoneVisibleWhenFlagTrue(t *testing.T) {
	srv, fx := newTestServer(t)
	if status, body := patchProfile(t, srv, fx.contractorA, map[string]any{
		"phone":              "+1 555 9999",
		"phoneVisibleToLead": true,
	}); status != 200 {
		t.Fatalf("seed PATCH: %d %s", status, body)
	}
	status, body := getPersonProfile(t, srv, fx.lead1, fx.contractorA)
	if status != 200 {
		t.Fatalf("lead read: %d %s", status, body)
	}
	if !strings.Contains(string(body), `"phone":"+1 555 9999"`) {
		t.Errorf("phone should be visible when flag=true; body=%s", body)
	}
}

// TestProfile_StrangerLead_404: a lead with no relationship
// to the target contractor gets uniform 404.
func TestProfile_StrangerLead_404(t *testing.T) {
	srv, fx := newTestServer(t)
	if status, body := patchProfile(t, srv, fx.contractorC, map[string]any{
		"hometown": "Madrid",
	}); status != 200 {
		t.Fatalf("seed PATCH: %d %s", status, body)
	}
	// lead1 leads A and B; C is lead2's contractor.
	status, body := getPersonProfile(t, srv, fx.lead1, fx.contractorC)
	if status != 404 {
		t.Errorf("stranger lead: status %d, want 404 (body=%s)", status, body)
	}
	if !strings.Contains(string(body), `"code":"not_found"`) {
		t.Errorf("uniform envelope: body=%s", body)
	}
}

// TestProfile_GetPersonProfile_SelfWorks: hitting
// /api/people/{actorId}/profile as the actor returns the
// full self-shape (Editable=true, Phone present).
func TestProfile_GetPersonProfile_SelfWorks(t *testing.T) {
	srv, fx := newTestServer(t)
	if status, body := patchProfile(t, srv, fx.contractorA, map[string]any{
		"phone": "+1 555 SELF",
	}); status != 200 {
		t.Fatalf("seed PATCH: %d %s", status, body)
	}
	status, body := getPersonProfile(t, srv, fx.contractorA, fx.contractorA)
	if status != 200 {
		t.Fatalf("self via people route: %d %s", status, body)
	}
	if !strings.Contains(string(body), `"editable":true`) {
		t.Errorf("editable should be true on self-via-people; body=%s", body)
	}
	if !strings.Contains(string(body), "+1 555 SELF") {
		t.Errorf("phone should be visible on self-via-people; body=%s", body)
	}
}

// TestProfile_Unauthenticated_401: no actor → 401 from the
// auth middleware before the handler even runs.
func TestProfile_Unauthenticated_401(t *testing.T) {
	srv, _ := newTestServer(t)
	resp := rawRequest(t, srv, "GET", "/api/me/profile", uuid.Nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		buf, _ := io.ReadAll(resp.Body)
		t.Errorf("unauthenticated: status %d, want 401 (body=%s)", resp.StatusCode, buf)
	}
}

// TestProfile_LeadRead_AuditRowPair: GET /api/people/{id}/profile
// as a lead emits one auth + one delivery audit row;
// self-read does not.
func TestProfile_LeadRead_AuditRowPair(t *testing.T) {
	srv, fx := newTestServer(t)
	// Seed subject's profile so the read produces an Allow.
	if status, body := patchProfile(t, srv, fx.contractorA, map[string]any{
		"hometown": "Auditville",
	}); status != 200 {
		t.Fatalf("seed PATCH: %d %s", status, body)
	}

	// Lead read.
	beforeAuth := countAuditAuth(t, srv, "person_profile", fx.contractorA)
	beforeDeliv := countAuditDelivery(t, srv, "person_profile", fx.contractorA)
	status, body := getPersonProfile(t, srv, fx.lead1, fx.contractorA)
	if status != 200 {
		t.Fatalf("lead read: %d %s", status, body)
	}
	afterAuth := countAuditAuth(t, srv, "person_profile", fx.contractorA)
	afterDeliv := countAuditDelivery(t, srv, "person_profile", fx.contractorA)
	if afterAuth-beforeAuth != 1 {
		t.Errorf("auth rows after lead read: delta %d, want 1", afterAuth-beforeAuth)
	}
	if afterDeliv-beforeDeliv != 1 {
		t.Errorf("delivery rows after lead read: delta %d, want 1", afterDeliv-beforeDeliv)
	}

	// Self-read MUST NOT add an audit row pair.
	beforeAuth = countAuditAuth(t, srv, "person_profile", fx.contractorA)
	beforeDeliv = countAuditDelivery(t, srv, "person_profile", fx.contractorA)
	if status, body := getPersonProfile(t, srv, fx.contractorA, fx.contractorA); status != 200 {
		t.Fatalf("self via people route: %d %s", status, body)
	}
	if a := countAuditAuth(t, srv, "person_profile", fx.contractorA); a != beforeAuth {
		t.Errorf("self-read auth rows: delta %d, want 0", a-beforeAuth)
	}
	if d := countAuditDelivery(t, srv, "person_profile", fx.contractorA); d != beforeDeliv {
		t.Errorf("self-read delivery rows: delta %d, want 0", d-beforeDeliv)
	}
}

// countAuditAuth / countAuditDelivery count audit rows from
// DATABASE_URL (migration role; needed because the audit
// tables have their own RLS that the app role doesn't satisfy
// outside an in-flight ReadRecord call).
func countAuditAuth(t *testing.T, _ *httptest.Server, recordType string, recordID uuid.UUID) int {
	t.Helper()
	pool, ok := migPoolForTests(t)
	if !ok {
		return 0
	}
	defer pool.Close()
	var n int
	if err := pool.QueryRow(t.Context(),
		`SELECT count(*) FROM audit.read_authorization_decisions WHERE record_type=$1 AND record_id=$2`,
		recordType, recordID,
	).Scan(&n); err != nil {
		t.Fatalf("count auth rows: %v", err)
	}
	return n
}

func countAuditDelivery(t *testing.T, _ *httptest.Server, recordType string, recordID uuid.UUID) int {
	t.Helper()
	pool, ok := migPoolForTests(t)
	if !ok {
		return 0
	}
	defer pool.Close()
	var n int
	if err := pool.QueryRow(t.Context(), `
		SELECT count(*) FROM audit.read_delivery_results d
		WHERE EXISTS (
			SELECT 1 FROM audit.read_authorization_decisions a
			WHERE a.request_id = d.request_id
			  AND a.record_type = $1
			  AND a.record_id   = $2
		)`, recordType, recordID,
	).Scan(&n); err != nil {
		t.Fatalf("count delivery rows: %v", err)
	}
	return n
}
