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
		`[]`,                  // array, not object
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
	ffClient := &meetings.FakeClient{
		Sentences: map[string][]meetings.FirefliesSentence{
			firefliesID: {{Index: 0, Text: "ok", SpeakerName: "x", StartTimeSec: 1}},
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

	readOut, err := meetings.ReadLatestLeadPrep(ctx, h.App, meetings.ReadLatestLeadPrepInput{
		ActorID: s.leadID, MeetingID: meetingID, RequestID: uuid.New(),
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
	ffClient := &meetings.FakeClient{
		Sentences: map[string][]meetings.FirefliesSentence{
			firefliesID: {{Index: 0, Text: "ok", SpeakerName: "x", StartTimeSec: 1}},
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
	ffClient := &meetings.FakeClient{
		Sentences: map[string][]meetings.FirefliesSentence{
			firefliesID: {{Index: 0, Text: "ok", SpeakerName: "x", StartTimeSec: 1}},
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
	ffClient := &meetings.FakeClient{
		Sentences: map[string][]meetings.FirefliesSentence{
			firefliesID: {
				{Index: 0, Text: "First line.", SpeakerName: "Alice", StartTimeSec: 1.5},
				{Index: 1, Text: "Second line.", SpeakerName: "Bob", StartTimeSec: 3.2},
			},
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
	// User prompt should contain the transcript with timestamps.
	if !strings.Contains(req.Messages[1].Content, "[1.50]") {
		t.Errorf("user prompt missing first timestamp")
	}
	if !strings.Contains(req.Messages[1].Content, "Alice") {
		t.Errorf("user prompt missing speaker name")
	}
	if !strings.Contains(req.Messages[1].Content, "First line.") {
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
