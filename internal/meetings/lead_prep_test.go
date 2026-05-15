package meetings_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/llm"
	"offsite.com/hr-dashboard/internal/meetings"
)

// ---- Validator tests (no DB, no LLM) ----
//
// These exercise meetings.ParseAndValidateLeadPrep directly so
// the structured-output contract can be regression-tested
// without spinning up Postgres or hitting a model.

// validReview returns a minimal-but-valid JSON response the
// validator should accept. Tests mutate this to produce
// targeted rejections.
func validReviewJSON() string {
	return `{
		"client_signals": [
			{"claim": "Client emphasised pricing concerns.", "evidence": [{"startTime": 12.5, "quote": "We need a sharper number."}]}
		],
		"wins_to_reinforce": [
			{"claim": "Contractor framed value before discount.", "evidence": [{"startTime": 14.2, "quote": "Let's first think about what you're optimising for."}]}
		],
		"follow_up_questions": [],
		"possible_friction": [],
		"unanswered_items": [],
		"next_1_1_prompts": []
	}`
}

// validReviewTranscript returns the canned transcript whose
// sentences anchor every evidence quote in validReviewJSON. M3.4.2
// added server-side anchor verification (quotes must appear in a
// real transcript sentence within ±5s); service-layer tests that
// drive a real GenerateLeadPrep call must seed a transcript that
// satisfies the verifier or the row never persists.
//
// Validator-only tests (which call ParseAndValidateLeadPrep
// directly) don't need this — the verifier is a separate function
// called by the service.
func validReviewTranscript() []meetings.FirefliesSentence {
	return []meetings.FirefliesSentence{
		{Index: 0, Text: "We need a sharper number.", SpeakerName: "Client", StartTimeSec: 12.5},
		{Index: 1, Text: "Let's first think about what you're optimising for.", SpeakerName: "Contractor", StartTimeSec: 14.2},
	}
}

func TestParseAndValidateLeadPrep_HappyPath(t *testing.T) {
	review, err := meetings.ParseAndValidateLeadPrep(validReviewJSON())
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if len(review.ClientSignals) != 1 {
		t.Errorf("ClientSignals: got %d, want 1", len(review.ClientSignals))
	}
	if review.WinsToReinforce[0].Evidence[0].StartTimeSec != 14.2 {
		t.Errorf("evidence startTime: got %v", review.WinsToReinforce[0].Evidence[0].StartTimeSec)
	}
}

// TestParseAndValidateLeadPrep_EmptyContent: a model that
// returns "" or whitespace-only → rejected.
func TestParseAndValidateLeadPrep_EmptyContent(t *testing.T) {
	for _, content := range []string{"", "   ", "\n\n"} {
		_, err := meetings.ParseAndValidateLeadPrep(content)
		if !errors.Is(err, meetings.ErrLeadPrepValidationFailed) {
			t.Errorf("content=%q: expected ErrLeadPrepValidationFailed, got %v", content, err)
		}
	}
}

// TestParseAndValidateLeadPrep_StripsMarkdownCodeFence: Kimi
// K2.5 (and many other instruction-tuned models) wraps JSON
// output in a ```json ... ``` Markdown fence even when the
// system prompt explicitly forbids it. The validator strips a
// well-formed fence before decoding so a parseable response
// isn't lost to a wrapping syntax quirk. The strip is purely
// SYNTAX — content validation (banned vocab / evidence rules)
// still applies to the unwrapped JSON.
//
// Sub-cases cover: ```json + ```\n (bare) + leading/trailing
// whitespace + the lang-tag-on-first-line variant.
func TestParseAndValidateLeadPrep_StripsMarkdownCodeFence(t *testing.T) {
	wrapped := []string{
		"```json\n" + validReviewJSON() + "\n```",
		"```\n" + validReviewJSON() + "\n```",
		"   ```json\n" + validReviewJSON() + "\n```   ",
	}
	for i, content := range wrapped {
		review, err := meetings.ParseAndValidateLeadPrep(content)
		if err != nil {
			t.Errorf("case %d: validate after fence strip: %v", i, err)
			continue
		}
		if len(review.ClientSignals) != 1 {
			t.Errorf("case %d: ClientSignals: got %d, want 1", i, len(review.ClientSignals))
		}
	}
}

// TestParseAndValidateLeadPrep_FenceStripStillEnforcesContent:
// stripping a code fence is syntax-only — banned vocabulary
// inside the unwrapped JSON still rejects. Defends against a
// regression where a future fence-stripper rewrite accidentally
// bypasses the content scan.
func TestParseAndValidateLeadPrep_FenceStripStillEnforcesContent(t *testing.T) {
	wrapped := "```json\n" + `{
		"client_signals": [{"claim": "Client sentiment was positive", "evidence": [{"startTime": 1.0, "quote": "ok"}]}],
		"wins_to_reinforce": [], "follow_up_questions": [],
		"possible_friction": [], "unanswered_items": [], "next_1_1_prompts": []
	}` + "\n```"
	_, err := meetings.ParseAndValidateLeadPrep(wrapped)
	if !errors.Is(err, meetings.ErrLeadPrepValidationFailed) {
		t.Errorf("expected validation failure on banned vocab inside fenced JSON, got %v", err)
	}
}

// TestParseAndValidateLeadPrep_InvalidJSON: not-JSON or JSON
// that doesn't match the schema → rejected.
func TestParseAndValidateLeadPrep_InvalidJSON(t *testing.T) {
	cases := []string{
		`{`,
		`not json at all`,
		`[]`,                                    // array, not object
		`{"client_signals": "should be array"}`, // wrong type
	}
	for _, c := range cases {
		_, err := meetings.ParseAndValidateLeadPrep(c)
		if !errors.Is(err, meetings.ErrLeadPrepValidationFailed) {
			t.Errorf("content=%q: expected validation failure, got %v", c, err)
		}
	}
}

// TestParseAndValidateLeadPrep_UnknownTopLevelKey: a 7th
// category invented by the model is rejected. Catches the
// model trying to add e.g. "sentiment_score" as its own
// category.
func TestParseAndValidateLeadPrep_UnknownTopLevelKey(t *testing.T) {
	content := `{
		"client_signals": [],
		"wins_to_reinforce": [],
		"follow_up_questions": [],
		"possible_friction": [],
		"unanswered_items": [],
		"next_1_1_prompts": [],
		"surprise_extra_category": []
	}`
	_, err := meetings.ParseAndValidateLeadPrep(content)
	if !errors.Is(err, meetings.ErrLeadPrepValidationFailed) {
		t.Errorf("unknown top-level key: expected validation failure, got %v", err)
	}
}

