package api_test

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// kudos_test.go — M4.1 slice D HTTP layer + static tripwires.
//
// Service + API tests:
//   * list empty thread
//   * create as lead succeeds
//   * create as contractor on own team succeeds
//   * body empty / over 1200 rejected (invalid_input)
//   * author_id cannot be spoofed (the server always uses
//     the actor; any body-supplied author is ignored)
//   * mention current teammate succeeds
//   * mention non-member rejected
//   * cross-team POST: uniform 404 (contractor + lead)
//   * author tombstones own post (any time)
//   * lead tombstones member post
//   * other contractor tombstone denied (403)
//   * tombstoned row still returned, body empty, redactedAt set
//   * no SQL DELETE: the row is still present after tombstone
//   * edited_at remains null after every v1 write
//   * GET/POST/DELETE audit row counts
//   * denied GET emits an auth deny row + no delivery row
//
// Static tripwires:
//   * kudos DOM hooks (composer, thread, post button) present
//   * kudos renderer functions present
//   * NO PATCH /api/teams/.../kudos route
//   * NO edit-body affordance in the kudos section
//   * NO "anonymous" copy
//   * NO Slack / webhook copy in the team section
//   * NO reactions UI (deferred)
//   * banned team vocabulary still absent

// kudosListGet is a small helper.
func kudosListGet(t *testing.T, srv *httptest.Server, actor, teamID uuid.UUID) (int, []byte) {
	t.Helper()
	resp := rawRequest(t, srv, "GET", "/api/teams/"+teamID.String()+"/kudos", actor, nil)
	defer resp.Body.Close()
	buf, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, buf
}

func kudosCreate(t *testing.T, srv *httptest.Server, actor, teamID uuid.UUID, body map[string]any) (int, []byte) {
	t.Helper()
	raw, _ := json.Marshal(body)
	resp := rawRequest(t, srv, "POST", "/api/teams/"+teamID.String()+"/kudos", actor, raw)
	defer resp.Body.Close()
	buf, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, buf
}

func kudosDelete(t *testing.T, srv *httptest.Server, actor, teamID, postID uuid.UUID) (int, []byte) {
	t.Helper()
	resp := rawRequest(t, srv, "DELETE", "/api/teams/"+teamID.String()+"/kudos/"+postID.String(), actor, nil)
	defer resp.Body.Close()
	buf, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, buf
}

type kudosThreadDecoded struct {
	Posts      []kudosPostDecoded `json:"posts"`
	HasMore    bool               `json:"hasMore"`
	NextCursor string             `json:"nextCursor"`
}

type kudosPostDecoded struct {
	ID                   string `json:"id"`
	AuthorID             string `json:"authorId"`
	AuthorDisplayName    string `json:"authorDisplayName"`
	Body                 string `json:"body,omitempty"`
	MentionedPersonID    string `json:"mentionedPersonId,omitempty"`
	MentionedDisplayName string `json:"mentionedDisplayName,omitempty"`
	CreatedAt            string `json:"createdAt"`
	EditedAt             string `json:"editedAt,omitempty"`
	RedactedAt           string `json:"redactedAt,omitempty"`
	RedactedReason       string `json:"redactedReason,omitempty"`
	CanTombstone         bool   `json:"canTombstone"`
}

func decodeKudosThread(t *testing.T, body []byte) kudosThreadDecoded {
	t.Helper()
	var k kudosThreadDecoded
	if err := json.Unmarshal(body, &k); err != nil {
		t.Fatalf("decode thread: %v body=%s", err, body)
	}
	return k
}

func decodeKudosPost(t *testing.T, body []byte) kudosPostDecoded {
	t.Helper()
	var p kudosPostDecoded
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatalf("decode post: %v body=%s", err, body)
	}
	return p
}

// TestKudos_EmptyThread: fresh team has an empty thread.
func TestKudos_EmptyThread(t *testing.T) {
	srv, fx := newTestServer(t)
	status, body := kudosListGet(t, srv, fx.lead1, fx.lead1)
	if status != 200 {
		t.Fatalf("status %d body=%s", status, body)
	}
	got := decodeKudosThread(t, body)
	if len(got.Posts) != 0 {
		t.Errorf("expected empty thread; got %d posts", len(got.Posts))
	}
	if got.HasMore {
		t.Errorf("hasMore=true on empty thread")
	}
}

