package api_test

import (
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// stripSectionByID removes a complete <section id="..."> ...
// </section> block (including the opening <section> tag) from
// the given HTML. Used by the metadata-only tripwire to scope
// scans to "the page minus the panels that legitimately surface
// transcript / summary content."
//
// If the id isn't found, the input is returned unchanged. The
// </section> match is greedy from the section's start; if the
// section contains nested </section> tags (it shouldn't — these
// are top-level workspace sections), the first one wins.
func stripSectionByID(html, id string) string {
	idx := strings.Index(html, `id="`+id+`"`)
	if idx < 0 {
		return html
	}
	startTag := strings.LastIndex(html[:idx], "<section")
	if startTag < 0 {
		startTag = idx
	}
	end := strings.Index(html[startTag:], "</section>")
	if end < 0 {
		return html
	}
	end += startTag + len("</section>")
	return html[:startTag] + html[end:]
}

// fetchEmbed gets a static file from the embedded UI served by the
// test server. Returns the body as a string for substring assertions.
// Reuses newTestServer to spin up the same handler chain real
// production runs use.
func fetchEmbed(t *testing.T, path string) string {
	t.Helper()
	srv, _ := newTestServer(t)
	defer srv.Close()
	resp, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatalf("get %s: %v", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get %s: status %d", path, resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// TestWorkspaceStructure (M3.3 tripwire, extended by the UX
// simplification pass): the lead review workspace renders SEVEN
// sections in a fixed order. A future refactor that silently
// reorders them — or quietly drops the review-summary strip back
// to a separate widget — fails this test.
//
// The ordering is canonical:
//
//	profile header → review summary → meetings (Meeting notes) →
//	pulse (Vibes) → messages → timeline → composer
//
// The strip's existence is part of the workspace identity (per
// design v1.0 §"Review summary strip"); an empty contractor still
// renders the strip with "—" chips.
//
// DOM IDs are intentionally unchanged from the M3.3 form: the
// UX simplification pass renamed only USER-VISIBLE TEXT
// (Pulse→Vibes, Meeting intelligence→Meeting notes). The
// `id="pulse"` / `id="meetings"` element handles + the JS
// hooks + the `pulse-*` CSS classes all stay so we don't
// blast-radius into the backend `pulse_*` audit / route /
// table naming.
func TestWorkspaceStructure(t *testing.T) {
	html := fetchEmbed(t, "/")

	wantInOrder := []string{
		`id="profile"`,
		`id="review-summary"`,
		`id="meetings"`,
		`id="pulse"`,
		`id="messages"`,
		`id="timeline"`,
		`id="composer"`,
	}
	lastIdx := -1
	for _, marker := range wantInOrder {
		i := strings.Index(html, marker)
		if i < 0 {
			t.Errorf("M3.3 workspace structure: missing %s in /index.html", marker)
			continue
		}
		if i <= lastIdx {
			t.Errorf("M3.3 workspace structure: %s appears out of order (at %d, prev at %d)", marker, i, lastIdx)
		}
		lastIdx = i
	}

	// The three review-summary chips must all be present so the
	// strip's empty-state renders before any data has loaded.
	//
	// UX simplification pass — the "Pending redactions" and
	// "Source tombstones" chips were removed from the dashboard
	// summary (their backend surfaces remain at the API / DB
	// layer for the policy-owner review path). The three chips
	// that REMAIN are descriptive only: meeting count, vibe count,
	// latest rating. Forbidden chip ids are asserted absent in
	// TestUXSimplification_NoTechnicalCopy below.
	wantChips := []string{
		`id="review-summary-meetings-value"`,
		`id="review-summary-pulses-value"`,
		`id="review-summary-rating-value"`,
	}
	for _, c := range wantChips {
		if !strings.Contains(html, c) {
			t.Errorf("M3.3 workspace structure: missing review-summary chip %s", c)
		}
	}
}

// TestMeetingsSection_StaysMetadataOnly (M3.3 tripwire): the
// Meeting intelligence section's served markup contains the
// "Fireflies metadata" pill copy AND does NOT contain any AI /
// summary / transcript-body string. Future regressions that quietly
// leak `actionItems`, `summary`, `sentimentLabel`, `transcriptBody`,
// etc. into the section's markup will fail here.
//
// The negating copy on the section's pill ("no summaries or action
// items in this view") is the deliberate exception — it READS
// like the strings we're forbidding but it documents their
// absence. To allow that single exception while still catching
// real leaks, we scan only the part of the index.html INSIDE the
// meetings section's tag, with the negating-copy line removed.
func TestMeetingsSection_StaysMetadataOnly(t *testing.T) {
	html := fetchEmbed(t, "/")

	// Slice from the meetings section's opening to its closing
	// </section>. The next sibling section is the pulse section.
	start := strings.Index(html, `id="meetings"`)
	if start < 0 {
		t.Fatal("meetings section not found")
	}
	end := strings.Index(html[start:], `id="pulse"`)
	if end < 0 {
		t.Fatal("pulse section not found after meetings (expected M3.3 ordering)")
	}
	section := html[start : start+end]

	// The "Fireflies metadata" pill must be present — it's the
	// load-bearing copy that names the surface.
	if !strings.Contains(section, "Fireflies metadata") {
		t.Errorf("meetings section missing 'Fireflies metadata' pill copy")
	}

	// Forbidden substrings that imply AI-derived content or
	// transcript body landed in the section.
	forbidden := []string{
		"actionItems", "action_items",
		"sentimentLabel", "sentiment_label",
		"riskTag", "risk_tag",
		"transcriptBody", "transcript_body",
		"keyFindings", "key_findings",
		"summary_overview", "ai_summary",
	}
	// The negating-copy line in the section explicitly forbids
	// "summaries or action items" — that's the exception. We
	// strip it before scanning for the lower-case "summary" word.
	stripped := section
	for _, neg := range []string{
		`title="Synced from Fireflies. Metadata only — no summaries or action items in this view."`,
		`Meetings synced from Fireflies where this contractor appears.`,
		`Open a meeting to view it in Fireflies (audited).`,
		`No Fireflies meetings for this contractor.`,
		`<!-- Meeting intelligence (M3.1a). Visually distinct from the`,
		`coaching timeline below so the lead never confuses what`,
		`they wrote with what Fireflies ingested. Metadata only:`,
		`no AI summaries, no action items, no transcript bodies. -->`,
		// M3.5 — sync-status badge + empty-state copy. None of
		// the new strings imply AI content, but they're stripped
		// for the same reason as the M3.1a negating copy: the
		// scan is for forbidden substrings inside the section,
		// and the M3.5 comment block contains the word "sync"
		// repeatedly. The block is meta-commentary, not surface.
		`<!-- M3.5 sync-status badge. Populated by renderMeetingsSyncStatus.`,
		`Hidden until the first /api/meetings/sync-status response lands so`,
		`a stale-rendered "fresh" never flashes before the data arrives. -->`,
		`<!-- M3.5 empty-state. Two-line shape so the no_visible_meetings_yet`,
		`state can show its secondary copy ("This can mean no matched`,
		`meetings, no sync yet, or meetings not matched by verified email.")`,
		`without claiming global sync health. JS populates both lines and`,
		`toggles the secondary visibility per freshness state. -->`,
	} {
		stripped = strings.ReplaceAll(stripped, neg, "")
	}
	for _, bad := range forbidden {
		if strings.Contains(stripped, bad) {
			t.Errorf("M3.3 metadata-only invariant: meetings section contains forbidden token %q (section excerpt with neg-copy stripped)", bad)
		}
	}
	// Generic "summary" word: case-insensitive scan with the
	// negating copy stripped. Any real surfacing of an AI summary
	// would land here.
	if regexp.MustCompile(`(?i)\bsummary\b`).MatchString(stripped) {
		t.Errorf("M3.3 metadata-only invariant: meetings section still mentions 'summary' after stripping known negating copy")
	}
}

// TestMeetingsSection_SyncStatusBadgePresent (M3.5 tripwire):
// the Meeting intelligence section header carries the
// sync-status badge structure that the JS populates. Pins the
// existence of the DOM hooks so a future refactor that quietly
// drops the badge fails here.
//
// We assert on the served HTML — not the rendered state. The
// badge starts `hidden`; the JS unhides it once the data lands.
func TestMeetingsSection_SyncStatusBadgePresent(t *testing.T) {
	html := fetchEmbed(t, "/")

	wantMarkers := []string{
		`id="meetings-sync-status"`,
		`id="meetings-sync-dot"`,
		`id="meetings-sync-text"`,
		`id="meetings-pagination"`,
		`id="meetings-pagination-count"`,
		`id="meetings-load-more"`,
		`id="meetings-empty-primary"`,
		`id="meetings-empty-secondary"`,
	}
	for _, m := range wantMarkers {
		if !strings.Contains(html, m) {
			t.Errorf("M3.5 sync-status: missing marker %s in /index.html", m)
		}
	}

	// The served JS must carry the renderer + the freshness-state
	// branches; a regression that removes the renderer would
	// leave the badge structure in HTML but never paint it.
	js := fetchEmbed(t, "/app.js")
	wantJSMarkers := []string{
		`function renderMeetingsSyncStatus`,
		`no_visible_meetings_yet`,
		`This can mean no matched meetings, no sync yet, or meetings not matched by verified email.`,
		`No Fireflies meetings visible for this profile yet.`,
		`No Fireflies meetings matched this contractor in the latest sync.`,
		`const MEETINGS_PAGE_SIZE = 5`,
		`state.meetingsVisibleCount = MEETINGS_PAGE_SIZE`,
		`Showing ${visibleCount} of ${meetings.length}`,
	}
	for _, m := range wantJSMarkers {
		if !strings.Contains(js, m) {
			t.Errorf("M3.5 sync-status: missing JS marker %q", m)
		}
	}
}

// TestMeetingDetailPage_StaysMetadataOnly (M3.4.1 Stage 1 tripwire):
// the served meeting-detail view in /index.html carries the Stage
// 1 markers AND does NOT contain any AI / summary / transcript
// strings. Future regressions that quietly leak `actionItems`,
// `summary`, `sentimentLabel`, `transcriptBody`, etc. into the
// detail view's markup will fail here. Same scan shape as the
// existing M3.3 `TestMeetingsSection_StaysMetadataOnly` test;
// independent so a refactor that moves the section can be caught.
func TestMeetingDetailPage_StaysMetadataOnly(t *testing.T) {
	html := fetchEmbed(t, "/")

	// Slice the meeting-detail-view <main>.
	start := strings.Index(html, `id="meeting-detail-view"`)
	if start < 0 {
		t.Fatal("meeting-detail-view section not found in /index.html")
	}
	end := strings.Index(html[start:], `</main>`)
	if end < 0 {
		t.Fatal("meeting-detail-view </main> close not found")
	}
	section := html[start : start+end]

	// Required markers — the Stage 1 contract:
	for _, m := range []string{
		`id="meeting-detail-title"`,
		`id="meeting-detail-back"`,
		`id="meeting-detail-open"`,
		`id="meeting-detail-organizer"`,
		`id="meeting-detail-duration"`,
		`id="meeting-detail-date"`,
		`id="meeting-detail-participants"`,
		`id="meeting-detail-footer"`,
		`id="meeting-detail-sync"`,
		`Showing meeting metadata only`,
	} {
		if !strings.Contains(section, m) {
			t.Errorf("M3.4.1 Stage 1: missing marker %q in meeting-detail view", m)
		}
	}

	// Strip the design-comment block (mentions "transcript", "AI
	// summary", etc.) before scanning for forbidden tokens. The
	// comment documents what the view doesn't show; the scan is
	// for actual surface leakage.
	//
	// M3.4.1 Stage 2 + Stage 3 amendment: the summary section AND
	// the transcript section both legitimately landed in this
	// same <main>, so we strip both before running the Stage 1
	// metadata-only scan. Each stage has its own dedicated
	// tripwire (TestMeetingDetailPage_SummarySection,
	// TestMeetingDetailPage_TranscriptSection) that asserts its
	// own shape. The Stage 1 tripwire's role is now scoped to
	// "no transcript/summary content leaks into the metadata +
	// footer regions."
	stripped := section
	stripped = stripSectionByID(stripped, "meeting-detail-summary-section")
	stripped = stripSectionByID(stripped, "meeting-detail-transcript-section")
	stripped = stripSectionByID(stripped, "meeting-detail-lead-prep-section")
	for _, neg := range []string{
		`<!-- M3.4.1 Stage 1 — internal meeting detail page. Metadata-only;`,
		`no transcript, no Fireflies AI summary, no LLM analysis. Each`,
		`Stages 2-4 panel will land here behind its own posture gate`,
		`per docs/M3.4.1-meeting-detail-page-design.md §9. Hidden until`,
		`the SPA router detects /contractors/{cid}/meetings/{mid} in`,
		`location.pathname. -->`,
		`<!-- M3.4.1 Stage 2 — Fireflies-native summary section.`,
		`Same gate + lazy-load pattern as the transcript`,
		`section below. Renders only Fireflies-native fields`,
		`(overview, short summary, action items, topics, outline)`,
		`with a provenance label on each. NO sentiment / score /`,
		`risk / ranking / performance fields under any name —`,
		`banned by M3.4.1 §5d.ii. -->`,
		`<!-- M3.4.1 Stage 3 — transcript section. Hidden until the`,
		`Fireflies posture is signed AND the lead has clicked`,
		`"Load transcript". Lazy-load is deliberate: every fetch`,
		`lands an audit.transcript_fetches row, so we don't pull`,
		`on page open. The lead's click is the audit trigger. -->`,
		`<!-- Gate-status footer — load-bearing "this surface is honest`,
		`about what it isn't" element. Stage 2/3/4 will replace this`,
		`with the live panels as their posture gates clear. -->`,
		`<!-- Error / loading states. The router toggles these so a`,
		`deliberate 404 lands in a clean dead-end rather than a`,
		`broken-empty page. -->`,
	} {
		stripped = strings.ReplaceAll(stripped, neg, "")
	}

	forbidden := []string{
		"actionItems", "action_items",
		"sentimentLabel", "sentiment_label",
		"riskTag", "risk_tag",
		"transcriptBody", "transcript_body",
		"summary_overview", "ai_summary",
		"leadPrep", "lead_prep",
	}
	for _, bad := range forbidden {
		if strings.Contains(stripped, bad) {
			t.Errorf("M3.4.1 Stage 1: meeting-detail view leaked forbidden token %q", bad)
		}
	}
	// Generic "summary" / "transcript" word scan (case-insensitive)
	// after stripping the negating-copy comments.
	if regexp.MustCompile(`(?i)\b(summary|transcript)\b`).MatchString(stripped) {
		t.Errorf("M3.4.1 Stage 1: meeting-detail view still mentions 'summary' or 'transcript' after stripping known negating copy")
	}
}

// TestMeetingDetailPage_SummarySection (M3.4.1 Stage 2 tripwire):
// the meeting-detail view carries the summary-section DOM hooks
// and the locked nudge copy. JS toggles visibility on posture +
// availability; the static-file scan pins the structure.
//
// Also asserts:
//  - the JS render path renders ONLY the five Fireflies-native
//    field labels (Short summary, Overview, Action items, Topics
//    discussed, Outline) — no sentiment/score/risk/ranking/
//    performance labels
//  - the JS "Use in note" hook routes through stageTranscriptText
//    (shared staging contract)
//  - sessionStorage (not localStorage) is the staging channel
//  - the response type in types.go does not include any
//    forbidden field name
func TestMeetingDetailPage_SummarySection(t *testing.T) {
	html := fetchEmbed(t, "/")

	for _, m := range []string{
		`id="meeting-detail-summary-section"`,
		`id="meeting-detail-summary-load"`,
		`id="meeting-detail-summary-list"`,
		`id="meeting-detail-summary-nudge"`,
		`Generated by Fireflies`,
		`Review and rewrite in your own words before saving.`,
	} {
		if !strings.Contains(html, m) {
			t.Errorf("M3.4.1 Stage 2: missing HTML marker %q", m)
		}
	}

	js := fetchEmbed(t, "/app.js")
	for _, m := range []string{
		`function wireSummaryLoad`,
		`function renderSummaryPanel`,
		`function stageSummaryText`,
		`/api/contractors/${encodeURIComponent(contractorId)}/meetings/${encodeURIComponent(meetingId)}/summary`,
		// Renderer references the five Fireflies-native labels:
		`'Short summary'`,
		`'Overview'`,
		`'Action items'`,
		`'Topics discussed'`,
		`'Outline'`,
		// Staging delegates to the transcript path (shared
		// contract — one implementation, two call sites).
		`stageTranscriptText(text, contractorId)`,
	} {
		if !strings.Contains(js, m) {
			t.Errorf("M3.4.1 Stage 2: missing JS marker %q", m)
		}
	}

	// Forbidden field labels — Stage 2 must NEVER render a
	// scoring/risk/sentiment category. The renderSummaryPanel
	// fields list is the only place labels are introduced, so
	// scanning the served JS catches any future addition.
	jsLower := strings.ToLower(js)
	for _, bad := range []string{
		"'sentiment'", `"sentiment"`,
		"'score'", `"score"`,
		"'risk'", `"risk"`,
		"'ranking'", `"ranking"`,
		"'performance'", `"performance"`,
		"'evaluation'", `"evaluation"`,
	} {
		if strings.Contains(jsLower, strings.ToLower(bad)) {
			t.Errorf("M3.4.1 Stage 2 forbidden label %q in app.js (scoring/risk/sentiment surface banned)", bad)
		}
	}

	// And the served HTML must not bake any of those labels into
	// the summary section's static markup either.
	htmlLower := strings.ToLower(html)
	for _, bad := range []string{
		"sentiment", "risk label", "performance label",
		"ranking", "evaluation",
		// Avoid bare "score" / "risk" / "performance" — too many
		// false positives (e.g. M3.2 "score" appears in
		// Amendment-4 negating copy). The combined-word forms
		// above are tighter and still catch real surface labels.
	} {
		if strings.Contains(htmlLower, bad) {
			// Specifically scan the summary section to avoid
			// false positives from negating copy elsewhere on
			// the page.
			start := strings.Index(html, `id="meeting-detail-summary-section"`)
			if start < 0 {
				continue
			}
			end := strings.Index(html[start:], `</section>`)
			if end < 0 {
				continue
			}
			section := strings.ToLower(html[start : start+end])
			if strings.Contains(section, bad) {
				t.Errorf("M3.4.1 Stage 2: summary section's static HTML contains forbidden token %q", bad)
			}
		}
	}
}

// TestMeetingDetailPage_TranscriptSection (M3.4.1 Stage 3 tripwire):
// the meeting-detail view carries the transcript-section DOM hooks
// and the locked nudge copy. JS toggles visibility on posture +
// availability; the static-file scan pins the structure.
//
// Also asserts the JS render path is present (lazy-load by click,
// 200-char cap on staging, sessionStorage staging key, locked nudge
// string identical to the M3.4.1 §7e contract).
func TestMeetingDetailPage_TranscriptSection(t *testing.T) {
	html := fetchEmbed(t, "/")

	// HTML markers — the Stage 3 DOM contract.
	for _, m := range []string{
		`id="meeting-detail-transcript-section"`,
		`id="meeting-detail-transcript-load"`,
		`id="meeting-detail-transcript-list"`,
		`id="meeting-detail-transcript-nudge"`,
		`Live from Fireflies`,
		`Review and rewrite in your own words before saving.`,
	} {
		if !strings.Contains(html, m) {
			t.Errorf("M3.4.1 Stage 3: missing HTML marker %q", m)
		}
	}

	// JS markers — the render path + staging contract.
	js := fetchEmbed(t, "/app.js")
	for _, m := range []string{
		`function wireTranscriptLoad`,
		`function renderTranscriptSentences`,
		`function stageTranscriptText`,
		`TRANSCRIPT_STAGE_MAX_CHARS`,
		`STAGED_NOTE_KEY`,
		`/api/contractors/${encodeURIComponent(contractorId)}/meetings/${encodeURIComponent(meetingId)}/transcript`,
		`Review and rewrite in your own words before saving.`,
	} {
		if !strings.Contains(js, m) {
			t.Errorf("M3.4.1 Stage 3: missing JS marker %q", m)
		}
	}

	// The 200-char cap must be the literal value 200, not e.g.
	// 1000 or "unlimited". This is the design's §6 quote cap.
	if !strings.Contains(js, "TRANSCRIPT_STAGE_MAX_CHARS = 200") {
		t.Errorf("M3.4.1 Stage 3: TRANSCRIPT_STAGE_MAX_CHARS must be exactly 200; the design's quote cap is binding")
	}

	// Belt-and-braces: no `localStorage.setItem` for staged text.
	// sessionStorage is the right scope (per-tab); localStorage
	// would leak staged transcripts across tabs and survive a
	// browser close.
	for _, bad := range []string{
		`localStorage.setItem('hr_dashboard_staged_note'`,
		`localStorage.setItem("hr_dashboard_staged_note"`,
	} {
		if strings.Contains(js, bad) {
			t.Errorf("M3.4.1 Stage 3: staged-note text must use sessionStorage, not localStorage; found %q", bad)
		}
	}
}

// TestMeetingDetailPage_UnavailableBanner (M3.6 tripwire): the
// meeting-detail view carries the unavailable-banner DOM markers
// and the literal banner copy. JS toggles visibility based on the
// API response; the static-file scan pins the structure.
func TestMeetingDetailPage_UnavailableBanner(t *testing.T) {
	html := fetchEmbed(t, "/")

	for _, m := range []string{
		`id="meeting-detail-unavailable-banner"`,
		`id="meeting-detail-unavailable-secondary"`,
		`This meeting is no longer available in Fireflies.`,
	} {
		if !strings.Contains(html, m) {
			t.Errorf("M3.6 unavailable-banner: missing marker %q in /index.html", m)
		}
	}

	// The served JS must carry the render path that toggles the
	// banner + disables the Open-in-Fireflies button on
	// unavailable meetings. The JS references DOM ids (with
	// hyphens) and CSS class modifiers (with BEM underscores);
	// both shapes are checked.
	js := fetchEmbed(t, "/app.js")
	for _, m := range []string{
		`availabilityStatus === 'unavailable'`,
		`#meeting-detail-unavailable-banner`,
		`meeting__unavailable-badge`,
		`meeting-detail__open--disabled`,
		`meeting__open--disabled`,
	} {
		if !strings.Contains(js, m) {
			t.Errorf("M3.6 unavailable-banner: missing JS marker %q", m)
		}
	}

	// Neutral-palette assertion (design §7c, binding): the
	// M3.6 CSS rules must NOT pull --rose* / --warn* / "red"
	// tokens for the unavailable states. We scan styles.css
	// for the M3.6 selectors' rule blocks; CSS comments are
	// stripped first because the M3.6 section's documentation
	// block legitimately mentions the banned tokens by name
	// (e.g. "no --rose*, no --warn*") — the rule is about
	// actual selector/property usage, not commentary.
	css := fetchEmbed(t, "/styles.css")
	// Strip /* ... */ blocks from the WHOLE file first (CSS has no
	// line-comments), THEN slice the M3.6 section. Doing it in
	// this order ensures the M3.6 doc comment — which legitimately
	// mentions --rose / --warn / "red" by name to document what
	// NOT to use — is removed cleanly. Slicing first would leave
	// a half-comment that the regex couldn't match.
	//
	// M5.1 slice F fix-up: the original scan ran from the M3.6
	// banner selector to end-of-file. That worked when M3.6
	// shipped in isolation, but the M4 design refresh
	// (commit 2dbbb0b) introduced rose-* palette tokens later in
	// the same stylesheet for legitimate use (kudos redacted
	// state, invite "send failed" indicator). Those uses are
	// out of scope for the M3.6 §7c rule — the rule binds the
	// M3.6 selectors specifically. We bound the scan to the
	// M3.6 block (from the banner selector to the start of the
	// next "/* ---- " section header).
	commentRe := regexp.MustCompile(`(?s)/\*.*?\*/`)
	cssStripped := commentRe.ReplaceAllString(css, "")
	m36Start := strings.Index(cssStripped, ".meeting-detail__unavailable-banner")
	if m36Start < 0 {
		t.Fatal("M3.6 CSS section not found in styles.css (after comment strip)")
	}
	m36Slice := cssStripped[m36Start:]
	// Bound the scan to the M3.6 block. The next non-M3.6
	// selector in the live stylesheet is the M3.4.1 Stage 3
	// transcript-panel block (`.meeting-detail__transcript`).
	// Slicing up to that anchor keeps the scan over JUST the
	// M3.6 unavailable-state rules — without this, an M4-era
	// rose-palette token later in the file would false-positive
	// the §7c assertion.
	if next := strings.Index(m36Slice, ".meeting-detail__transcript"); next > 0 {
		m36Slice = m36Slice[:next]
	} else {
		t.Fatal("M5.1 slice F: rose-tripwire bound anchor `.meeting-detail__transcript` missing; the M3.6 scan would run to EOF")
	}
	m36Stripped := m36Slice
	bannedTokens := []string{
		"--rose",
		"--warn",
	}
	for _, bad := range bannedTokens {
		if strings.Contains(m36Stripped, bad) {
			t.Errorf("M3.6 §7c neutral-palette: M3.6 CSS contains %q (binding: no --rose*, no --warn*)", bad)
		}
	}
	// "red" is a whole-word scan (we don't want to false-positive
	// on "border-radius" or similar). Same case-insensitive
	// pattern as the M3.4.1 banned-vocabulary tripwire.
	if regexp.MustCompile(`(?i)\bred\b`).MatchString(m36Stripped) {
		t.Errorf("M3.6 §7c neutral-palette: M3.6 CSS contains 'red' as a standalone word (binding: no red palette)")
	}
}

// TestMeetingDetailPage_BannedVocabulary (M3.4.1 §5d.ii tripwire):
// the served /index.html + /app.js carry NONE of the banned-
// vocabulary words the design forbids in product copy on the
// lead-prep panel (negatives, performance, risk, sentiment, score,
// ranking, evaluation).
//
// The lead-prep panel itself doesn't ship until Stage 4, but the
// tripwire fires at the static-file level now so a Stage 2/3
// refactor cannot quietly introduce one of these words on the
// page chrome before Stage 4 lands.
//
// The negating-copy exemption: the M3.3 pulse tripwire's
// Amendment-4 doc comment block AND any explicit-forbidden-copy
// passages must be stripped before the scan. The M3.4.1 design
// banned-vocabulary list is not currently documented in any
// served file, so no stripping is required for THIS test — if
// a future commit adds a doc comment that mentions the banned
// words, this strip list needs to grow.
func TestMeetingDetailPage_BannedVocabulary(t *testing.T) {
	html := fetchEmbed(t, "/")
	js := fetchEmbed(t, "/app.js")

	// Each banned word as a whole-word case-insensitive regex —
	// avoids false positives from substrings (e.g. "score" inside
	// "scoreboard" if such a word ever appeared in unrelated copy).
	banned := []string{
		"negatives",
		"performance",
		"risk",
		"sentiment",
		"score",
		"ranking",
		"evaluation",
	}

	// Negating-copy strips. Several pre-existing surfaces (the
	// M3.2 Pulse Amendment-4 documentation block, the M3.3 pulse
	// section's negating-pill copy) legitimately mention the
	// banned words to DOCUMENT their absence. Strip those before
	// scanning. The rule the tripwire enforces is about actual
	// product copy on the lead-prep panel (Stage 4); negating
	// copy that says "we don't show X" is fine in HTML/JS
	// because it's the dashboard's promise, not its surface.
	htmlStripped := html
	for _, neg := range []string{
		// M3.2 / M3.3 pulse comment in index.html:
		`No score / sentiment / risk surface — the section is the`,
		`"how is this contractor feeling over time?" loop, not a`,
		`performance evaluation. -->`,
		// M3.2 negating pill copy:
		`title="Contractor-submitted feedback. Descriptive metrics only — no scoring or risk labels."`,
		// M3.2 free-text caveat (negates the "feedback is risk" framing):
		`flagged as risk.`,
		// M3.4.1 Stage 2 design comment block in index.html
		// (above the summary section; lists the banned tokens
		// by name to document their exclusion):
		`with a provenance label on each. NO sentiment / score /`,
		`risk / ranking / performance fields under any name —`,
		`banned by M3.4.1 §5d.ii. -->`,
		// M3.4.1 Stage 4 lead-prep section comment in index.html
		// (lists the banned tokens by name to document exclusion
		// — same shape as the Stage 2 strip above):
		`1:1 prompts. NO sentiment / score / risk / ranking /`,
		`performance / evaluation / negatives fields under any`,
		`name — banned by M3.4.1 §5d.ii, enforced by the`,
	} {
		htmlStripped = strings.ReplaceAll(htmlStripped, neg, "")
	}
	jsStripped := js
	for _, neg := range []string{
		// M3.2 Amendment-4 doc comment block in app.js:
		`// Descriptive-only metrics per Amendment 4 — no score / sentiment /`,
		`// risk / benchmark surface. The renderer is intentionally a`,
		`// numbers-and-text affair; if a future change adds a colour-banded`,
		`// "health" pill here, that's the regression to catch in code review.`,
		// M3.2 contractor-feedback comment (M3.2 negating reminder):
		`// data, not performance data (M3.2 Amendment), but it IS still`,
		// M3.4.1 Stage 2 negating-copy block in app.js (the comment
		// above renderSummaryPanel that documents the forbidden
		// label set by name — same shape as M3.2 Amendment-4):
		`// Forbidden surface (M3.4.1 §5d.ii, binding): no sentiment,`,
		`// score, risk, ranking, performance, evaluation field labels`,
		`// — not in the JSON, not in the rendered DOM, not in any`,
		`// derived UI string. The API response is shape-controlled by`,
		`// meetingSummaryResponse; this JS code renders exactly the`,
		`// five Fireflies-native fields and nothing else.`,
		// M3.4.1 Stage 4 negating-copy block in app.js (the
		// comment above LEAD_PREP_LOCKED_LABELS and inside
		// renderLeadPrepPanel that documents the forbidden
		// label set by name — same shape as Stage 2):
		`// Locked-label contract (M3.4.1 §5d.i, binding): the six section`,
		`// titles below are the ONLY labels rendered. No client-side`,
		`// remapping, no derived scoring labels, no summary roll-ups, no`,
		`// sentiment/risk/ranking surfaces. Adding a label here without`,
		`// matching the service-side LeadPrepLockedLabels is a Rule Zero`,
		`// violation; the tripwire test asserts the label list is`,
		`// EXACTLY these six in this order.`,
		`// Forbidden surface: this function NEVER derives or computes`,
		`// any score / sentiment / risk / ranking / performance signal.`,
		`// The label list comes from LEAD_PREP_LOCKED_LABELS (frozen);`,
		`// the static-file tripwire test asserts the constant is`,
		`// EXACTLY the six service-layer labels.`,
	} {
		jsStripped = strings.ReplaceAll(jsStripped, neg, "")
	}

	for _, word := range banned {
		re := regexp.MustCompile(`(?i)\b` + word + `\b`)
		if re.MatchString(htmlStripped) {
			t.Errorf("M3.4.1 §5d.ii banned vocabulary: /index.html contains %q (forbidden in product copy)", word)
		}
		if re.MatchString(jsStripped) {
			t.Errorf("M3.4.1 §5d.ii banned vocabulary: /app.js contains %q (forbidden in product copy)", word)
		}
	}
}

// TestPulseSection_NoForbiddenKeys (M3.3 tripwire): the served
// /index.html + /app.js carry no forbidden metric keys / labels.
// Mirrors the M3.2a Amendment-4 tripwire at the static-file level
// so a future commit that introduces e.g. `healthScore` as a JS
// field or a UI label fails here without needing the full E2E
// chain.
//
// The Amendment-4 doc comment in app.js IS allowed — that's the
// negating copy. We strip it before scanning.
func TestPulseSection_NoForbiddenKeys(t *testing.T) {
	html := fetchEmbed(t, "/")
	js := fetchEmbed(t, "/app.js")

	forbidden := []string{
		"healthScore", "health_score",
		"sentimentLabel", "sentiment_label",
		"riskTag", "risk_tag",
		"performanceLabel", "performance_label",
		"percentile",
		"cohortAverage", "cohort_average",
		"teamAverage", "team_average",
		"trendingDown", "trending_down",
		"benchmarkScore", "benchmark_score",
	}

	// HTML: scan the WHOLE document. There's no negating-copy
	// exception expected here.
	for _, bad := range forbidden {
		if strings.Contains(html, bad) {
			t.Errorf("M3.3 pulse invariant: /index.html contains forbidden token %q", bad)
		}
	}

	// JS: strip the explicit Amendment-4 doc-comment block before
	// scanning. That block reads like the forbidden list because
	// it's documenting their forbidden-ness; an actual surface
	// would land outside the comment.
	jsStripped := js
	for _, neg := range []string{
		`// Descriptive-only metrics per Amendment 4 — no score / sentiment /`,
		`// risk / benchmark surface. The renderer is intentionally a`,
		`// numbers-and-text affair; if a future change adds a colour-banded`,
		`// "health" pill here, that's the regression to catch in code review.`,
	} {
		jsStripped = strings.ReplaceAll(jsStripped, neg, "")
	}
	for _, bad := range forbidden {
		if strings.Contains(jsStripped, bad) {
			t.Errorf("M3.3 pulse invariant: /app.js contains forbidden token %q (Amendment-4 doc comment stripped)", bad)
		}
	}
}

// TestComposer_NoCitationControls (M3.3 tripwire): the composer's
// served markup contains no control whose id / name implies a
// pulse-to-note or note-to-note citation. The composer's ONLY
// attach affordance is the existing M2.3 source attachment, which
// is opened from the per-note "+ Add source" button on the
// timeline — not from inside the composer panel.
//
// The composer's M3.3 contextual reminders panel is allowed and
// expected (it's a read-only chip surface). But it must NOT
// expose anything that looks like:
//
//   * <button>Attach this pulse</button>
//   * <input name="pulse-response-id">
//   * <a href="...">Cite note X</a>
//   * Any control with class / id matching cite-*, attach-pulse,
//     link-meeting, pulse-response-id, etc.
//
// Removing the M3.3 panel must not change any data the system
// collects.
func TestComposer_NoCitationControls(t *testing.T) {
	html := fetchEmbed(t, "/")

	// Slice the composer section.
	start := strings.Index(html, `id="composer"`)
	if start < 0 {
		t.Fatal("composer section not found")
	}
	// The composer is the last section before </article>; slice
	// to the closing </section> at the end of the composer.
	end := strings.Index(html[start:], `</section>`)
	if end < 0 {
		t.Fatal("composer </section> close not found")
	}
	composer := html[start : start+end]

	// Forbidden id/name fragments — anything that would imply a
	// citation/attach affordance for pulses or other notes.
	forbidden := []string{
		`cite-pulse`,
		`cite-note`,
		`citation-pulse`,
		`citation-note`,
		`attach-pulse`,
		`attach-note`,
		`link-meeting`,
		`link-pulse`,
		`pulse-response-id`,
		`pulseResponseId`,
		`pulse_response_id`,
		`note-reference-id`,
		`note_reference_id`,
	}
	for _, bad := range forbidden {
		if strings.Contains(composer, bad) {
			t.Errorf("M3.3 composer invariant: composer markup contains forbidden citation token %q", bad)
		}
	}

	// Sanity: the composer DOES still have the existing M1
	// correction affordance + the M3.3 read-only context panel.
	for _, expected := range []string{
		`id="composer-body"`,
		`id="composer-correction"`,
		`id="composer-context"`,
		`Context (read-only)`,
	} {
		if !strings.Contains(composer, expected) {
			t.Errorf("M3.3 composer invariant: expected %q in composer markup", expected)
		}
	}

	// Sanity: no button inside the composer references "Attach" or
	// "Cite" anything (the M2.3 attach is on the timeline, not
	// inside the composer). We allow the "Clear" correction button
	// + the existing "Save note" submit button.
	buttonRe := regexp.MustCompile(`<button[^>]*>([^<]*)</button>`)
	for _, m := range buttonRe.FindAllStringSubmatch(composer, -1) {
		label := strings.ToLower(strings.TrimSpace(m[1]))
		if strings.Contains(label, "attach") || strings.Contains(label, "cite") || strings.Contains(label, "link") {
			t.Errorf("M3.3 composer invariant: composer contains attach/cite/link button %q", m[0])
		}
	}
}

// TestMeetingDetailPage_NoFutureSliceCopy (M3.4.1 Stage 4 follow-
// up tripwire): the meeting-detail gate-status footer copy
// described Stages 2-4 as "will appear here in a future slice"
// while the slices were still posture-blocked. Now that all four
// stages have shipped, that phrase is a trust problem: the page
// says "future slice" while the panels above it are live.
//
// This tripwire forbids the legacy phrasing from appearing in
// either the served HTML or the served JS. The replacement copy
// (set by app.js per gateStatus) describes the CURRENT state of
// which panels are live; if a future refactor accidentally
// reintroduces the old copy, this test fails.
//
// Whole-phrase match — substrings of unrelated copy (e.g. "in a
// future hardening slice" inside a code comment) would false-
// positive a naive scan. The phrase is specific to the footer.
func TestMeetingDetailPage_NoFutureSliceCopy(t *testing.T) {
	for _, path := range []string{"/", "/app.js"} {
		body := fetchEmbed(t, path)
		for _, forbidden := range []string{
			"will appear here in a future slice",
			"appear here in a future slice",
		} {
			if strings.Contains(body, forbidden) {
				t.Errorf("M3.4.1 follow-up: %s contains legacy gate-status footer copy %q — the panels are live, so the copy must describe the current state, not a roadmap",
					path, forbidden)
			}
		}
	}
}

// TestMeetingDetailPage_LeadPrepEmptyStates (M3.4.1 follow-up
// tripwire): asserts the two distinct empty-state branches —
// thin transcript vs valid-but-empty artifact — are present in
// the served HTML + the JS-side classification constant + the
// JS code paths that consume them. Also forbids the legacy
// ambiguous copy "The lead prep returned no items for this
// meeting." that the renamed states replaced.
//
// Why this matters: the smoke test surfaced two real failure
// modes that the prior single-message empty path collapsed into
// "model returned nothing." Distinguishing them is the
// difference between "you can't generate from this meeting" and
// "the row is on disk; retrying is free for 7 days."
func TestMeetingDetailPage_LeadPrepEmptyStates(t *testing.T) {
	html := fetchEmbed(t, "/")
	js := fetchEmbed(t, "/app.js")

	// HTML DOM hooks for the three new paragraphs. wireLeadPrepPanel
	// shows / hides these per-render; their existence in the
	// static markup is the load-bearing contract.
	for _, m := range []string{
		`id="meeting-detail-lead-prep-progress-hint"`,
		`id="meeting-detail-lead-prep-empty-thin"`,
		`id="meeting-detail-lead-prep-empty-valid"`,
	} {
		if !strings.Contains(html, m) {
			t.Errorf("M3.4.1 follow-up: missing DOM hook %q in /index.html", m)
		}
	}

	// JS-side constant + the user-visible copy fragments. The
	// constant is the single source of truth for the thin-floor;
	// the copy fragments are the user-facing surface.
	for _, m := range []string{
		`const LEAD_PREP_THIN_SENTENCE_FLOOR = 20`,
		`Not enough transcript to anchor a prep.`,
		`No items surfaced from this meeting.`,
		`The empty draft is kept for 7 days`,
	} {
		if !strings.Contains(js+html, m) {
			t.Errorf("M3.4.1 follow-up: missing required string %q in /app.js or /index.html", m)
		}
	}

	// The legacy ambiguous empty copy must be gone. Two empty
	// states REPLACE the old single line — finding the old line
	// means the new branches got short-circuited or the old code
	// snuck back in via a merge.
	for _, forbidden := range []string{
		`The lead prep returned no items for this meeting.`,
	} {
		for _, path := range []string{"/", "/app.js"} {
			body := fetchEmbed(t, path)
			if strings.Contains(body, forbidden) {
				t.Errorf("M3.4.1 follow-up: %s still contains legacy empty-state copy %q — the new thin/valid branches should be in place instead",
					path, forbidden)
			}
		}
	}
}

// TestMeetingDetailPage_LeadPrepProgressTimer (M3.4.1 follow-up
// tripwire): asserts the long-generation progress affordances
// are wired in the served JS — the elapsed-time button text, the
// 30s / 90s / 240s hint thresholds, and the interval cleanup on
// both completion AND page unload.
//
// The interval-cleanup checks are the load-bearing part. A
// regression that forgets `clearInterval` would leak a 1Hz
// timer against a detached DOM every time a lead navigates away
// during generation. The pagehide listener guarantees cleanup
// even on tab close / bfcache suspend.
func TestMeetingDetailPage_LeadPrepProgressTimer(t *testing.T) {
	js := fetchEmbed(t, "/app.js")

	for _, m := range []string{
		// Button text shape — elapsed timer with m:ss formatting.
		`'Generating lead prep… 0:00'`,
		`'Generating lead prep… '`,
		// The three progress-hint copy constants.
		`Still working. Lead prep can take 1–3 minutes for longer transcripts.`,
		`Still working. You can leave this page and come back; the draft will appear here if generation completes.`,
		`Still working. If you refresh later, any completed draft will load from the saved review.`,
		// 1Hz interval + the cleanup contract. Both clearInterval
		// AND the pagehide listener+removal must be present so the
		// timer can't leak on success, failure, OR tab close.
		`setInterval(tick, 1000)`,
		`clearInterval(handle.intervalId)`,
		`window.addEventListener('pagehide', cleanup)`,
		`window.removeEventListener('pagehide', handle.cleanup)`,
		// Generation control: start + stop helpers must both
		// exist; the start helper returns the handle the stop
		// helper consumes in the finally block.
		`function startLeadPrepProgress(`,
		`function stopLeadPrepProgress(`,
		`stopLeadPrepProgress(clock)`,
	} {
		if !strings.Contains(js, m) {
			t.Errorf("M3.4.1 follow-up: /app.js missing required progress-timer marker %q", m)
		}
	}
}

// TestMeetingDetailPage_LeadPrepEvidenceVerify (M3.4.2 tripwire):
// asserts the "Verify in transcript" per-evidence affordance is
// wired in the served JS — the verify-button class on each
// rendered evidence row, the data-start-time-sec attribute on
// transcript sentences, the auto-load path that triggers the
// transcript Load button if it hasn't been clicked, the scroll-
// to + highlight flow, and the highlight-class lifetime.
//
// Why this matters: the server-side anchor verifier
// (VerifyLeadPrepEvidenceAnchors) is the load-bearing guard
// against hallucinated quotes. The UI verify button is the
// trust-restoring affordance that lets a lead spot-check the
// surfaced quotes. A regression that drops the button silently
// reduces the trust signal even if the server-side guard still
// fires.
func TestMeetingDetailPage_LeadPrepEvidenceVerify(t *testing.T) {
	js := fetchEmbed(t, "/app.js")

	for _, m := range []string{
		// The verify button's class + label + the per-evidence
		// click handler.
		`'meeting-detail__lead-prep-evidence-verify'`,
		`'Verify in transcript'`,
		`function verifyEvidenceInTranscript(`,
		// data-start-time-sec attribute is set on both the
		// rendered transcript sentence AND the verify button.
		// The button reads it via setAttribute; the transcript
		// sentence carries the same attribute so the verifier
		// can find it by attribute lookup.
		`'data-start-time-sec'`,
		// Auto-load path: if the transcript list is empty,
		// click the existing Load button.
		`document.getElementById('meeting-detail-transcript-load')`,
		// Window constant matches the server-side ±5s tolerance.
		`const LEAD_PREP_VERIFY_WINDOW_SECONDS = 5.0`,
		// Highlight class + lifetime.
		`'meeting-detail__transcript-sentence--verified'`,
		`const LEAD_PREP_VERIFY_HIGHLIGHT_MS = 3000`,
		// scrollIntoView with smooth + center — the
		// affordance the lead actually sees as motion.
		`scrollIntoView({behavior: 'smooth', block: 'center'})`,
	} {
		if !strings.Contains(js, m) {
			t.Errorf("M3.4.2: /app.js missing required verify-button marker %q", m)
		}
	}
}

// TestM4Clients_StaticFiles (M4.3 commit C+D+E+F tripwire): pins
// the Clients-tab surfaces in the served static files. Asserts:
//
//   - Lead-only UI from C+D: list / client detail / event detail
//     panes, inline compose-offer form, A11 plan-helper copy,
//     A6 server-side total label, Send button (D), OFFER_FROZEN
//     literal (D).
//   - Lead-side assignments block from E: list element + Assign
//     button on event detail.
//   - Contractor-only UI from E: contractor Clients view + the
//     read-only event-detail pane.
//   - Lead-side ledger + invoice-helper card from F: ledger form,
//     append button, invoice-helper section + source label.
//
// Negative pins still hold the line on offer accept/decline
// transitions (out of M4.3 scope as currently sliced) and on
// any contractor-side append affordance.
func TestM4Clients_StaticFiles(t *testing.T) {
	html := fetchEmbed(t, "/")
	js := fetchEmbed(t, "/app.js")

	for _, m := range []string{
		// DOM hooks the JS renderer drives.
		`id="clients-view"`,
		`id="clients-list-pane"`,
		`id="client-detail-pane"`,
		`id="event-detail-pane"`,
		`id="clients-new-form"`,
		`id="client-new-event-form"`,
		`id="event-compose-offer-form"`,
		`id="offer-total-preview"`,
		`id="sidebar-m4-nav"`,
		// A11 plan-helper copy — exact strings, pinned by tripwire.
		`Client pays Offsite upfront for the event; Offsite covers approved event expenses.`,
		`Concierge plans bill the client for the per-person concierge fee only. Event expenses are not part of this total.`,
		// A6 binding — the compose form's preview label tells the
		// lead the persisted total comes from the server.
		`server-side authoritative`,
		// Commit E — lead-side assignments block.
		`id="event-detail-assignments"`,
		`id="event-detail-assignments-list"`,
		`id="event-detail-assign-btn"`,
		// Commit E — contractor surface (read-only).
		`id="contractor-clients-view"`,
		`id="contractor-clients-list-pane"`,
		`id="contractor-event-detail-pane"`,
		// Commit F — lead-side invoice helper + ledger.
		`id="event-detail-invoice"`,
		`id="event-detail-invoice-projected"`,
		`id="event-detail-invoice-delta"`,
		`id="event-detail-ledger"`,
		`id="event-detail-ledger-list"`,
		`id="event-detail-ledger-form"`,
		`id="event-detail-ledger-append-btn"`,
		`data-ledger-append-btn="1"`,
	} {
		if !strings.Contains(html, m) {
			t.Errorf("M4.3 commit C+D+E+F: /index.html missing required marker %q", m)
		}
	}

	for _, m := range []string{
		// Route parsers + view renderer.
		`function clientsRouteParams(`,
		`function renderClientsView(`,
		`function renderClientsListPane()`,
		`function renderClientDetailPane(`,
		`function renderEventDetailPane(`,
		// Wire-up helpers for the three inline forms.
		`function wireNewClientForm()`,
		`function wireNewEventForm(`,
		`function wireComposeOfferForm(`,
		// Plan-label helper enforces A11 copy strings.
		`function clientsPlanLabel(`,
		`'Concierge Plus'`,
		// Money formatter takes cents (no float in storage / wire).
		`function clientsFormatMoneyCents(`,
		// Commit D — Send action on draft offer cards.
		`function sendOfferAction(`,
		`event-detail__offer-send-btn`,
		`OFFER_FROZEN`,
		// Commit E — lead-side assignments wiring.
		`function renderEventAssignments(`,
		`function assignContractorAction(`,
		// Commit E — contractor surface renderers.
		`function contractorClientsRouteParams(`,
		`function renderContractorClientsTab(`,
		`function renderContractorClientsListPane(`,
		`function renderContractorEventDetailPane(`,
		// Commit F — ledger + invoice helper renderers + the
		// append-entry action handler.
		`function renderEventLedger(`,
		`function renderInvoiceHelperCard(`,
		`function appendLedgerEntryAction(`,
		`function ledgerFieldLabel(`,
	} {
		if !strings.Contains(js, m) {
			t.Errorf("M4.3 commit C+D+E+F: /app.js missing required marker %q", m)
		}
	}

	// Negative: out-of-scope affordances must NOT be in C/D/E/F.
	// Catches a half-merged commit where a future slice's UI
	// leaks back into this one.
	for _, m := range []string{
		// No offer accept/decline buttons — post-D state
		// transitions are out of M4.3 scope as currently
		// sliced; only Send is in D.
		`offer-accept-btn`,
		`offer-decline-btn`,
	} {
		if strings.Contains(js+html, m) {
			t.Errorf("M4.3 commit C+D+E+F: out-of-scope marker %q present (post-D transitions not in scope)", m)
		}
	}
}

// TestM4Profiles_StaticFiles (M4.2 slice D tripwire): pins
// the M4.2 surface in the served static files. Asserts:
//
//   * Contractor dashboard root view + its three cards (My
//     Profile, My Clients, Team-placeholder).
//   * Profile editor view + every M4.2-A9 form field + the
//     `phone_visible_to_lead` checkbox + the save button.
//   * Generated-avatar helper present in the JS.
//   * Old lead-shell placeholder ("Select a contractor to
//     view their coaching record.") is NOT routed for
//     contractors — the routeByRole branch sends them to
//     renderContractorDashboardRoot instead. We can't test
//     the runtime path here, but we DO assert that the new
//     renderer exists.
//
// Negative pins: forbidden tokens (DISC, compensation,
// performance, salary, rating, score) anywhere in the
// served HTML or JS. These are the A9 / A12 anti-leak
// pins — if a future feature adds them to the profile
// surface, the test must be updated explicitly AND the
// design doc must be amended.
//
// Slice D scope: still no lead read-only profile view; the
// lead bio surface lands in slice E.
func TestM4Profiles_StaticFiles(t *testing.T) {
	html := fetchEmbed(t, "/")
	js := fetchEmbed(t, "/app.js")

	for _, m := range []string{
		// Contractor dashboard root DOM hooks.
		`id="contractor-root-view"`,
		`id="contractor-root-profile-card"`,
		`id="contractor-root-clients-card"`,
		`id="contractor-root-clients-empty"`,
		`id="contractor-root-team-card"`,
		`id="contractor-root-avatar"`,
		`id="contractor-root-profile-link"`,
		// Profile editor DOM hooks — every A9 field present.
		`id="profile-editor-view"`,
		`id="profile-editor-form"`,
		`id="profile-editor-photo-url"`,
		`id="profile-editor-position-title"`,
		`id="profile-editor-hometown"`,
		`id="profile-editor-current-location"`,
		`id="profile-editor-timezone"`,
		`id="profile-editor-hire-date"`,
		`id="profile-editor-about-me"`,
		`id="profile-editor-phone"`,
		`id="profile-editor-phone-visible-to-lead"`,
		`id="profile-editor-save"`,
		`data-profile-save-btn="1"`,
		// A4 binding: the phone-visible-to-lead control is
		// surfaced AND the help text mentions the team-roster
		// privacy invariant.
		`data-profile-phone-visible-to-lead="1"`,
		`Let my lead see my phone number`,
	} {
		if !strings.Contains(html, m) {
			t.Errorf("M4.2 slice D: /index.html missing required marker %q", m)
		}
	}

	for _, m := range []string{
		// Renderers.
		`function renderContractorDashboardRoot(`,
		`function renderProfileEditorView(`,
		`function generatedAvatar(`,
		`function paintAvatar(`,
		`function collectProfileFields(`,
		`function wireProfileEditorSave(`,
		// Route parser.
		`PROFILE_EDITOR_PATH_RE`,
	} {
		if !strings.Contains(js, m) {
			t.Errorf("M4.2 slice D: /app.js missing required marker %q", m)
		}
	}

	// Negative: forbidden M4.2 tokens. The A9 binding lists
	// DISC, compensation, performance, manager-edits as
	// explicitly NOT-in-scope. If any of these surface in
	// the rendered HTML/JS, the test fails and the feature
	// must be amended.
	//
	// We tokenise the haystack to plain words so a benign
	// "performance" inside a CSS animation comment doesn't
	// trip the pin. Use word-boundary substring search.
	//
	// Note: this test inspects the SERVED static files, not
	// the source under internal/. A comment in app.js that
	// says "no performance/sentiment vocabulary" is allowed
	// IF the M4.2 surface doesn't render it. We accept that
	// false-positive risk on first land; if a benign comment
	// trips the pin later, we'll strip comments before
	// scanning.
	haystack := strings.ToLower(html + "\n" + js)
	for _, badWord := range []string{
		"disc assessment",
		"compensation",
		"salary",
		"hourly rate",
		"performance rating",
		"performance score",
		"risk score",
	} {
		if strings.Contains(haystack, strings.ToLower(badWord)) {
			t.Errorf("M4.2 A9 anti-leak: forbidden token %q present in served static files", badWord)
		}
	}

	// The OLD contractor-on-/dashboard lead-shell placeholder
	// MUST NOT have a path for contractor actors. We can't
	// assert runtime routing from a static-files test, but we
	// can assert that the routeByRole code branches on
	// role==='contractor' to the new root renderer — slice D's
	// load-bearing change.
	if !strings.Contains(js, "role === 'contractor'") {
		t.Errorf("M4.2 slice D: routeByRole missing contractor-root branch (M4.3 followup #7 fix)")
	}
	if !strings.Contains(js, `renderContractorDashboardRoot()`) {
		t.Errorf("M4.2 slice D: routeByRole must call renderContractorDashboardRoot for contractor actors")
	}

	// Subtree-isolated check: the contractor-root view + the
	// profile-editor view must NOT contain the lead-shell
	// placeholder copy "Select a contractor to view their
	// coaching record." The placeholder still lives in
	// <main id="layout"> (used by leads) but it should never
	// appear in the contractor-facing main blocks.
	contractorRoot := extractMainSubtree(t, html, `<main class="contractor-root"`, "contractor-root")
	if strings.Contains(contractorRoot, "Select a contractor to view their coaching record") {
		t.Errorf("M4.2 slice D: contractor-root subtree leaked the lead-shell placeholder (M4.3 followup #7 regression)")
	}
	profileEditor := extractMainSubtree(t, html, `<main class="profile-editor"`, "profile-editor")
	if strings.Contains(profileEditor, "Select a contractor to view their coaching record") {
		t.Errorf("M4.2 slice D: profile-editor subtree leaked the lead-shell placeholder")
	}

	// Slice E now ships the lead-side bio view. The forward-
	// scope tripwire that lived here as "renderLeadProfileView
	// MUST NOT appear" is now replaced by the inverse pin in
	// TestM4Profiles_StaticFiles_LeadBioView below — the
	// canonical slice-E renderer is renderLeadBioView (the
	// naming the implementation actually used). When slice E
	// lands the bio view, both markers are positive pins
	// there; this slice-D test no longer needs to forbid
	// them.
}

// TestM4Profiles_StaticFiles_LeadBioView (M4.2 slice E
// tripwire): pins the lead-facing read-only bio view + the
// Bio link from the coaching profile header. Asserts:
//
//   * The lead-bio main view + its meta cells + about
//     section + empty-state copy + read-only note are
//     present in the served HTML.
//   * The Bio link element in the coaching profile header
//     is present with the canonical data-attr hook.
//   * The slice-E renderer (renderLeadBioView), the route
//     regex (LEAD_BIO_PATH_RE), the route parser
//     (leadBioRouteParams), and the cell helpers
//     (setLeadBioField, setLeadBioMeta) are present in
//     /app.js.
//
// Negative pins:
//   * Lead bio view contains zero <form>, <input>,
//     <textarea>, <select>, save / discard buttons.
//   * No phoneVisibleToLead string in the lead-bio view
//     subtree (the projection drops the boolean entirely
//     before the wire reaches the lead; the UI shouldn't
//     reference it).
//   * Same A9 anti-leak pins from slice D still hold (no
//     DISC, no compensation/performance/salary/rating/
//     score tokens in the lead-bio surface).
func TestM4Profiles_StaticFiles_LeadBioView(t *testing.T) {
	html := fetchEmbed(t, "/")
	js := fetchEmbed(t, "/app.js")

	for _, m := range []string{
		// Lead bio view DOM hooks.
		`id="lead-bio-view"`,
		`id="lead-bio-avatar"`,
		`id="lead-bio-name"`,
		`id="lead-bio-role"`,
		`id="lead-bio-position-title"`,
		`id="lead-bio-current-location"`,
		`id="lead-bio-hometown"`,
		`id="lead-bio-timezone"`,
		`id="lead-bio-hire-date"`,
		`id="lead-bio-lead-name"`,
		`id="lead-bio-phone"`,
		`id="lead-bio-about-me"`,
		`id="lead-bio-empty"`,
		`Read-only. The contractor authors and updates this page themselves.`,
		// Bio link in the coaching profile header.
		`id="profile-bio-link"`,
		`data-profile-bio-link="1"`,
		`View bio →`,
	} {
		if !strings.Contains(html, m) {
			t.Errorf("M4.2 slice E: /index.html missing required marker %q", m)
		}
	}

	for _, m := range []string{
		`LEAD_BIO_PATH_RE`,
		`function leadBioRouteParams(`,
		`function renderLeadBioView(`,
		`function setLeadBioField(`,
		`function setLeadBioMeta(`,
		// The Bio link href wiring (in renderProfile).
		`/dashboard/contractors/`,
	} {
		if !strings.Contains(js, m) {
			t.Errorf("M4.2 slice E: /app.js missing required marker %q", m)
		}
	}

	// Negative: the lead-bio view must be read-only. We
	// extract the substring between <main id="lead-bio-view">
	// and the next </main> and scan THAT subtree for any
	// edit-affordance markers. Forbidden in the lead-bio
	// subtree:
	//   * <form, <input, <textarea, <select tags
	//   * save / discard buttons
	//   * phoneVisibleToLead reference (projection drops the
	//     bool; the lead UI should never read it).
	start := strings.Index(html, `<main class="lead-bio"`)
	end := -1
	if start >= 0 {
		// Find the closing </main> for THIS view. The next
		// </main> after start is ours since views don't nest.
		rel := strings.Index(html[start:], `</main>`)
		if rel >= 0 {
			end = start + rel + len(`</main>`)
		}
	}
	if start < 0 || end < 0 {
		t.Fatal("could not isolate lead-bio subtree in /index.html")
	}
	subtree := html[start:end]
	for _, m := range []string{
		"<form",
		"<input",
		"<textarea",
		"<select",
		"profile-editor-save",
		"profile-editor-cancel",
		"phoneVisibleToLead",
		"phone_visible_to_lead",
	} {
		if strings.Contains(subtree, m) {
			t.Errorf("M4.2 slice E: lead-bio subtree contains forbidden marker %q (read-only contract)", m)
		}
	}

	// A9 anti-leak (still): DISC / compensation / performance
	// / etc. tokens must not appear in the lead-bio subtree.
	// Tokenised lowercase scan as in TestM4Profiles_StaticFiles.
	lowerSub := strings.ToLower(subtree)
	for _, badWord := range []string{
		"disc assessment",
		"compensation",
		"salary",
		"hourly rate",
		"performance rating",
		"performance score",
		"risk score",
	} {
		if strings.Contains(lowerSub, strings.ToLower(badWord)) {
			t.Errorf("M4.2 A9 anti-leak: forbidden token %q in lead-bio subtree", badWord)
		}
	}
}

// extractMainSubtree pulls the substring from `<main ...>` to
// the next `</main>` matching the open tag prefix. Used by the
// M4.2 subtree-isolated tripwires so a positive marker in one
// view (e.g. the lead-shell placeholder in #layout) doesn't
// leak into another view's assertion.
//
// Views don't nest in the served HTML (each is a sibling
// under <body>), so the first </main> after the open tag is
// always this view's close tag. The `label` arg is just for
// the t.Fatal message.
func extractMainSubtree(t *testing.T, html, openTag, label string) string {
	t.Helper()
	start := strings.Index(html, openTag)
	if start < 0 {
		t.Fatalf("could not find <main> open tag %q for %s subtree", openTag, label)
	}
	rel := strings.Index(html[start:], "</main>")
	if rel < 0 {
		t.Fatalf("could not find </main> close tag after %s open", label)
	}
	return html[start : start+rel+len("</main>")]
}
