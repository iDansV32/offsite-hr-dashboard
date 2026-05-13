package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// team_test.go — M4.1 slice C HTTP layer + static tripwires.
//
// Service + API tests:
//   * lead reads own team with lead pinned + active contractors
//   * contractor reads own team via active relationship
//   * contractor with no active lead → 200 noActiveTeam shape
//   * explicit GET /api/teams/{teamId} matches own team
//   * explicit other-lead team → uniform 404
//   * explicit random UUID → uniform 404
//   * past contractor denied on explicit former team
//   * raw response body contains no `"phone"` substring
//   * team_name fallback + custom team_name both work
//   * audit row pair on allowed team reads
//   * deny audit row without delivery on forbidden explicit read
//
// Static tripwires:
//   * Team DOM hooks + render function names present in index.html / app.js
//   * /dashboard/team route present in app.js
//   * Forbidden terms absent from team-related code paths (ranking,
//     leaderboard, sentiment, risk, score, performance-score,
//     low-performer, top-performer, Fireflies/transcript/coaching
//     terms inside the team-view section)
//   * No kudos POST/DELETE handler markers in slice C
//   * No per-member pulse filter UI markers in slice C

// teamGet is a small helper for GET /api/team.
func teamGet(t *testing.T, srv *httptest.Server, actor uuid.UUID) (int, []byte) {
	t.Helper()
	resp := rawRequest(t, srv, "GET", "/api/team", actor, nil)
	defer resp.Body.Close()
	buf, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, buf
}

// teamGetExplicit is a helper for GET /api/teams/{teamId}.
func teamGetExplicit(t *testing.T, srv *httptest.Server, actor, teamID uuid.UUID) (int, []byte) {
	t.Helper()
	resp := rawRequest(t, srv, "GET", "/api/teams/"+teamID.String(), actor, nil)
	defer resp.Body.Close()
	buf, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, buf
}

// teamDecoded is a small typed shape for asserting on the
// roster response. Match only the keys the test cares about;
// extra keys round-trip via the JSON decoder without error.
type teamDecoded struct {
	TeamID       string `json:"teamId"`
	TeamName     string `json:"teamName"`
	NoActiveTeam bool   `json:"noActiveTeam"`
	Lead         *struct {
		PersonID    string `json:"personId"`
		DisplayName string `json:"displayName"`
	} `json:"lead"`
	Members []struct {
		PersonID        string `json:"personId"`
		DisplayName     string `json:"displayName"`
		PositionTitle   string `json:"positionTitle,omitempty"`
		CurrentLocation string `json:"currentLocation,omitempty"`
		Hometown        string `json:"hometown,omitempty"`
		HireDate        string `json:"hireDate,omitempty"`
		TenureDays      *int   `json:"tenureDays,omitempty"`
		ProfilePhotoURL string `json:"profilePhotoUrl,omitempty"`
		IsLead          bool   `json:"isLead"`
		BioHref         string `json:"bioHref"`
	} `json:"members"`
	MemberCount int `json:"memberCount"`
	Pulse       struct {
		Status string `json:"status"`
	} `json:"pulse"`
	Kudos struct {
		Status string `json:"status"`
		Posts  []any  `json:"posts"`
	} `json:"kudos"`
}

func decodeTeam(t *testing.T, body []byte) teamDecoded {
	t.Helper()
	var got teamDecoded
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode team: %v body=%s", err, body)
	}
	return got
}

// TestTeam_LeadReadsOwnTeam_HappyPath: L1 GET /api/team
// returns L1 as lead + L1's active contractors (A and B),
// alphabetised below the lead.
func TestTeam_LeadReadsOwnTeam_HappyPath(t *testing.T) {
	srv, fx := newTestServer(t)
	status, body := teamGet(t, srv, fx.lead1)
	if status != 200 {
		t.Fatalf("status %d body=%s", status, body)
	}
	got := decodeTeam(t, body)
	if got.TeamID != fx.lead1.String() {
		t.Errorf("teamId: got %q, want %s", got.TeamID, fx.lead1)
	}
	if got.NoActiveTeam {
		t.Error("noActiveTeam=true on lead's own populated team")
	}
	if got.Lead == nil || got.Lead.PersonID != fx.lead1.String() {
		t.Errorf("lead.personId: got %+v, want %s", got.Lead, fx.lead1)
	}
	// Expect 3 members: lead + A + B.
	if len(got.Members) != 3 {
		t.Fatalf("members: got %d, want 3 (lead+A+B); body=%s", len(got.Members), body)
	}
	if !got.Members[0].IsLead {
		t.Errorf("member[0] not the lead: %+v", got.Members[0])
	}
	if got.Members[0].PersonID != fx.lead1.String() {
		t.Errorf("member[0] personId: got %q, want %s", got.Members[0].PersonID, fx.lead1)
	}
	if got.MemberCount != 3 {
		t.Errorf("memberCount: got %d, want 3", got.MemberCount)
	}
	// Stub panels.
	if got.Pulse.Status != "coming_soon" {
		t.Errorf("pulse.status: got %q, want coming_soon", got.Pulse.Status)
	}
	if got.Kudos.Status != "coming_soon" {
		t.Errorf("kudos.status: got %q, want coming_soon", got.Kudos.Status)
	}
	if got.Kudos.Posts == nil {
		t.Error("kudos.posts is nil; want empty slice")
	}
}