// TestKudos_LeadCreates: lead posts to own team, GET returns it.
func TestKudos_LeadCreates(t *testing.T) {
	srv, fx := newTestServer(t)
	status, body := kudosCreate(t, srv, fx.lead1, fx.lead1, map[string]any{
		"body": "Great launch this week.",
	})
	if status != 201 {
		t.Fatalf("status %d body=%s", status, body)
	}
	created := decodeKudosPost(t, body)
	if created.AuthorID != fx.lead1.String() {
		t.Errorf("authorId: got %q, want %s", created.AuthorID, fx.lead1)
	}
	if created.Body != "Great launch this week." {
		t.Errorf("body: got %q", created.Body)
	}
	if !created.CanTombstone {
		t.Errorf("canTombstone: got false on own post; want true")
	}

	// GET back.
	statusList, bodyList := kudosListGet(t, srv, fx.lead1, fx.lead1)
	if statusList != 200 {
		t.Fatalf("GET status %d body=%s", statusList, bodyList)
	}
	got := decodeKudosThread(t, bodyList)
	if len(got.Posts) != 1 {
		t.Fatalf("thread length: got %d, want 1", len(got.Posts))
	}
	if got.Posts[0].Body != "Great launch this week." {
		t.Errorf("listed body: got %q", got.Posts[0].Body)
	}
}

// TestKudos_ContractorCreatesOnOwnTeam: contractor A posts to
// L1's team (their own team).
func TestKudos_ContractorCreatesOnOwnTeam(t *testing.T) {
	srv, fx := newTestServer(t)
	status, body := kudosCreate(t, srv, fx.contractorA, fx.lead1, map[string]any{
		"body": "Thanks for the runbook handoff!",
	})
	if status != 201 {
		t.Fatalf("status %d body=%s", status, body)
	}
	created := decodeKudosPost(t, body)
	if created.AuthorID != fx.contractorA.String() {
		t.Errorf("authorId: got %q, want %s", created.AuthorID, fx.contractorA)
	}
}

// TestKudos_BodyEmpty_Rejected: blank body → 400 invalid_input.
func TestKudos_BodyEmpty_Rejected(t *testing.T) {
	srv, fx := newTestServer(t)
	status, body := kudosCreate(t, srv, fx.lead1, fx.lead1, map[string]any{
		"body": "   ",
	})
	if status != 400 {
		t.Errorf("status %d body=%s; want 400", status, body)
	}
	if !strings.Contains(string(body), `"code":"invalid_input"`) {
		t.Errorf("invalid_input envelope: body=%s", body)
	}
}

// TestKudos_BodyTooLong_Rejected: > 1200 chars → 400.
func TestKudos_BodyTooLong_Rejected(t *testing.T) {
	srv, fx := newTestServer(t)
	huge := strings.Repeat("x", 1201)
	status, body := kudosCreate(t, srv, fx.lead1, fx.lead1, map[string]any{
		"body": huge,
	})
	if status != 400 {
		t.Errorf("status %d body=%s; want 400", status, body)
	}
}

// TestKudos_AuthorCannotBeSpoofed: a body-supplied author is
// rejected at decode time. Pre-PR-C the unknown fields
// (author_id / authorId) were silently dropped and the row was
// authored by the actor from context. Post-PR-C
// (DisallowUnknownFields) the request is rejected with HTTP 400
// before the binding layer is ever reached — the "client never
// supplies author_id" principle is structurally enforced rather
// than relying on Go's default-drop behavior.
func TestKudos_AuthorCannotBeSpoofed(t *testing.T) {
	srv, fx := newTestServer(t)
	// L1 tries to post claiming to be L2.
	status, body := kudosCreate(t, srv, fx.lead1, fx.lead1, map[string]any{
		"body":      "Hi from impostor L2",
		"author_id": fx.lead2.String(),
		"authorId":  fx.lead2.String(),
	})
	if status != 400 {
		t.Fatalf("expected 400 (DisallowUnknownFields rejects author_id / authorId), got status %d body=%s", status, body)
	}
}