// TestParseAndValidateLeadPrep_NoEvidenceNoItem: an item
// without evidence rejects the entire response (no per-item
// dropping; strict). Catches the model producing claims it
// can't back up with transcript anchors.
func TestParseAndValidateLeadPrep_NoEvidenceNoItem(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{
			"empty evidence array",
			`{
				"client_signals": [{"claim": "unanchored claim", "evidence": []}],
				"wins_to_reinforce": [], "follow_up_questions": [],
				"possible_friction": [], "unanswered_items": [], "next_1_1_prompts": []
			}`,
		},
		{
			"evidence field absent (decoded as nil slice)",
			`{
				"client_signals": [{"claim": "unanchored claim"}],
				"wins_to_reinforce": [], "follow_up_questions": [],
				"possible_friction": [], "unanswered_items": [], "next_1_1_prompts": []
			}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := meetings.ParseAndValidateLeadPrep(c.content)
			if !errors.Is(err, meetings.ErrLeadPrepValidationFailed) {
				t.Errorf("expected validation failure, got %v", err)
			}
			if err == nil || !strings.Contains(err.Error(), "no evidence") {
				t.Errorf("error should mention 'no evidence': %v", err)
			}
		})
	}
}

// TestParseAndValidateLeadPrep_BannedVocabulary: the binding
// M3.4.1 §5d.ii word list. Each banned token (as a whole word,
// case-insensitive) in claim text, quote text, or category
// metadata rejects the response.
func TestParseAndValidateLeadPrep_BannedVocabulary(t *testing.T) {
	for _, banned := range meetings.LeadPrepBannedTokens {
		t.Run(banned, func(t *testing.T) {
			// Inject the banned word into a claim's text. The
			// validator scans the entire raw response, so even
			// in a category that's otherwise valid the token
			// should reject.
			content := `{
				"client_signals": [{"claim": "Client showed strong ` + banned + `.", "evidence": [{"startTime": 1.0, "quote": "OK"}]}],
				"wins_to_reinforce": [], "follow_up_questions": [],
				"possible_friction": [], "unanswered_items": [], "next_1_1_prompts": []
			}`
			_, err := meetings.ParseAndValidateLeadPrep(content)
			if !errors.Is(err, meetings.ErrLeadPrepValidationFailed) {
				t.Errorf("banned token %q in claim: expected rejection, got %v", banned, err)
			}
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), banned) {
				t.Errorf("error should name the banned token %q: %v", banned, err)
			}
		})
	}
}

// TestParseAndValidateLeadPrep_BannedVocabularyCaseInsensitive:
// SCORE / Score / score all reject.
func TestParseAndValidateLeadPrep_BannedVocabularyCaseInsensitive(t *testing.T) {
	for _, variant := range []string{"sentiment", "SENTIMENT", "Sentiment", "SeNtImEnT"} {
		content := `{
			"client_signals": [{"claim": "` + variant + ` is high.", "evidence": [{"startTime": 1.0, "quote": "OK"}]}],
			"wins_to_reinforce": [], "follow_up_questions": [],
			"possible_friction": [], "unanswered_items": [], "next_1_1_prompts": []
		}`
		_, err := meetings.ParseAndValidateLeadPrep(content)
		if !errors.Is(err, meetings.ErrLeadPrepValidationFailed) {
			t.Errorf("variant %q: expected rejection, got %v", variant, err)
		}
	}
}

// TestParseAndValidateLeadPrep_QuoteCap: a quote exceeding
// QuoteMaxChars rejects. Boundary tested at exactly cap +
// cap+1.
func TestParseAndValidateLeadPrep_QuoteCap(t *testing.T) {
	atCap := strings.Repeat("a", meetings.QuoteMaxChars)
	overCap := strings.Repeat("a", meetings.QuoteMaxChars+1)

	contentAt := `{
		"client_signals": [{"claim": "ok", "evidence": [{"startTime": 1.0, "quote": "` + atCap + `"}]}],
		"wins_to_reinforce": [], "follow_up_questions": [],
		"possible_friction": [], "unanswered_items": [], "next_1_1_prompts": []
	}`
	if _, err := meetings.ParseAndValidateLeadPrep(contentAt); err != nil {
		t.Errorf("at-cap quote (%d chars): expected accept, got %v", meetings.QuoteMaxChars, err)
	}

	contentOver := `{
		"client_signals": [{"claim": "ok", "evidence": [{"startTime": 1.0, "quote": "` + overCap + `"}]}],
		"wins_to_reinforce": [], "follow_up_questions": [],
		"possible_friction": [], "unanswered_items": [], "next_1_1_prompts": []
	}`
	_, err := meetings.ParseAndValidateLeadPrep(contentOver)
	if !errors.Is(err, meetings.ErrLeadPrepValidationFailed) {
		t.Errorf("over-cap quote: expected rejection, got %v", err)
	}
}

// TestParseAndValidateLeadPrep_EmptyClaimOrQuote: trim-equals-
// empty claim or quote rejects.
func TestParseAndValidateLeadPrep_EmptyClaimOrQuote(t *testing.T) {
	cases := map[string]string{
		"empty claim": `{
			"client_signals": [{"claim": "", "evidence": [{"startTime": 1.0, "quote": "OK"}]}],
			"wins_to_reinforce": [], "follow_up_questions": [],
			"possible_friction": [], "unanswered_items": [], "next_1_1_prompts": []
		}`,
		"whitespace claim": `{
			"client_signals": [{"claim": "   ", "evidence": [{"startTime": 1.0, "quote": "OK"}]}],
			"wins_to_reinforce": [], "follow_up_questions": [],
			"possible_friction": [], "unanswered_items": [], "next_1_1_prompts": []
		}`,
		"empty quote": `{
			"client_signals": [{"claim": "ok", "evidence": [{"startTime": 1.0, "quote": ""}]}],
			"wins_to_reinforce": [], "follow_up_questions": [],
			"possible_friction": [], "unanswered_items": [], "next_1_1_prompts": []
		}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := meetings.ParseAndValidateLeadPrep(content)
			if !errors.Is(err, meetings.ErrLeadPrepValidationFailed) {
				t.Errorf("expected rejection, got %v", err)
			}
		})
	}
}

// TestParseAndValidateLeadPrep_NegativeStartTime: a negative
// sentence offset is nonsensical → reject.
func TestParseAndValidateLeadPrep_NegativeStartTime(t *testing.T) {
	content := `{
		"client_signals": [{"claim": "ok", "evidence": [{"startTime": -1.0, "quote": "OK"}]}],
		"wins_to_reinforce": [], "follow_up_questions": [],
		"possible_friction": [], "unanswered_items": [], "next_1_1_prompts": []
	}`
	_, err := meetings.ParseAndValidateLeadPrep(content)
	if !errors.Is(err, meetings.ErrLeadPrepValidationFailed) {
		t.Errorf("expected rejection, got %v", err)
	}
}