// TestTeam_ContractorReadsOwnTeam: contractorA GET /api/team
// returns L1 as lead + A + B as members.
func TestTeam_ContractorReadsOwnTeam(t *testing.T) {
	srv, fx := newTestServer(t)
	status, body := teamGet(t, srv, fx.contractorA)
	if status != 200 {
		t.Fatalf("status %d body=%s", status, body)
	}
	got := decodeTeam(t, body)
	if got.TeamID != fx.lead1.String() {
		t.Errorf("teamId: got %q, want %s (L1)", got.TeamID, fx.lead1)
	}
	if got.NoActiveTeam {
		t.Error("noActiveTeam=true on contractor with active lead")
	}
	if got.Lead == nil || got.Lead.PersonID != fx.lead1.String() {
		t.Errorf("lead: got %+v, want L1 %s", got.Lead, fx.lead1)
	}
	// L1 + A + B = 3
	if got.MemberCount != 3 {
		t.Errorf("memberCount: got %d, want 3; body=%s", got.MemberCount, body)
	}
	// Verify A is in the roster.
	found := false
	for _, m := range got.Members {
		if m.PersonID == fx.contractorA.String() {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("contractor A not in own roster; body=%s", body)
	}
}

// TestTeam_ContractorNoActiveLead: contractor with no active
// relationships gets 200 + noActiveTeam=true.
func TestTeam_ContractorNoActiveLead(t *testing.T) {
	srv, fx := newTestServer(t)
	// End contractor A's relationship so they have no active lead.
	migPool := openMigrationPool(t)
	defer migPool.Close()
	mustExecAPI(t, migPool, `
		UPDATE relationships SET ended_at = NOW()
		 WHERE contractor_id = $1 AND lead_id = $2`,
		fx.contractorA, fx.lead1)

	status, body := teamGet(t, srv, fx.contractorA)
	if status != 200 {
		t.Fatalf("status %d body=%s; want 200 noActiveTeam", status, body)
	}
	got := decodeTeam(t, body)
	if !got.NoActiveTeam {
		t.Errorf("noActiveTeam: got false, want true; body=%s", body)
	}
	if got.TeamID != "" {
		t.Errorf("teamId on noActiveTeam: got %q, want empty", got.TeamID)
	}
	if got.Lead != nil {
		t.Errorf("lead on noActiveTeam: got %+v, want nil", got.Lead)
	}
	if got.MemberCount != 1 {
		t.Errorf("memberCount on noActiveTeam: got %d, want 1 (self)", got.MemberCount)
	}
}

// TestTeam_ExplicitOwnTeamAllowed: explicit GET with own
// teamId returns identical-shape payload to the self-scoped
// fetch.
func TestTeam_ExplicitOwnTeamAllowed(t *testing.T) {
	srv, fx := newTestServer(t)
	status, body := teamGetExplicit(t, srv, fx.lead1, fx.lead1)
	if status != 200 {
		t.Fatalf("status %d body=%s", status, body)
	}
	got := decodeTeam(t, body)
	if got.TeamID != fx.lead1.String() {
		t.Errorf("teamId: got %q, want %s", got.TeamID, fx.lead1)
	}
	if got.MemberCount != 3 {
		t.Errorf("memberCount: got %d, want 3", got.MemberCount)
	}
}

// TestTeam_ExplicitOtherLeadTeam404: L1 cannot read L2's team.
func TestTeam_ExplicitOtherLeadTeam404(t *testing.T) {
	srv, fx := newTestServer(t)
	status, body := teamGetExplicit(t, srv, fx.lead1, fx.lead2)
	if status != 404 {
		t.Errorf("status %d body=%s, want 404", status, body)
	}
	if !strings.Contains(string(body), `"code":"not_found"`) {
		t.Errorf("uniform envelope: body=%s", body)
	}
}

// TestTeam_ExplicitRandomUUID404: a random UUID is a uniform
// 404 with byte-identical body to the other-team deny.
func TestTeam_ExplicitRandomUUID404(t *testing.T) {
	srv, fx := newTestServer(t)
	rnd := uuid.New()
	statusRand, bodyRand := teamGetExplicit(t, srv, fx.lead1, rnd)
	statusOther, bodyOther := teamGetExplicit(t, srv, fx.lead1, fx.lead2)
	if statusRand != 404 || statusOther != 404 {
		t.Fatalf("statuses: rand=%d, other=%d; want both 404", statusRand, statusOther)
	}
	if string(bodyRand) != string(bodyOther) {
		t.Errorf("deny envelope not byte-identical:\n random=%s\n other=%s", bodyRand, bodyOther)
	}
}

// TestTeam_PastContractorDenied: a past contractor of L1
// (relationship ended) gets uniform 404 on explicit
// /api/teams/{L1.id}; self-scoped GET /api/team returns the
// noActiveTeam shape.
func TestTeam_PastContractorDenied(t *testing.T) {
	srv, fx := newTestServer(t)
	migPool := openMigrationPool(t)
	defer migPool.Close()
	mustExecAPI(t, migPool, `
		UPDATE relationships SET ended_at = NOW()
		 WHERE contractor_id = $1 AND lead_id = $2`,
		fx.contractorA, fx.lead1)

	// Self-scoped: noActiveTeam shape.
	statusSelf, bodySelf := teamGet(t, srv, fx.contractorA)
	if statusSelf != 200 {
		t.Fatalf("self GET status %d body=%s", statusSelf, bodySelf)
	}
	got := decodeTeam(t, bodySelf)
	if !got.NoActiveTeam {
		t.Errorf("past contractor self GET: noActiveTeam=false; body=%s", bodySelf)
	}
	// Explicit former-team probe: 404.
	statusEx, bodyEx := teamGetExplicit(t, srv, fx.contractorA, fx.lead1)
	if statusEx != 404 {
		t.Errorf("past contractor explicit GET status %d body=%s, want 404", statusEx, bodyEx)
	}
}

// TestTeam_RosterOmitsPhone: even after the subject opted into
// phone_visible_to_lead, the team roster response MUST NOT
// carry the literal "phone" substring (§3 / §11.2 binding).
func TestTeam_RosterOmitsPhone(t *testing.T) {
	srv, fx := newTestServer(t)
	// Subject opts into phone sharing on their M4.2 profile.
	if status, body := patchProfile(t, srv, fx.contractorA, map[string]any{
		"phone":              "+1 555 TEAM",
		"phoneVisibleToLead": true,
	}); status != 200 {
		t.Fatalf("seed PATCH: %d %s", status, body)
	}
	// Lead reads team.
	status, body := teamGet(t, srv, fx.lead1)
	if status != 200 {
		t.Fatalf("status %d body=%s", status, body)
	}
	if strings.Contains(string(body), `"phone"`) {
		t.Errorf("team roster leaked 'phone' key; body=%s", body)
	}
	if strings.Contains(string(body), "555 TEAM") {
		t.Errorf("team roster leaked phone value; body=%s", body)
	}
	if strings.Contains(string(body), `"phoneVisibleToLead"`) {
		t.Errorf("team roster leaked phoneVisibleToLead key; body=%s", body)
	}
}

// TestTeam_TeamNameFallbackAndCustom: with no team_name set,
// the response renders "{first}'s Pod"; after PATCH sets a
// custom team_name, the response surfaces the custom value.
func TestTeam_TeamNameFallbackAndCustom(t *testing.T) {
	srv, fx := newTestServer(t)
	// Fallback path.
	status, body := teamGet(t, srv, fx.lead1)
	if status != 200 {
		t.Fatalf("status %d body=%s", status, body)
	}
	got := decodeTeam(t, body)
	if !strings.HasSuffix(got.TeamName, "'s Pod") {
		t.Errorf("fallback team name: got %q, want suffix \"'s Pod\"", got.TeamName)
	}

	// Custom path: set team_name directly on lead's profile via
	// the migration pool (the lead surfaces an editor in a
	// follow-up; for this test we just write the column).
	migPool := openMigrationPool(t)
	defer migPool.Close()
	mustExecAPI(t, migPool, `
		INSERT INTO person_profiles (person_id, team_name, updated_by, updated_at)
		VALUES ($1, $2, $1, NOW())
		ON CONFLICT (person_id) DO UPDATE SET team_name = EXCLUDED.team_name`,
		fx.lead1, "Dolphin Pod")

	status2, body2 := teamGet(t, srv, fx.lead1)
	if status2 != 200 {
		t.Fatalf("status %d body=%s", status2, body2)
	}
	got2 := decodeTeam(t, body2)
	if got2.TeamName != "Dolphin Pod" {
		t.Errorf("custom team name: got %q, want %q", got2.TeamName, "Dolphin Pod")
	}
}

// TestTeam_AuditRowPair: GET /api/team emits one team_view
// auth + delivery pair per fetch. Re-fetching adds another
// pair.
func TestTeam_AuditRowPair(t *testing.T) {
	srv, fx := newTestServer(t)
	beforeA := countAuditAuth(t, srv, "team", fx.lead1)
	beforeD := countAuditDelivery(t, srv, "team", fx.lead1)
	if status, body := teamGet(t, srv, fx.lead1); status != 200 {
		t.Fatalf("lead GET status %d body=%s", status, body)
	}
	afterA := countAuditAuth(t, srv, "team", fx.lead1)
	afterD := countAuditDelivery(t, srv, "team", fx.lead1)
	if afterA-beforeA != 1 {
		t.Errorf("auth rows: delta %d, want 1", afterA-beforeA)
	}
	if afterD-beforeD != 1 {
		t.Errorf("delivery rows: delta %d, want 1", afterD-beforeD)
	}
	// Second fetch: another pair.
	if status, body := teamGet(t, srv, fx.lead1); status != 200 {
		t.Fatalf("second lead GET status %d body=%s", status, body)
	}
	afterA2 := countAuditAuth(t, srv, "team", fx.lead1)
	afterD2 := countAuditDelivery(t, srv, "team", fx.lead1)
	if afterA2-afterA != 1 {
		t.Errorf("second-fetch auth rows: delta %d, want 1", afterA2-afterA)
	}
	if afterD2-afterD != 1 {
		t.Errorf("second-fetch delivery rows: delta %d, want 1", afterD2-afterD)
	}
}

// TestTeam_DenyAuthRowOnly: forbidden explicit read emits an
// auth deny row + NO delivery row. The record_id on the audit
// row is the probed teamId (not the actor).
func TestTeam_DenyAuthRowOnly(t *testing.T) {
	srv, fx := newTestServer(t)
	// L1 probes L2's team.
	beforeAuthL2 := countAuditAuth(t, srv, "team", fx.lead2)
	beforeDelivL2 := countAuditDelivery(t, srv, "team", fx.lead2)
	status, body := teamGetExplicit(t, srv, fx.lead1, fx.lead2)
	if status != 404 {
		t.Fatalf("status %d body=%s; want 404", status, body)
	}
	afterAuthL2 := countAuditAuth(t, srv, "team", fx.lead2)
	afterDelivL2 := countAuditDelivery(t, srv, "team", fx.lead2)
	if afterAuthL2-beforeAuthL2 != 1 {
		t.Errorf("L2 deny auth rows: delta %d, want 1", afterAuthL2-beforeAuthL2)
	}
	if afterDelivL2-beforeDelivL2 != 0 {
		t.Errorf("L2 deny delivery rows: delta %d, want 0", afterDelivL2-beforeDelivL2)
	}
}

// TestTeam_Unauthenticated_401: no actor → 401.
func TestTeam_Unauthenticated_401(t *testing.T) {
	srv, _ := newTestServer(t)
	resp := rawRequest(t, srv, "GET", "/api/team", uuid.Nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		buf, _ := io.ReadAll(resp.Body)
		t.Errorf("status %d body=%s; want 401", resp.StatusCode, buf)
	}
}

// ---- Static tripwires ----
//
// These read the embedded web assets and the Go handler files
// to ensure slice C's scope holds: roster present, kudos +
// pulse are stubs only, forbidden vocabulary absent.

// readRepoFile reads a repo-relative file path. Walks up until
// it finds a directory containing go.mod, then resolves. Tests
// run from internal/api so the relative path needs to climb
// out of the package directory.
func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("cwd: %v", err)
	}
	// Walk up looking for go.mod.
	dir := wd
	for i := 0; i < 8; i++ {
		if _, err := os.Stat(dir + "/go.mod"); err == nil {
			break
		}
		dir = dir + "/.."
	}
	full := dir + "/" + rel
	data, err := os.ReadFile(full)
	if err != nil {
		t.Fatalf("read %s: %v", full, err)
	}
	return string(data)
}