// TestKudos_MentionTeammate_Succeeds: contractor mentions
// another contractor on the same team.
func TestKudos_MentionTeammate_Succeeds(t *testing.T) {
	srv, fx := newTestServer(t)
	status, body := kudosCreate(t, srv, fx.contractorA, fx.lead1, map[string]any{
		"body":              "Thanks @B for the assist!",
		"mentionedPersonId": fx.contractorB.String(),
	})
	if status != 201 {
		t.Fatalf("status %d body=%s", status, body)
	}
	created := decodeKudosPost(t, body)
	if created.MentionedPersonID != fx.contractorB.String() {
		t.Errorf("mentionedPersonId: got %q, want %s", created.MentionedPersonID, fx.contractorB)
	}
	if created.MentionedDisplayName == "" {
		t.Error("mentionedDisplayName: empty; want a join-loaded display name")
	}
}

// TestKudos_MentionNonMember_Rejected: contractor mentions
// a stranger — 400 invalid_input.
func TestKudos_MentionNonMember_Rejected(t *testing.T) {
	srv, fx := newTestServer(t)
	// fx.contractorC belongs to L2, not L1 — mentioning C
	// from L1's team is invalid.
	status, body := kudosCreate(t, srv, fx.contractorA, fx.lead1, map[string]any{
		"body":              "stuck mention",
		"mentionedPersonId": fx.contractorC.String(),
	})
	if status != 400 {
		t.Errorf("status %d body=%s; want 400 invalid_input", status, body)
	}
	if !strings.Contains(string(body), `"code":"invalid_input"`) {
		t.Errorf("invalid_input envelope: body=%s", body)
	}
}

// TestKudos_ContractorCrossTeamPost_404: contractor of L1
// posting to L2's team is uniform 404.
func TestKudos_ContractorCrossTeamPost_404(t *testing.T) {
	srv, fx := newTestServer(t)
	status, body := kudosCreate(t, srv, fx.contractorA, fx.lead2, map[string]any{
		"body": "trying to slip into another team",
	})
	if status != 404 {
		t.Errorf("status %d body=%s; want 404", status, body)
	}
	if !strings.Contains(string(body), `"code":"not_found"`) {
		t.Errorf("uniform envelope: body=%s", body)
	}
}

// TestKudos_LeadCrossTeamPost_404: L1 posting to L2's team is
// uniform 404.
func TestKudos_LeadCrossTeamPost_404(t *testing.T) {
	srv, fx := newTestServer(t)
	status, body := kudosCreate(t, srv, fx.lead1, fx.lead2, map[string]any{
		"body": "what's it like over here",
	})
	if status != 404 {
		t.Errorf("status %d body=%s; want 404", status, body)
	}
}

// TestKudos_AuthorTombstonesOwnPost: contractor A creates a
// kudos, then DELETEs it; the row stays with body=empty,
// redactedAt set, redactedReason=author_deleted.
func TestKudos_AuthorTombstonesOwnPost(t *testing.T) {
	srv, fx := newTestServer(t)
	// Create.
	_, body := kudosCreate(t, srv, fx.contractorA, fx.lead1, map[string]any{
		"body": "I'm regretting this already",
	})
	created := decodeKudosPost(t, body)

	// Delete by author.
	statusD, bodyD := kudosDelete(t, srv, fx.contractorA, fx.lead1, mustParseUUID(t, created.ID))
	if statusD != 200 {
		t.Fatalf("DELETE status %d body=%s", statusD, bodyD)
	}
	tombstoned := decodeKudosPost(t, bodyD)
	if tombstoned.Body != "" {
		t.Errorf("body after tombstone: got %q, want empty", tombstoned.Body)
	}
	if tombstoned.RedactedAt == "" {
		t.Error("redactedAt: empty after tombstone")
	}
	if tombstoned.RedactedReason != "author_deleted" {
		t.Errorf("redactedReason: got %q, want author_deleted", tombstoned.RedactedReason)
	}
	if tombstoned.CanTombstone {
		t.Error("canTombstone: true on already-tombstoned row")
	}

	// GET back — row is still present.
	_, listBody := kudosListGet(t, srv, fx.contractorA, fx.lead1)
	thread := decodeKudosThread(t, listBody)
	found := false
	for _, p := range thread.Posts {
		if p.ID == created.ID {
			found = true
			if p.Body != "" {
				t.Errorf("listed body after tombstone: got %q, want empty", p.Body)
			}
			if p.RedactedAt == "" {
				t.Error("listed redactedAt: empty after tombstone")
			}
		}
	}
	if !found {
		t.Errorf("tombstoned row missing from thread")
	}
}