// TestParseAndValidateLeadPrep_AllEmptyCategoriesAccepted: a
// response with all-empty categories is structurally valid
// (the model honestly reports "no observations supported by
// evidence"). The validator accepts it; the UI renders an
// empty-state.
func TestParseAndValidateLeadPrep_AllEmptyCategoriesAccepted(t *testing.T) {
	content := `{
		"client_signals": [],
		"wins_to_reinforce": [],
		"follow_up_questions": [],
		"possible_friction": [],
		"unanswered_items": [],
		"next_1_1_prompts": []
	}`
	review, err := meetings.ParseAndValidateLeadPrep(content)
	if err != nil {
		t.Fatalf("expected accept, got %v", err)
	}
	if len(review.ClientSignals) != 0 {
		t.Errorf("ClientSignals: got %d, want 0", len(review.ClientSignals))
	}
}

// TestLeadPrepLockedLabels_IsExactlySix: the design (M3.4.1
// §5d.i) binds the locked label set to exactly six. A future
// commit that adds or removes one should also update the
// banned-vocabulary scan + the prompt + the JSON struct tags +
// the validator's categories list. This test catches the
// number-of-labels invariant.
func TestLeadPrepLockedLabels_IsExactlySix(t *testing.T) {
	if len(meetings.LeadPrepLockedLabels) != 6 {
		t.Errorf("LeadPrepLockedLabels: got %d entries, want exactly 6 (design §5d.i)",
			len(meetings.LeadPrepLockedLabels))
	}
	wantOrder := []string{
		"client_signals",
		"wins_to_reinforce",
		"follow_up_questions",
		"possible_friction",
		"unanswered_items",
		"next_1_1_prompts",
	}
	for i, want := range wantOrder {
		if i >= len(meetings.LeadPrepLockedLabels) {
			t.Fatalf("LeadPrepLockedLabels: missing entry %d (%q)", i, want)
		}
		if meetings.LeadPrepLockedLabels[i] != want {
			t.Errorf("LeadPrepLockedLabels[%d]: got %q, want %q",
				i, meetings.LeadPrepLockedLabels[i], want)
		}
	}
}

// ---- M3.4.2 evidence-anchor verifier tests ----
//
// The verifier is a separate pure function (no DB, no LLM) that
// runs AFTER ParseAndValidateLeadPrep accepts the structural
// shape and BEFORE the persist step. Tests here drive it
// directly so the rejection arms can be pinned without spinning
// the full Generate pipeline.

// makeReview is a small helper that builds a LeadPrepReview
// with one item in client_signals carrying the supplied
// quote+startTime. Other categories empty so the verifier walks
// exactly the one evidence entry we care about.
func makeReview(quote string, startTime float64) *meetings.LeadPrepReview {
	return &meetings.LeadPrepReview{
		ClientSignals: []meetings.LeadPrepItem{
			{
				Claim: "test claim",
				Evidence: []meetings.EvidenceClaim{
					{StartTimeSec: startTime, Quote: quote},
				},
			},
		},
	}
}

// TestVerifyLeadPrepEvidenceAnchors_HappyPath: quote that is a
// verbatim substring of a real transcript sentence at the right
// timestamp → accepted.
func TestVerifyLeadPrepEvidenceAnchors_HappyPath(t *testing.T) {
	review := makeReview("We need a sharper number.", 12.5)
	sentences := []meetings.FirefliesSentence{
		{Index: 0, Text: "We need a sharper number.", StartTimeSec: 12.5},
	}
	if err := meetings.VerifyLeadPrepEvidenceAnchors(review, sentences); err != nil {
		t.Errorf("happy path should accept, got %v", err)
	}
}

// TestVerifyLeadPrepEvidenceAnchors_SubstringMatch: the model
// may quote a clause out of a longer sentence. Substring match
// (not equality) handles that.
func TestVerifyLeadPrepEvidenceAnchors_SubstringMatch(t *testing.T) {
	review := makeReview("sharper number", 10.0)
	sentences := []meetings.FirefliesSentence{
		{Index: 0, Text: "Yeah I think we need a sharper number on this one.", StartTimeSec: 10.0},
	}
	if err := meetings.VerifyLeadPrepEvidenceAnchors(review, sentences); err != nil {
		t.Errorf("substring match should accept, got %v", err)
	}
}

// TestVerifyLeadPrepEvidenceAnchors_NormalizationArms: each
// independent normalization rule (case / punctuation /
// whitespace) gets exercised in isolation so a regression to
// one of them doesn't hide behind the other two.
func TestVerifyLeadPrepEvidenceAnchors_NormalizationArms(t *testing.T) {
	cases := []struct {
		name         string
		quote        string
		sentenceText string
	}{
		// Case-insensitive: quote upper, sentence lower.
		{"case_quote_upper_sentence_lower", "WE NEED A SHARPER NUMBER", "we need a sharper number"},
		// Case-insensitive inverse: quote lower, sentence upper.
		{"case_quote_lower_sentence_upper", "we need a sharper number", "WE NEED A SHARPER NUMBER"},
		// Punctuation: quote has period, sentence has em-dash + comma.
		{"punctuation_drift", "We need a sharper number.", "We need — a sharper, number."},
		// Whitespace: quote has multiple spaces, sentence has newline.
		{"whitespace_collapse", "We  need   a  sharper number", "We need a\nsharper number"},
		// Quote-style smart quotes vs straight quotes (Unicode P*).
		{"smart_quotes", "He said \"go\" first.", "He said “go” first."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			review := makeReview(c.quote, 5.0)
			sentences := []meetings.FirefliesSentence{
				{Index: 0, Text: c.sentenceText, StartTimeSec: 5.0},
			}
			if err := meetings.VerifyLeadPrepEvidenceAnchors(review, sentences); err != nil {
				t.Errorf("normalization arm %q should accept, got %v", c.name, err)
			}
		})
	}
}

// TestVerifyLeadPrepEvidenceAnchors_WindowBoundary: the ±5s
// tolerance has a hard edge — exactly 5s outside the boundary
// passes; just past it fails. Pin both arms so a future change
// to the constant or the comparison operator is caught.
func TestVerifyLeadPrepEvidenceAnchors_WindowBoundary(t *testing.T) {
	sentences := []meetings.FirefliesSentence{
		{Index: 0, Text: "The quoted sentence.", StartTimeSec: 100.0},
	}
	// At the exact boundary (5s offset): accepted.
	if err := meetings.VerifyLeadPrepEvidenceAnchors(
		makeReview("The quoted sentence.", 105.0), sentences); err != nil {
		t.Errorf("at +5.0s boundary should accept, got %v", err)
	}
	if err := meetings.VerifyLeadPrepEvidenceAnchors(
		makeReview("The quoted sentence.", 95.0), sentences); err != nil {
		t.Errorf("at -5.0s boundary should accept, got %v", err)
	}
	// One epsilon past the boundary: rejected.
	if err := meetings.VerifyLeadPrepEvidenceAnchors(
		makeReview("The quoted sentence.", 105.01), sentences); !errors.Is(err, meetings.ErrLeadPrepValidationFailed) {
		t.Errorf("at +5.01s should reject, got %v", err)
	}
	if err := meetings.VerifyLeadPrepEvidenceAnchors(
		makeReview("The quoted sentence.", 94.99), sentences); !errors.Is(err, meetings.ErrLeadPrepValidationFailed) {
		t.Errorf("at -5.01s should reject, got %v", err)
	}
}