// TestTeam_StaticTripwire_DOMHooks: the team-view DOM is
// present in index.html with the elements the renderer reads.
func TestTeam_StaticTripwire_DOMHooks(t *testing.T) {
	html := readRepoFile(t, "internal/api/web/index.html")
	required := []string{
		`id="team-view"`,
		`id="team-view-name"`,
		`id="team-view-lead-line"`,
		`id="team-view-roster-list"`,
		`id="team-view-roster-empty"`,
		`id="team-view-no-team"`,
		`id="team-view-pulse-stub"`,
		`id="team-view-kudos-stub"`,
		`href="/dashboard/team"`,
		`id="sidebar-team-link"`,
		// Stub copy
		`Team pulse will appear here once this slice is enabled`,
		`Kudos thread coming next`,
	}
	for _, want := range required {
		if !strings.Contains(html, want) {
			t.Errorf("index.html missing required hook %q", want)
		}
	}
}

// TestTeam_StaticTripwire_RenderFunctions: app.js carries the
// renderer + the route regex.
func TestTeam_StaticTripwire_RenderFunctions(t *testing.T) {
	js := readRepoFile(t, "internal/api/web/app.js")
	required := []string{
		`function renderTeamView(`,
		`function renderTeamPage(`,
		`function renderTeamRosterCard(`,
		`const TEAM_PATH_RE`,
	}
	for _, want := range required {
		if !strings.Contains(js, want) {
			t.Errorf("app.js missing required symbol %q", want)
		}
	}
}