// TestKudos_LeadTombstonesMemberPost: L1 tombstones a kudos
// posted by contractor A. RedactedReason defaults to
// lead_moderated.
func TestKudos_LeadTombstonesMemberPost(t *testing.T) {
	srv, fx := newTestServer(t)
	_, body := kudosCreate(t, srv, fx.contractorA, fx.lead1, map[string]any{
		"body": "spicy take",
	})
	created := decodeKudosPost(t, body)

	statusD, bodyD := kudosDelete(t, srv, fx.lead1, fx.lead1, mustParseUUID(t, created.ID))
	if statusD != 200 {
		t.Fatalf("DELETE by lead status %d body=%s", statusD, bodyD)
	}
	tombstoned := decodeKudosPost(t, bodyD)
	if tombstoned.RedactedReason != "lead_moderated" {
		t.Errorf("redactedReason: got %q, want lead_moderated", tombstoned.RedactedReason)
	}
}

// TestKudos_OtherContractorTombstone_403: contractor B
// trying to tombstone contractor A's post → 403 forbidden
// (same team, but not the author or lead).
func TestKudos_OtherContractorTombstone_403(t *testing.T) {
	srv, fx := newTestServer(t)
	_, body := kudosCreate(t, srv, fx.contractorA, fx.lead1, map[string]any{
		"body": "leave me alone",
	})
	created := decodeKudosPost(t, body)

	statusD, bodyD := kudosDelete(t, srv, fx.contractorB, fx.lead1, mustParseUUID(t, created.ID))
	if statusD != 403 {
		t.Errorf("DELETE by sibling contractor status %d body=%s; want 403", statusD, bodyD)
	}
	if !strings.Contains(string(bodyD), `"code":"forbidden"`) {
		t.Errorf("forbidden envelope: body=%s", bodyD)
	}
}

// TestKudos_CrossTeamTombstone_404: contractor C of L2 trying
// to tombstone a kudos in L1's team → uniform 404.
func TestKudos_CrossTeamTombstone_404(t *testing.T) {
	srv, fx := newTestServer(t)
	_, body := kudosCreate(t, srv, fx.contractorA, fx.lead1, map[string]any{
		"body": "team L1 thing",
	})
	created := decodeKudosPost(t, body)

	statusD, bodyD := kudosDelete(t, srv, fx.contractorC, fx.lead1, mustParseUUID(t, created.ID))
	if statusD != 404 {
		t.Errorf("DELETE by cross-team contractor status %d body=%s; want 404", statusD, bodyD)
	}
}

// TestKudos_NoSQLDelete: after a tombstone, the row is still
// present in team_kudos_posts. We check this via the migration
// pool because the app role's SELECT is gated by the
// team_view membership predicate; the migration pool sees
// every row regardless.
func TestKudos_NoSQLDelete(t *testing.T) {
	srv, fx := newTestServer(t)
	_, body := kudosCreate(t, srv, fx.contractorA, fx.lead1, map[string]any{
		"body": "row preservation test",
	})
	created := decodeKudosPost(t, body)
	if statusD, bodyD := kudosDelete(t, srv, fx.contractorA, fx.lead1, mustParseUUID(t, created.ID)); statusD != 200 {
		t.Fatalf("DELETE status %d body=%s", statusD, bodyD)
	}

	migPool := openMigrationPool(t)
	defer migPool.Close()
	var rowCount int
	if err := migPool.QueryRow(t.Context(),
		`SELECT COUNT(*) FROM team_kudos_posts WHERE id = $1`,
		mustParseUUID(t, created.ID),
	).Scan(&rowCount); err != nil {
		t.Fatalf("row count: %v", err)
	}
	if rowCount != 1 {
		t.Errorf("row count after tombstone: got %d, want 1 (no SQL DELETE)", rowCount)
	}
}