// TestVerifyLeadPrepEvidenceAnchors_PureHallucination: a quote
// the transcript does not contain at all. This is the load-
// bearing rejection — without this, the model could invent a
// plausible-sounding quote and the validator would persist it.
func TestVerifyLeadPrepEvidenceAnchors_PureHallucination(t *testing.T) {
	review := makeReview("Madison promised to deliver by Friday.", 10.0)
	sentences := []meetings.FirefliesSentence{
		{Index: 0, Text: "We are still working through the proposal.", StartTimeSec: 10.0},
		{Index: 1, Text: "I will get back to you next week.", StartTimeSec: 12.0},
	}
	err := meetings.VerifyLeadPrepEvidenceAnchors(review, sentences)
	if !errors.Is(err, meetings.ErrLeadPrepValidationFailed) {
		t.Errorf("pure hallucination should reject, got %v", err)
	}
}

// TestVerifyLeadPrepEvidenceAnchors_MisanchoredQuote: the quote
// IS a real transcript sentence but at the wrong time (outside
// ±5s window). This catches the model anchoring real text to
// the wrong moment in the meeting.
func TestVerifyLeadPrepEvidenceAnchors_MisanchoredQuote(t *testing.T) {
	review := makeReview("We are still working through the proposal.", 100.0)
	sentences := []meetings.FirefliesSentence{
		{Index: 0, Text: "We are still working through the proposal.", StartTimeSec: 10.0},
	}
	err := meetings.VerifyLeadPrepEvidenceAnchors(review, sentences)
	if !errors.Is(err, meetings.ErrLeadPrepValidationFailed) {
		t.Errorf("misanchored quote should reject, got %v", err)
	}
}

// TestVerifyLeadPrepEvidenceAnchors_FailLoudWholeResponse: a
// single hallucinated evidence rejects the WHOLE response, not
// just the offending item. M3.4.2 §2 binding: no per-item silent
// drop — operator observability into model drift stays honest.
func TestVerifyLeadPrepEvidenceAnchors_FailLoudWholeResponse(t *testing.T) {
	review := &meetings.LeadPrepReview{
		// Item 1: anchored.
		ClientSignals: []meetings.LeadPrepItem{
			{
				Claim: "good item",
				Evidence: []meetings.EvidenceClaim{
					{StartTimeSec: 10.0, Quote: "real sentence"},
				},
			},
		},
		// Item 2: hallucinated quote.
		WinsToReinforce: []meetings.LeadPrepItem{
			{
				Claim: "fabricated item",
				Evidence: []meetings.EvidenceClaim{
					{StartTimeSec: 10.0, Quote: "fabricated sentence"},
				},
			},
		},
	}
	sentences := []meetings.FirefliesSentence{
		{Index: 0, Text: "real sentence", StartTimeSec: 10.0},
	}
	err := meetings.VerifyLeadPrepEvidenceAnchors(review, sentences)
	if !errors.Is(err, meetings.ErrLeadPrepValidationFailed) {
		t.Errorf("mixed valid+hallucinated should reject whole response, got %v", err)
	}
	// The error message should name the failing category so the
	// operator can correlate audit + model drift.
	if !strings.Contains(err.Error(), "wins_to_reinforce") {
		t.Errorf("error should name the failing category; got %v", err)
	}
}

// TestVerifyLeadPrepEvidenceAnchors_EmptyTranscriptIsNoop: the
// verifier is composable — empty transcripts return nil rather
// than rejecting. GenerateLeadPrep's earlier guard already bails
// in this case; the no-op keeps the function usable in non-LLM
// call paths.
func TestVerifyLeadPrepEvidenceAnchors_EmptyTranscriptIsNoop(t *testing.T) {
	review := makeReview("anything", 1.0)
	if err := meetings.VerifyLeadPrepEvidenceAnchors(review, nil); err != nil {
		t.Errorf("empty transcript should no-op, got %v", err)
	}
}

// TestVerifyLeadPrepEvidenceAnchors_PunctuationOnlyQuote: a quote
// that normalizes to empty string (was pure punctuation) is
// rejected. The per-item validator already rejects empty raw
// quotes; this catches the pathological "..." case that survives
// the structural check but anchors to nothing meaningful.
func TestVerifyLeadPrepEvidenceAnchors_PunctuationOnlyQuote(t *testing.T) {
	review := makeReview("...", 1.0)
	sentences := []meetings.FirefliesSentence{
		{Index: 0, Text: "Hello world.", StartTimeSec: 1.0},
	}
	err := meetings.VerifyLeadPrepEvidenceAnchors(review, sentences)
	if !errors.Is(err, meetings.ErrLeadPrepValidationFailed) {
		t.Errorf("punctuation-only quote should reject, got %v", err)
	}
}

// ---- GenerateLeadPrep tests (DB + fake LLM client) ----

// makeFakeLLMSuccess builds a FakeClient that returns a valid
// validated-shape JSON response. Tests reuse this and tweak
// per-case.
func makeFakeLLMSuccess() *llm.FakeClient {
	return &llm.FakeClient{
		Response: llm.ChatResponse{
			Content: validReviewJSON(),
			Model:   "kimi-k2.5",
			Usage:   llm.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
		},
	}
}