// TestTeam_StaticTripwire_ForbiddenVocab: the team-view CSS,
// HTML, and JS render path don't introduce ranking / sentiment
// / risk / score vocabulary. Mirrors the M3.4.1 banned-vocab
// tripwire shape.
//
// Approach: scan the team-related lines for forbidden tokens.
// We're permissive elsewhere — Fireflies-related strings live
// on the meetings panel, and "score" appears in unrelated
// contexts via the existing meeting/pulse code paths.
func TestTeam_StaticTripwire_ForbiddenVocab(t *testing.T) {
	html := readRepoFile(t, "internal/api/web/index.html")
	teamSection := sliceBetween(t, html,
		`<!-- M4.1 slice C — Team / Pod page.`,
		`<!-- Redaction request modal -->`)
	if teamSection == "" {
		t.Fatal("team section not found in index.html")
	}

	js := readRepoFile(t, "internal/api/web/app.js")
	teamJSSection := sliceBetween(t, js,
		"// ============================================================\n// M4.1 slice C — Team / Pod page",
		`document.addEventListener('DOMContentLoaded', init);`)
	if teamJSSection == "" {
		t.Fatal("team JS section not found in app.js")
	}

	forbidden := []string{
		"ranking", "leaderboard", "sentiment",
		"at-risk", "at_risk",
		"low-performer", "low_performer",
		"top-performer", "top_performer",
		"performance-score", "performance_score",
		"composite-score", "composite_score",
		"engagement-level", "engagement_level",
		"flagged",
		"fireflies", "transcript", "coaching",
		"ledger",
	}
	for _, tok := range forbidden {
		// Whole-word-ish: surround in word-boundary regex.
		re := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(tok) + `\b`)
		if re.MatchString(teamSection) {
			t.Errorf("team-section index.html contains forbidden token %q", tok)
		}
		if re.MatchString(teamJSSection) {
			t.Errorf("team-section app.js contains forbidden token %q", tok)
		}
	}

	// Standalone "risk" / "score" — case-insensitive whole word.
	for _, tok := range []string{"risk", "score"} {
		re := regexp.MustCompile(`(?i)\b` + tok + `\b`)
		if re.MatchString(teamSection) {
			t.Errorf("team-section index.html contains forbidden token %q", tok)
		}
		if re.MatchString(teamJSSection) {
			t.Errorf("team-section app.js contains forbidden token %q", tok)
		}
	}
}