// TestKudos_EditedAtNeverSet: after every v1 write (create +
// tombstone), edited_at remains NULL.
func TestKudos_EditedAtNeverSet(t *testing.T) {
	srv, fx := newTestServer(t)
	_, body := kudosCreate(t, srv, fx.contractorA, fx.lead1, map[string]any{
		"body": "edited_at audit",
	})
	created := decodeKudosPost(t, body)
	if _, bodyD := kudosDelete(t, srv, fx.contractorA, fx.lead1, mustParseUUID(t, created.ID)); !strings.Contains(string(bodyD), `"redactedAt"`) {
		t.Fatalf("tombstone response missing redactedAt: %s", bodyD)
	}

	migPool := openMigrationPool(t)
	defer migPool.Close()
	var n int
	if err := migPool.QueryRow(t.Context(),
		`SELECT COUNT(*) FROM team_kudos_posts WHERE edited_at IS NOT NULL`,
	).Scan(&n); err != nil {
		t.Fatalf("count edited_at: %v", err)
	}
	if n != 0 {
		t.Errorf("rows with edited_at IS NOT NULL: got %d, want 0 (A2 binding)", n)
	}
}

// TestKudos_AuditRowCounts: GET emits one team_view auth +
// delivery pair; POST emits one team_kudos_write created row;
// DELETE emits one team_kudos_write redacted row.
func TestKudos_AuditRowCounts(t *testing.T) {
	srv, fx := newTestServer(t)
	// Baselines BEFORE any kudos action.
	beforeViewAuth := countAuditAuth(t, srv, "team", fx.lead1)
	beforeViewDeliv := countAuditDelivery(t, srv, "team", fx.lead1)

	// GET — one team_view pair.
	if status, body := kudosListGet(t, srv, fx.lead1, fx.lead1); status != 200 {
		t.Fatalf("GET status %d body=%s", status, body)
	}
	afterViewAuth := countAuditAuth(t, srv, "team", fx.lead1)
	afterViewDeliv := countAuditDelivery(t, srv, "team", fx.lead1)
	if afterViewAuth-beforeViewAuth != 1 {
		t.Errorf("GET auth rows delta: %d, want 1", afterViewAuth-beforeViewAuth)
	}
	if afterViewDeliv-beforeViewDeliv != 1 {
		t.Errorf("GET delivery rows delta: %d, want 1", afterViewDeliv-beforeViewDeliv)
	}

	// POST — one team_kudos_write created row.
	beforeWrite := countWriteAttempts(t, "team_kudos_post", "team_kudos_write", "created")
	_, body := kudosCreate(t, srv, fx.lead1, fx.lead1, map[string]any{
		"body": "audit test",
	})
	created := decodeKudosPost(t, body)
	afterWrite := countWriteAttempts(t, "team_kudos_post", "team_kudos_write", "created")
	if afterWrite-beforeWrite != 1 {
		t.Errorf("POST write_attempts (created) delta: %d, want 1", afterWrite-beforeWrite)
	}

	// DELETE — one team_kudos_write redacted row.
	beforeRedact := countWriteAttempts(t, "team_kudos_post", "team_kudos_write", "redacted")
	if statusD, bodyD := kudosDelete(t, srv, fx.lead1, fx.lead1, mustParseUUID(t, created.ID)); statusD != 200 {
		t.Fatalf("DELETE status %d body=%s", statusD, bodyD)
	}
	afterRedact := countWriteAttempts(t, "team_kudos_post", "team_kudos_write", "redacted")
	if afterRedact-beforeRedact != 1 {
		t.Errorf("DELETE write_attempts (redacted) delta: %d, want 1", afterRedact-beforeRedact)
	}
}