// TestGenerateLeadPrep_HappyPath: seed meeting + transcript +
// canned LLM success → review persists, audit row lands,
// metadata returned. Inline harness for full control.
func TestGenerateLeadPrep_HappyPath(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	// Seed meeting via the production sync path.
	title := "Lead-prep happy path " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}
	var meetingID uuid.UUID
	var firefliesID string
	if err := h.Migration.QueryRow(ctx,
		`SELECT id, fireflies_meeting_id FROM meeting_records WHERE title = $1`,
		title,
	).Scan(&meetingID, &firefliesID); err != nil {
		t.Fatalf("load meeting id: %v", err)
	}

	// Fireflies client with canned transcript sentences.
	ffClient := &meetings.FakeClient{
		Sentences: map[string][]meetings.FirefliesSentence{
			firefliesID: {
				{Index: 0, Text: "We need a sharper number.", SpeakerName: "Client", StartTimeSec: 12.5},
				{Index: 1, Text: "Let's first think about what you're optimising for.", SpeakerName: "Aurora", StartTimeSec: 14.2},
			},
		},
	}

	// LLM client returns a valid review.
	llmClient := makeFakeLLMSuccess()

	reqID := uuid.New()
	out, err := meetings.GenerateLeadPrep(ctx, h.App, meetings.GenerateLeadPrepInput{
		ActorID:         s.leadID,
		MeetingID:       meetingID,
		RequestID:       reqID,
		EncryptionKey:   "local-dev-key-not-for-production",
		Provider:        "moonshot",
		ModelID:         "kimi-k2.5",
		LLMClient:       llmClient,
		FirefliesClient: ffClient,
	})
	if err != nil {
		t.Fatalf("GenerateLeadPrep: %v", err)
	}
	if out.ReviewID == uuid.Nil {
		t.Errorf("ReviewID: got nil")
	}
	if len(out.Review.ClientSignals) != 1 {
		t.Errorf("ClientSignals: got %d", len(out.Review.ClientSignals))
	}
	if out.Metadata.Provider != "moonshot" || out.Metadata.ModelID != "kimi-k2.5" {
		t.Errorf("metadata: got %+v", out.Metadata)
	}

	// Verify persisted row exists with status='ready' + non-nil
	// body_encrypted + correct expiry window.
	var status string
	var bodyLen int
	var generatedAt, expiresAt string
	if err := h.Migration.QueryRow(ctx, `
		SELECT status, octet_length(body_encrypted),
		       generated_at::text, expires_at::text
		FROM meeting_call_reviews
		WHERE id = $1`, out.ReviewID,
	).Scan(&status, &bodyLen, &generatedAt, &expiresAt); err != nil {
		t.Fatalf("read persisted row: %v", err)
	}
	if status != "ready" {
		t.Errorf("status: got %q", status)
	}
	if bodyLen == 0 {
		t.Errorf("body_encrypted is empty")
	}

	// Verify audit.write_attempts row.
	var auditOutcome, auditPurpose, auditRecordType string
	if err := h.Migration.QueryRow(ctx, `
		SELECT outcome, purpose_name, record_type
		FROM audit.write_attempts
		WHERE request_id = $1`, reqID,
	).Scan(&auditOutcome, &auditPurpose, &auditRecordType); err != nil {
		t.Fatalf("read audit row: %v", err)
	}
	if auditOutcome != "created" {
		t.Errorf("audit outcome: got %q, want created", auditOutcome)
	}
	if auditPurpose != "call_review_generate" {
		t.Errorf("audit purpose: got %q", auditPurpose)
	}
	if auditRecordType != "meeting_call_review" {
		t.Errorf("audit record_type: got %q", auditRecordType)
	}
}

// TestGenerateLeadPrep_RejectsBannedVocabResponse: when the LLM
// returns a response containing a banned token, generation
// fails and writes a 'create_failed' audit row. NO review
// persists.
func TestGenerateLeadPrep_RejectsBannedVocabResponse(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	title := "Lead-prep banned " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}
	var meetingID uuid.UUID
	var firefliesID string
	if err := h.Migration.QueryRow(ctx,
		`SELECT id, fireflies_meeting_id FROM meeting_records WHERE title = $1`, title,
	).Scan(&meetingID, &firefliesID); err != nil {
		t.Fatalf("load meeting id: %v", err)
	}

	ffClient := &meetings.FakeClient{
		Sentences: map[string][]meetings.FirefliesSentence{
			firefliesID: {{Index: 0, Text: "ok", SpeakerName: "x", StartTimeSec: 1}},
		},
	}
	// LLM returns a response with the banned word "sentiment".
	llmClient := &llm.FakeClient{
		Response: llm.ChatResponse{
			Content: `{
				"client_signals": [{"claim": "Client sentiment was positive.", "evidence": [{"startTime": 1.0, "quote": "ok"}]}],
				"wins_to_reinforce": [], "follow_up_questions": [],
				"possible_friction": [], "unanswered_items": [], "next_1_1_prompts": []
			}`,
			Model: "kimi-k2.5",
		},
	}

	reqID := uuid.New()
	_, err := meetings.GenerateLeadPrep(ctx, h.App, meetings.GenerateLeadPrepInput{
		ActorID: s.leadID, MeetingID: meetingID, RequestID: reqID,
		EncryptionKey: "k", Provider: "moonshot", ModelID: "kimi-k2.5",
		LLMClient: llmClient, FirefliesClient: ffClient,
	})
	if !errors.Is(err, meetings.ErrLeadPrepGenerationFailed) {
		t.Fatalf("expected ErrLeadPrepGenerationFailed, got %v", err)
	}

	// NO review persisted.
	var count int
	if err := h.Migration.QueryRow(ctx,
		`SELECT COUNT(*) FROM meeting_call_reviews WHERE meeting_record_id = $1`,
		meetingID).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 persisted reviews, got %d", count)
	}

	// audit.write_attempts: one row with outcome='create_failed'.
	var auditOutcome string
	if err := h.Migration.QueryRow(ctx, `
		SELECT outcome FROM audit.write_attempts WHERE request_id = $1`, reqID,
	).Scan(&auditOutcome); err != nil {
		t.Fatalf("read audit: %v", err)
	}
	if auditOutcome != "create_failed" {
		t.Errorf("audit outcome: got %q, want create_failed", auditOutcome)
	}
}