// TestTeam_StaticTripwire_NoKudosWriteUI: slice C ships kudos
// as a stub. The team section MUST NOT contain a POST /api/teams
// /.../kudos handler marker or a composer textarea/button id.
func TestTeam_StaticTripwire_NoKudosWriteUI(t *testing.T) {
	html := readRepoFile(t, "internal/api/web/index.html")
	teamSection := sliceBetween(t, html,
		`<!-- M4.1 slice C — Team / Pod page.`,
		`<!-- Redaction request modal -->`)
	if teamSection == "" {
		t.Fatal("team section not found in index.html")
	}
	js := readRepoFile(t, "internal/api/web/app.js")
	teamJSSection := sliceBetween(t, js,
		"// ============================================================\n// M4.1 slice C — Team / Pod page",
		`document.addEventListener('DOMContentLoaded', init);`)
	if teamJSSection == "" {
		t.Fatal("team JS section not found in app.js")
	}

	// No composer/textarea inside the slice-C team section.
	bannedHTML := []string{
		`team-view-kudos-composer`,
		`team-kudos-submit`,
		`<textarea`,
		`<input`,
		`<form`,
	}
	for _, b := range bannedHTML {
		if strings.Contains(teamSection, b) {
			t.Errorf("slice C team section contains kudos-write marker %q (deferred to slice D)", b)
		}
	}
	// No POST/DELETE kudos calls in the slice-C JS section.
	bannedJS := []string{
		`POST', '/api/teams/`,
		`DELETE', '/api/teams/`,
		`/kudos`,
	}
	for _, b := range bannedJS {
		if strings.Contains(teamJSSection, b) {
			t.Errorf("slice C team JS section contains kudos-write marker %q (deferred to slice D)", b)
		}
	}
}