// TestKudos_DeniedGET_AuditDenyAuthOnly: cross-team GET emits
// the team_view auth row with deny_no_grant + NO delivery row.
func TestKudos_DeniedGET_AuditDenyAuthOnly(t *testing.T) {
	srv, fx := newTestServer(t)
	beforeAuth := countAuditAuth(t, srv, "team", fx.lead2)
	beforeDeliv := countAuditDelivery(t, srv, "team", fx.lead2)
	// L1 (cross-team) probes L2's kudos.
	if status, body := kudosListGet(t, srv, fx.lead1, fx.lead2); status != 404 {
		t.Fatalf("cross-team GET status %d body=%s; want 404", status, body)
	}
	afterAuth := countAuditAuth(t, srv, "team", fx.lead2)
	afterDeliv := countAuditDelivery(t, srv, "team", fx.lead2)
	if afterAuth-beforeAuth != 1 {
		t.Errorf("deny auth rows delta: %d, want 1", afterAuth-beforeAuth)
	}
	if afterDeliv-beforeDeliv != 0 {
		t.Errorf("deny delivery rows delta: %d, want 0", afterDeliv-beforeDeliv)
	}
}

// ---- helpers ----

func mustParseUUID(t *testing.T, s string) uuid.UUID {
	t.Helper()
	u, err := uuid.Parse(s)
	if err != nil {
		t.Fatalf("parse uuid %q: %v", s, err)
	}
	return u
}

// countWriteAttempts reads via the migration pool because
// audit.write_attempts SELECT is restricted to the audit role.
func countWriteAttempts(t *testing.T, recordType, purpose, outcome string) int {
	t.Helper()
	pool, ok := migPoolForTests(t)
	if !ok {
		return 0
	}
	defer pool.Close()
	var n int
	if err := pool.QueryRow(t.Context(),
		`SELECT COUNT(*) FROM audit.write_attempts
		   WHERE record_type::text = $1
		     AND purpose_name = $2
		     AND outcome::text = $3`,
		recordType, purpose, outcome,
	).Scan(&n); err != nil {
		t.Fatalf("count write_attempts: %v", err)
	}
	return n
}

// ---- static tripwires ----

// TestKudos_StaticTripwire_DOMHooks: kudos DOM elements are
// present in index.html.
func TestKudos_StaticTripwire_DOMHooks(t *testing.T) {
	html := readRepoFile(t, "internal/api/web/index.html")
	required := []string{
		`id="team-view-kudos"`,
		`id="team-view-kudos-composer"`,
		`id="team-view-kudos-body"`,
		`id="team-view-kudos-mention"`,
		`id="team-view-kudos-post-btn"`,
		`id="team-view-kudos-thread"`,
		`id="team-view-kudos-empty"`,
		`id="team-view-kudos-load-more"`,
	}
	for _, want := range required {
		if !strings.Contains(html, want) {
			t.Errorf("index.html missing kudos hook %q", want)
		}
	}
}

// TestKudos_StaticTripwire_RenderFunctions: kudos renderer
// symbols are present in app.js.
func TestKudos_StaticTripwire_RenderFunctions(t *testing.T) {
	js := readRepoFile(t, "internal/api/web/app.js")
	required := []string{
		`function loadAndRenderKudos(`,
		`function renderKudosThread(`,
		`function renderKudosPost(`,
		`function wireKudosComposer(`,
		`function populateKudosMentionOptions(`,
		`state.teamKudos`,
	}
	for _, want := range required {
		if !strings.Contains(js, want) {
			t.Errorf("app.js missing kudos symbol %q", want)
		}
	}
}

// TestKudos_StaticTripwire_NoPATCHRoute: A2 binding — slice D
// MUST NOT register a PATCH route or call PATCH from JS.
func TestKudos_StaticTripwire_NoPATCHRoute(t *testing.T) {
	// Server-side routes.
	serverGo := readRepoFile(t, "internal/api/server.go")
	if strings.Contains(serverGo, `"PATCH /api/teams/`) {
		t.Error("server.go contains PATCH route for /api/teams/ (A2 forbids edit-body in v1)")
	}
	teamGo := readRepoFile(t, "internal/api/team.go")
	if strings.Contains(teamGo, "handlePatchKudos") || strings.Contains(teamGo, "handleEditKudos") {
		t.Error("team.go contains a PATCH/edit kudos handler (A2)")
	}
	// Client-side.
	js := readRepoFile(t, "internal/api/web/app.js")
	if strings.Contains(js, "'PATCH', '/api/teams/") {
		t.Error("app.js calls PATCH on /api/teams/ (A2)")
	}
}