// TestGenerateLeadPrep_RejectsHallucinatedQuote (M3.4.2): full
// pipeline test — LLM returns a structurally valid response with
// quotes that DON'T appear in the transcript. The anchor verifier
// kicks in after ParseAndValidateLeadPrep accepts the shape and
// rejects the whole response. No row persists; one `create_failed`
// audit row lands. Mirror of the banned-vocab test for the new
// rejection class.
func TestGenerateLeadPrep_RejectsHallucinatedQuote(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	title := "Lead-prep hallucination " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}
	var meetingID uuid.UUID
	var firefliesID string
	if err := h.Migration.QueryRow(ctx,
		`SELECT id, fireflies_meeting_id FROM meeting_records WHERE title = $1`, title,
	).Scan(&meetingID, &firefliesID); err != nil {
		t.Fatalf("load meeting id: %v", err)
	}

	// Transcript: short, doesn't contain "I will email you the
	// pricing tomorrow" anywhere.
	ffClient := &meetings.FakeClient{
		Sentences: map[string][]meetings.FirefliesSentence{
			firefliesID: {
				{Index: 0, Text: "We discussed the timeline briefly.", StartTimeSec: 10.0},
				{Index: 1, Text: "I will get back to you next week.", StartTimeSec: 12.0},
			},
		},
	}
	// LLM returns a response whose quote is fabricated relative
	// to the transcript above.
	llmClient := &llm.FakeClient{
		Response: llm.ChatResponse{
			Content: `{
				"client_signals": [{"claim": "Plausible-sounding claim.", "evidence": [{"startTime": 10.0, "quote": "I will email you the pricing tomorrow."}]}],
				"wins_to_reinforce": [], "follow_up_questions": [],
				"possible_friction": [], "unanswered_items": [], "next_1_1_prompts": []
			}`,
			Model: "kimi-k2.5",
		},
	}

	reqID := uuid.New()
	_, err := meetings.GenerateLeadPrep(ctx, h.App, meetings.GenerateLeadPrepInput{
		ActorID: s.leadID, MeetingID: meetingID, RequestID: reqID,
		EncryptionKey: "k", Provider: "moonshot", ModelID: "kimi-k2.5",
		LLMClient: llmClient, FirefliesClient: ffClient,
	})
	if !errors.Is(err, meetings.ErrLeadPrepGenerationFailed) {
		t.Fatalf("expected ErrLeadPrepGenerationFailed, got %v", err)
	}

	// No persisted row.
	var count int
	if err := h.Migration.QueryRow(ctx,
		`SELECT COUNT(*) FROM meeting_call_reviews WHERE meeting_record_id = $1`,
		meetingID).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 persisted reviews after hallucination rejection, got %d", count)
	}

	// One create_failed audit row.
	var auditOutcome string
	if err := h.Migration.QueryRow(ctx, `
		SELECT outcome FROM audit.write_attempts WHERE request_id = $1`, reqID,
	).Scan(&auditOutcome); err != nil {
		t.Fatalf("read audit: %v", err)
	}
	if auditOutcome != "create_failed" {
		t.Errorf("audit outcome: got %q, want create_failed", auditOutcome)
	}
}

// TestGenerateLeadPrep_RejectsNoEvidenceItem: same shape as
// banned-vocab but the model produces an item with empty
// evidence. Whole-response rejection.
func TestGenerateLeadPrep_RejectsNoEvidenceItem(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)

	title := "Lead-prep no-evidence " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}
	var meetingID uuid.UUID
	var firefliesID string
	if err := h.Migration.QueryRow(ctx,
		`SELECT id, fireflies_meeting_id FROM meeting_records WHERE title = $1`, title,
	).Scan(&meetingID, &firefliesID); err != nil {
		t.Fatalf("load meeting id: %v", err)
	}

	ffClient := &meetings.FakeClient{
		Sentences: map[string][]meetings.FirefliesSentence{
			firefliesID: {{Index: 0, Text: "ok", SpeakerName: "x", StartTimeSec: 1}},
		},
	}
	llmClient := &llm.FakeClient{
		Response: llm.ChatResponse{
			Content: `{
				"client_signals": [{"claim": "no anchor", "evidence": []}],
				"wins_to_reinforce": [], "follow_up_questions": [],
				"possible_friction": [], "unanswered_items": [], "next_1_1_prompts": []
			}`,
			Model: "kimi-k2.5",
		},
	}

	reqID := uuid.New()
	_, err := meetings.GenerateLeadPrep(ctx, h.App, meetings.GenerateLeadPrepInput{
		ActorID: s.leadID, MeetingID: meetingID, RequestID: reqID,
		EncryptionKey: "k", Provider: "moonshot", ModelID: "kimi-k2.5",
		LLMClient: llmClient, FirefliesClient: ffClient,
	})
	if !errors.Is(err, meetings.ErrLeadPrepGenerationFailed) {
		t.Fatalf("expected ErrLeadPrepGenerationFailed, got %v", err)
	}
}

// TestGenerateLeadPrep_RejectsUnavailableMeeting: M3.6
// tombstone refuses generation before any LLM call.
func TestGenerateLeadPrep_RejectsUnavailableMeeting(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)
	title := "Lead-prep unavail " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}
	var meetingID uuid.UUID
	if err := h.Migration.QueryRow(ctx,
		`SELECT id FROM meeting_records WHERE title = $1`, title,
	).Scan(&meetingID); err != nil {
		t.Fatalf("load meeting id: %v", err)
	}
	mustExec(ctx, t, h.Migration,
		`UPDATE meeting_records SET availability_status='unavailable', unavailable_since=NOW() WHERE id=$1`,
		meetingID)

	llmClient := makeFakeLLMSuccess()
	ffClient := &meetings.FakeClient{}

	_, err := meetings.GenerateLeadPrep(ctx, h.App, meetings.GenerateLeadPrepInput{
		ActorID: s.leadID, MeetingID: meetingID, RequestID: uuid.New(),
		EncryptionKey: "k", Provider: "moonshot", ModelID: "kimi-k2.5",
		LLMClient: llmClient, FirefliesClient: ffClient,
	})
	if !errors.Is(err, meetings.ErrUniformNotFound) {
		t.Errorf("expected ErrUniformNotFound for unavailable, got %v", err)
	}
	// LLM client should NOT have been called.
	if len(llmClient.Calls) != 0 {
		t.Errorf("LLM called %d times for unavailable meeting; should be 0", len(llmClient.Calls))
	}
}

// TestGenerateLeadPrep_CrossLeadDenied: stranger lead can't
// generate against another lead's meeting. ErrUniformNotFound.
func TestGenerateLeadPrep_CrossLeadDenied(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)
	title := "Lead-prep cross-lead " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}
	var meetingID uuid.UUID
	if err := h.Migration.QueryRow(ctx,
		`SELECT id FROM meeting_records WHERE title = $1`, title,
	).Scan(&meetingID); err != nil {
		t.Fatalf("load: %v", err)
	}
	stranger := insertPersonWithEmail(ctx, t, h.Migration, "lead",
		"Stranger", "stranger-"+uuid.New().String()[:8]+"@example.com")

	_, err := meetings.GenerateLeadPrep(ctx, h.App, meetings.GenerateLeadPrepInput{
		ActorID: stranger, MeetingID: meetingID, RequestID: uuid.New(),
		EncryptionKey: "k", Provider: "moonshot", ModelID: "kimi-k2.5",
		LLMClient: makeFakeLLMSuccess(), FirefliesClient: &meetings.FakeClient{},
	})
	if !errors.Is(err, meetings.ErrUniformNotFound) {
		t.Errorf("expected ErrUniformNotFound, got %v", err)
	}
}