// TestTeam_StaticTripwire_NoPulseFilterUI: slice C ships pulse
// as a stub. The team section MUST NOT contain a per-teammate
// filter dropdown or pulse-aggregate fetch.
func TestTeam_StaticTripwire_NoPulseFilterUI(t *testing.T) {
	html := readRepoFile(t, "internal/api/web/index.html")
	teamSection := sliceBetween(t, html,
		`<!-- M4.1 slice C — Team / Pod page.`,
		`<!-- Redaction request modal -->`)
	if teamSection == "" {
		t.Fatal("team section not found in index.html")
	}
	js := readRepoFile(t, "internal/api/web/app.js")
	teamJSSection := sliceBetween(t, js,
		"// ============================================================\n// M4.1 slice C — Team / Pod page",
		`document.addEventListener('DOMContentLoaded', init);`)
	if teamJSSection == "" {
		t.Fatal("team JS section not found in app.js")
	}
	// No `<select>` in the team section.
	if strings.Contains(teamSection, "<select") {
		t.Error("slice C team section contains a <select> (per-teammate pulse filter deferred to slice E)")
	}
	// No pulse-aggregate API call in the team JS section.
	if strings.Contains(teamJSSection, "team-pulse") {
		t.Error("slice C team JS section references team-pulse (deferred to slice E)")
	}
}

// sliceBetween returns the substring of `s` between the first
// occurrence of `start` and the next occurrence of `end` (after
// start). Returns "" if either marker is missing. Used to scope
// vocabulary tripwires to just the team-related DOM/JS regions,
// since the same file contains M3 / M4.2 / M4.3 surfaces that
// legitimately use words like "score" or "transcript".
func sliceBetween(t *testing.T, s, start, end string) string {
	t.Helper()
	a := strings.Index(s, start)
	if a < 0 {
		return ""
	}
	rest := s[a:]
	b := strings.Index(rest, end)
	if b < 0 {
		return ""
	}
	return rest[:b]
}

// openMigrationPool is the migration-role pool used by tests
// that need to mutate fixture state RLS would otherwise block
// (e.g. ending relationships, setting team_name directly).
// Pulled into team_test.go because the existing helper sits in
// meetings_test.go's file scope; both files live in package
// api_test so the symbol is shared.
//
// Defined ONCE in this file under the api_test package; the
// older helper of the same name in meetings_test.go already
// exists, so we use that one — Go would refuse a duplicate
// declaration. This is a no-op stub for clarity that the test
// file deliberately reuses meetings_test.go's
// openMigrationPool — see grep `openMigrationPool` for the
// canonical definition.

// (no openMigrationPool defined here — uses the one in
//  meetings_test.go via the shared package.)
var _ = context.Background // keep import live in this file