// TestKudos_StaticTripwire_NoEditAffordance: kudos section in
// HTML and JS does NOT carry edit copy / edit buttons.
func TestKudos_StaticTripwire_NoEditAffordance(t *testing.T) {
	html := readRepoFile(t, "internal/api/web/index.html")
	kudosSection := sliceBetween(t, html,
		`<!-- M4.1 slice D — Kudos thread`,
		`</section>`)
	if kudosSection == "" {
		t.Fatal("kudos section not found in index.html")
	}
	banned := []string{
		"Edit kudos", "Edit post", "edit body",
		`data-kudos-edit`,
		`id="team-view-kudos-edit"`,
	}
	for _, b := range banned {
		if strings.Contains(kudosSection, b) {
			t.Errorf("kudos section contains edit affordance %q (A2 binding)", b)
		}
	}
}

// TestKudos_StaticTripwire_NoAnonymous: §0 constraint 6.
// The composer + thread MUST NOT carry "anonymous" copy or
// any toggle.
func TestKudos_StaticTripwire_NoAnonymous(t *testing.T) {
	html := readRepoFile(t, "internal/api/web/index.html")
	js := readRepoFile(t, "internal/api/web/app.js")

	// Scope to the kudos section in HTML.
	kudosSection := sliceBetween(t, html,
		`<!-- M4.1 slice D — Kudos thread`,
		`</section>`)
	if kudosSection == "" {
		t.Fatal("kudos section not found in index.html")
	}
	if strings.Contains(strings.ToLower(kudosSection), "anonymous") {
		t.Error("kudos HTML section contains 'anonymous' (forbidden per §0 constraint 6)")
	}
	// Scope to the kudos JS section. Use a sentinel comment we
	// added at the head of the slice-D JS block.
	kudosJS := sliceBetween(t, js,
		`// ----- M4.1 slice D — Kudos -----`,
		`function renderTeamRosterCard(`)
	if kudosJS == "" {
		t.Fatal("kudos JS section not found in app.js")
	}
	if strings.Contains(strings.ToLower(kudosJS), "anonymous") {
		t.Error("kudos JS section contains 'anonymous' (forbidden per §0 constraint 6)")
	}
}

// TestKudos_StaticTripwire_NoSlack: §0 constraint 7. Team
// section MUST NOT mention Slack / webhook copy.
func TestKudos_StaticTripwire_NoSlack(t *testing.T) {
	html := readRepoFile(t, "internal/api/web/index.html")
	js := readRepoFile(t, "internal/api/web/app.js")
	teamSection := sliceBetween(t, html,
		`<!-- M4.1 slice C — Team / Pod page.`,
		`<!-- Redaction request modal -->`)
	if teamSection == "" {
		t.Fatal("team section not found in index.html")
	}
	for _, b := range []string{"slack", "webhook"} {
		if strings.Contains(strings.ToLower(teamSection), b) {
			t.Errorf("team HTML section contains %q (forbidden per §0 constraint 7)", b)
		}
	}
	teamJS := sliceBetween(t, js,
		"// ============================================================\n// M4.1 slice C — Team / Pod page",
		`document.addEventListener('DOMContentLoaded', init);`)
	if teamJS == "" {
		t.Fatal("team JS section not found in app.js")
	}
	for _, b := range []string{"slack", "webhook"} {
		if strings.Contains(strings.ToLower(teamJS), b) {
			t.Errorf("team JS section contains %q (forbidden per §0 constraint 7)", b)
		}
	}
}

// TestKudos_StaticTripwire_NoReactions: §6.7 — reactions are
// deferred. The kudos UI MUST NOT carry reaction buttons.
func TestKudos_StaticTripwire_NoReactions(t *testing.T) {
	html := readRepoFile(t, "internal/api/web/index.html")
	kudosSection := sliceBetween(t, html,
		`<!-- M4.1 slice D — Kudos thread`,
		`</section>`)
	if kudosSection == "" {
		t.Fatal("kudos section not found in index.html")
	}
	for _, b := range []string{"reaction", "heart-btn", `data-reaction`} {
		if strings.Contains(strings.ToLower(kudosSection), strings.ToLower(b)) {
			t.Errorf("kudos section contains reaction marker %q (deferred per §6.7)", b)
		}
	}
}