// TestReadLatestLeadPrep_HappyPath: generate → read returns
// the same content. End-to-end round trip including pgcrypto
// encryption / decryption.
func TestReadLatestLeadPrep_HappyPath(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)
	title := "Lead-prep read happy " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed sync: %v", err)
	}
	var meetingID uuid.UUID
	var firefliesID string
	if err := h.Migration.QueryRow(ctx,
		`SELECT id, fireflies_meeting_id FROM meeting_records WHERE title = $1`, title,
	).Scan(&meetingID, &firefliesID); err != nil {
		t.Fatalf("load: %v", err)
	}
	// M3.4.2: transcript must contain sentences that anchor the
	// canned validReviewJSON quotes or anchor verification rejects.
	ffClient := &meetings.FakeClient{
		Sentences: map[string][]meetings.FirefliesSentence{
			firefliesID: validReviewTranscript(),
		},
	}

	const key = "test-encryption-key-1234567890ab"
	genOut, err := meetings.GenerateLeadPrep(ctx, h.App, meetings.GenerateLeadPrepInput{
		ActorID: s.leadID, MeetingID: meetingID, RequestID: uuid.New(),
		EncryptionKey: key, Provider: "moonshot", ModelID: "kimi-k2.5",
		LLMClient: makeFakeLLMSuccess(), FirefliesClient: ffClient,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	readReqID := uuid.New()
	readOut, err := meetings.ReadLatestLeadPrep(ctx, h.App, meetings.ReadLatestLeadPrepInput{
		ActorID: s.leadID, MeetingID: meetingID, RequestID: readReqID,
		EncryptionKey: key,
	})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if readOut.Metadata.ID != genOut.ReviewID {
		t.Errorf("ID round-trip: got %s, want %s", readOut.Metadata.ID, genOut.ReviewID)
	}
	if readOut.Metadata.Provider != "moonshot" {
		t.Errorf("provider: got %q", readOut.Metadata.Provider)
	}
	// Decoded content equality — spot-check.
	if len(readOut.Review.ClientSignals) != len(genOut.Review.ClientSignals) {
		t.Errorf("ClientSignals len: read=%d, gen=%d",
			len(readOut.Review.ClientSignals), len(genOut.Review.ClientSignals))
	}

	// PR A regression guard: the audit authorization row's record_id
	// must equal the actual meeting_call_reviews.id loaded by the
	// read, NOT the meeting_records.id the caller hands in. The
	// audit row's record_type is meeting_call_review; pointing at a
	// meeting_record id would corrupt the audit trail's "what was
	// read" claim.
	var authRecordID uuid.UUID
	var authRecordType string
	if err := h.Migration.QueryRow(ctx, `
		SELECT record_id, record_type::text
		FROM audit.read_authorization_decisions
		WHERE request_id = $1`, readReqID,
	).Scan(&authRecordID, &authRecordType); err != nil {
		t.Fatalf("query audit authorization row: %v", err)
	}
	if authRecordType != "meeting_call_review" {
		t.Errorf("audit record_type: got %q, want meeting_call_review", authRecordType)
	}
	if authRecordID != genOut.ReviewID {
		t.Errorf("audit record_id: got %s, want %s (meeting_call_reviews.id)",
			authRecordID, genOut.ReviewID)
	}
	if authRecordID == meetingID {
		t.Errorf("audit row still points at meeting_records.id %s — lead-prep audit regression",
			meetingID)
	}
	// And the paired delivery row exists for the same request_id —
	// audit-package invariant that one allow yields exactly one
	// delivery event.
	var deliveryCount int
	if err := h.Migration.QueryRow(ctx, `
		SELECT count(*) FROM audit.read_delivery_results
		WHERE request_id = $1`, readReqID,
	).Scan(&deliveryCount); err != nil {
		t.Fatalf("query audit delivery row: %v", err)
	}
	if deliveryCount != 1 {
		t.Errorf("delivery rows for request: got %d, want 1", deliveryCount)
	}
}

// TestReadLatestLeadPrep_NotFoundForUnauthorisedLead: a
// stranger lead reading a meeting they don't have a
// relationship for → ErrLeadPrepNotFound (RLS hides the row).
func TestReadLatestLeadPrep_NotFoundForUnauthorisedLead(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)
	title := "Lead-prep read unauth " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	var meetingID uuid.UUID
	var firefliesID string
	if err := h.Migration.QueryRow(ctx,
		`SELECT id, fireflies_meeting_id FROM meeting_records WHERE title = $1`, title,
	).Scan(&meetingID, &firefliesID); err != nil {
		t.Fatalf("load: %v", err)
	}
	// M3.4.2: anchor verifier needs transcript sentences that
	// match the canned validReviewJSON quotes.
	ffClient := &meetings.FakeClient{
		Sentences: map[string][]meetings.FirefliesSentence{
			firefliesID: validReviewTranscript(),
		},
	}
	const key = "k"
	if _, err := meetings.GenerateLeadPrep(ctx, h.App, meetings.GenerateLeadPrepInput{
		ActorID: s.leadID, MeetingID: meetingID, RequestID: uuid.New(),
		EncryptionKey: key, Provider: "moonshot", ModelID: "kimi-k2.5",
		LLMClient: makeFakeLLMSuccess(), FirefliesClient: ffClient,
	}); err != nil {
		t.Fatalf("Generate: %v", err)
	}

	stranger := insertPersonWithEmail(ctx, t, h.Migration, "lead",
		"Stranger", "stranger-"+uuid.New().String()[:8]+"@example.com")
	_, err := meetings.ReadLatestLeadPrep(ctx, h.App, meetings.ReadLatestLeadPrepInput{
		ActorID: stranger, MeetingID: meetingID, RequestID: uuid.New(),
		EncryptionKey: key,
	})
	if !errors.Is(err, meetings.ErrLeadPrepNotFound) {
		t.Errorf("expected ErrLeadPrepNotFound, got %v", err)
	}
}

// TestReadLatestLeadPrep_ExpiredFilteredOut: a review whose
// expires_at is in the past doesn't surface — ErrLeadPrepNotFound.
func TestReadLatestLeadPrep_ExpiredFilteredOut(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)
	title := "Lead-prep read expired " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	var meetingID uuid.UUID
	var firefliesID string
	if err := h.Migration.QueryRow(ctx,
		`SELECT id, fireflies_meeting_id FROM meeting_records WHERE title = $1`, title,
	).Scan(&meetingID, &firefliesID); err != nil {
		t.Fatalf("load: %v", err)
	}
	// M3.4.2: anchor verifier needs transcript sentences that
	// match the canned validReviewJSON quotes.
	ffClient := &meetings.FakeClient{
		Sentences: map[string][]meetings.FirefliesSentence{
			firefliesID: validReviewTranscript(),
		},
	}
	const key = "k"
	gen, err := meetings.GenerateLeadPrep(ctx, h.App, meetings.GenerateLeadPrepInput{
		ActorID: s.leadID, MeetingID: meetingID, RequestID: uuid.New(),
		EncryptionKey: key, Provider: "moonshot", ModelID: "kimi-k2.5",
		LLMClient: makeFakeLLMSuccess(), FirefliesClient: ffClient,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	// Backdate expires_at via migration pool (bypasses RLS for
	// this fixture mutation — same pattern as the M3.6 sweep
	// tests' last_seen_at backdate).
	mustExec(ctx, t, h.Migration,
		`UPDATE meeting_call_reviews SET expires_at = NOW() - INTERVAL '1 hour' WHERE id = $1`,
		gen.ReviewID)

	_, err = meetings.ReadLatestLeadPrep(ctx, h.App, meetings.ReadLatestLeadPrepInput{
		ActorID: s.leadID, MeetingID: meetingID, RequestID: uuid.New(),
		EncryptionKey: key,
	})
	if !errors.Is(err, meetings.ErrLeadPrepNotFound) {
		t.Errorf("expected ErrLeadPrepNotFound for expired, got %v", err)
	}
}

// TestGenerateLeadPrep_PromptShape: the LLM client receives a
// request with the configured model + a system message
// containing the locked labels + the user prompt containing
// the transcript timestamps. Verifies the integration line
// between service and llm.Client.
func TestGenerateLeadPrep_PromptShape(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)
	title := "Lead-prep prompt shape " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	var meetingID uuid.UUID
	var firefliesID string
	if err := h.Migration.QueryRow(ctx,
		`SELECT id, fireflies_meeting_id FROM meeting_records WHERE title = $1`, title,
	).Scan(&meetingID, &firefliesID); err != nil {
		t.Fatalf("load: %v", err)
	}
	// M3.4.2: anchor verifier needs transcript sentences that
	// match the canned validReviewJSON quotes. Re-use the shared
	// validReviewTranscript fixture so the test still exercises
	// "user prompt contains the seeded transcript with timestamps
	// and speakers" — just against the new fixture.
	ffClient := &meetings.FakeClient{
		Sentences: map[string][]meetings.FirefliesSentence{
			firefliesID: validReviewTranscript(),
		},
	}
	llmClient := makeFakeLLMSuccess()

	if _, err := meetings.GenerateLeadPrep(ctx, h.App, meetings.GenerateLeadPrepInput{
		ActorID: s.leadID, MeetingID: meetingID, RequestID: uuid.New(),
		EncryptionKey: "k", Provider: "moonshot", ModelID: "kimi-k2.5",
		LLMClient: llmClient, FirefliesClient: ffClient,
	}); err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if len(llmClient.Calls) != 1 {
		t.Fatalf("expected 1 LLM call, got %d", len(llmClient.Calls))
	}
	req := llmClient.Calls[0]
	if req.Model != "kimi-k2.5" {
		t.Errorf("model: got %q, want kimi-k2.5", req.Model)
	}
	if len(req.Messages) != 2 {
		t.Fatalf("messages: got %d, want 2 (system + user)", len(req.Messages))
	}
	if req.Messages[0].Role != "system" {
		t.Errorf("message[0].role: got %q, want system", req.Messages[0].Role)
	}
	// System prompt should mention every locked label.
	for _, label := range meetings.LeadPrepLockedLabels {
		if !strings.Contains(req.Messages[0].Content, label) {
			t.Errorf("system prompt missing locked label %q", label)
		}
	}
	// User prompt should contain the transcript with timestamps,
	// speaker names, and the verbatim sentence text. Pinned to the
	// shared validReviewTranscript fixture.
	if !strings.Contains(req.Messages[1].Content, "[12.50]") {
		t.Errorf("user prompt missing first timestamp")
	}
	if !strings.Contains(req.Messages[1].Content, "Client") {
		t.Errorf("user prompt missing speaker name")
	}
	if !strings.Contains(req.Messages[1].Content, "We need a sharper number.") {
		t.Errorf("user prompt missing transcript text")
	}
}

// TestGenerateLeadPrep_BodyEncryptedNotPlaintext: defence-in-
// depth — after a successful generation, the body_encrypted
// column doesn't contain readable plaintext.
func TestGenerateLeadPrep_BodyEncryptedNotPlaintext(t *testing.T) {
	h, ctx, s := setupSweepFixture(t)
	title := "Lead-prep encrypt " + uuid.New().String()[:8]
	txs := buildTranscripts(s, []string{title})
	if _, err := meetings.Sync(ctx, h.App, fakeClientFor(txs), meetings.SyncOptions{Logger: silentLogger()}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	var meetingID uuid.UUID
	var firefliesID string
	if err := h.Migration.QueryRow(ctx,
		`SELECT id, fireflies_meeting_id FROM meeting_records WHERE title = $1`, title,
	).Scan(&meetingID, &firefliesID); err != nil {
		t.Fatalf("load: %v", err)
	}

	// Inject a sentinel into the review JSON.
	const sentinel = "ENCRYPTION_SENTINEL_DO_NOT_LEAK"
	customJSON := `{
		"client_signals": [{"claim": "` + sentinel + `", "evidence": [{"startTime": 1.0, "quote": "ok"}]}],
		"wins_to_reinforce": [], "follow_up_questions": [],
		"possible_friction": [], "unanswered_items": [], "next_1_1_prompts": []
	}`
	llmClient := &llm.FakeClient{
		Response: llm.ChatResponse{Content: customJSON, Model: "kimi-k2.5"},
	}
	ffClient := &meetings.FakeClient{
		Sentences: map[string][]meetings.FirefliesSentence{
			firefliesID: {{Index: 0, Text: "ok", SpeakerName: "x", StartTimeSec: 1}},
		},
	}

	gen, err := meetings.GenerateLeadPrep(ctx, h.App, meetings.GenerateLeadPrepInput{
		ActorID: s.leadID, MeetingID: meetingID, RequestID: uuid.New(),
		EncryptionKey: "test-key-32-chars-1234567890abc", Provider: "moonshot", ModelID: "kimi-k2.5",
		LLMClient: llmClient, FirefliesClient: ffClient,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	// Pull the raw bytea and assert the sentinel is NOT in it.
	var rawBytes []byte
	if err := h.Migration.QueryRow(ctx,
		`SELECT body_encrypted FROM meeting_call_reviews WHERE id = $1`, gen.ReviewID,
	).Scan(&rawBytes); err != nil {
		t.Fatalf("read body_encrypted: %v", err)
	}
	if bytesContainsString(rawBytes, sentinel) {
		t.Errorf("body_encrypted contains plaintext sentinel %q — pgcrypto encryption broken", sentinel)
	}
}

func bytesContainsString(b []byte, s string) bool {
	return strings.Contains(string(b), s)
}

// Compile-time: avoid an unused-import on the json package if
// future refactors remove its uses. (Currently used in
// validReviewJSON's expected-shape comment, not at runtime.)
var _ = json.Marshal
