package meetings

// M3.4.1 Stage 4 — lead-prep generation + read service.
//
// Composes the prompt, calls the LLM (via internal/llm.Client),
// validates the structured output strictly (no "repair" path —
// invalid → reject), encrypts the JSON, persists it with a 7-day
// TTL. Read path returns the latest non-expired non-redacted
// review for a meeting, audited via audit.ReadRecord.
//
// Everything related to the lead-prep contract lives in this
// one file by design (user steer A/A/A: keep prompts, schema,
// and validator in one reviewable place). If the file grows
// past ~1000 lines, split prompts to a sibling file.
//
// What this file does NOT do:
//   - Transport (HTTP to the LLM vendor). That's internal/llm.
//   - Posture gating. That's the handler layer (commit 4).
//   - HTTP endpoints or UI. That's commit 4.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
	"offsite.com/hr-dashboard/internal/llm"
)

// ---- Constants (M3.4.1 §5d, binding) ----

// LeadPrepTTL is the calendar window during which a generated
// review is surfaced to the lead. After this, the read path
// filters it out (M3.4 v1.2 §1, 7-day TTL).
const LeadPrepTTL = 7 * 24 * time.Hour

// QuoteMaxChars is the per-evidence-quote character cap
// (M3.4.1 §5d.iii + M3.4 v1.2 §6, binding). The validator
// rejects any quote exceeding this length.
const QuoteMaxChars = 200

// LeadPrepLockedLabels is the binding six-category list
// (M3.4.1 §5d.i). The model is instructed to produce JSON
// keyed by these exact strings; validator REJECTS responses
// that introduce additional keys OR rename these.
//
// Order matters for the UI render (top-to-bottom):
//  1. Client signals       — observed cues, quote-bound
//  2. Wins to reinforce    — what the contractor did well
//  3. Follow-up questions  — open threads to pursue
//  4. Possible friction    — coaching opportunities (NOT
//     verdicts; framed as openings)
//  5. Unanswered items     — client raised, no response
//  6. Next 1:1 prompts     — suggested questions for the
//     contractor's next 1:1
var LeadPrepLockedLabels = []string{
	"client_signals",
	"wins_to_reinforce",
	"follow_up_questions",
	"possible_friction",
	"unanswered_items",
	"next_1_1_prompts",
}

// LeadPrepBannedTokens is the M3.4.1 §5d.ii word list — these
// MUST NOT appear in the model's claim text or quote text or
// in any category key. The validator does a case-insensitive
// whole-word scan; matches reject the entire response.
//
// Each token implies a scoring / risk / sentiment surface this
// product refuses to be (Rule Zero binding).
var LeadPrepBannedTokens = []string{
	"sentiment",
	"score",
	"risk",
	"ranking",
	"performance",
	"evaluation",
	"negatives",
}

// ---- Public types ----

// LeadPrepReview is the validated, decoded structured review.
// Mirrors the JSON the LLM produces; the wire JSON keys match
// LeadPrepLockedLabels. The "no evidence, no item" rule means
// every Item in every category has at least one EvidenceClaim.
type LeadPrepReview struct {
	ClientSignals     []LeadPrepItem `json:"client_signals"`
	WinsToReinforce   []LeadPrepItem `json:"wins_to_reinforce"`
	FollowUpQuestions []LeadPrepItem `json:"follow_up_questions"`
	PossibleFriction  []LeadPrepItem `json:"possible_friction"`
	UnansweredItems   []LeadPrepItem `json:"unanswered_items"`
	Next11Prompts     []LeadPrepItem `json:"next_1_1_prompts"`
}

// LeadPrepItem is one observation. Claim is the model's
// statement; Evidence is the supporting transcript-anchored
// quotes (≥1 required; "no evidence, no item").
type LeadPrepItem struct {
	Claim    string          `json:"claim"`
	Evidence []EvidenceClaim `json:"evidence"`
}

// EvidenceClaim is one transcript-anchored quote backing a
// LeadPrepItem.Claim. StartTimeSec is the Fireflies sentence
// start_time (seconds from meeting start). Quote is verbatim
// transcript text, capped at QuoteMaxChars.
type EvidenceClaim struct {
	StartTimeSec float64 `json:"startTime"`
	Quote        string  `json:"quote"`
}

// LeadPrepMetadata is the persisted-row metadata the read path
// surfaces alongside the decoded body. Used by the lead UI to
// render the model-visibility line + expiry countdown
// (M3.4 v1.2 §3).
type LeadPrepMetadata struct {
	ID          uuid.UUID
	MeetingID   uuid.UUID
	GeneratedAt time.Time
	ExpiresAt   time.Time
	Provider    string
	ModelID     string
}

// ---- Sentinel errors ----

var (
	// ErrLeadPrepGenerationFailed wraps any reason a generation
	// attempt didn't produce a valid persisted review. The
	// audit.write_attempts row is still written (outcome=
	// 'create_failed'); the caller surfaces a retryable error
	// to the lead.
	ErrLeadPrepGenerationFailed = errors.New("meetings: lead-prep generation failed")

	// ErrLeadPrepValidationFailed is set when the model's JSON
	// response failed structural / no-evidence / banned-vocab /
	// quote-cap validation. Wraps a specific reason.
	ErrLeadPrepValidationFailed = errors.New("meetings: lead-prep validation failed")

	// ErrLeadPrepNotFound — no non-expired non-redacted review
	// exists for this meeting. Read path collapses to uniform
	// 404 in the handler.
	ErrLeadPrepNotFound = errors.New("meetings: lead-prep not found")
)

// ---- Prompts (Go constants, sole source of truth) ----

// leadPrepSystemPrompt is the model's instruction set. The
// schema + constraints + banned-vocabulary list are baked in
// here so the model is told NOT to produce them. The validator
// is the second wall — it rejects whatever the model produces
// anyway when it strays.
//
// Strict-JSON mode: the model is instructed to return ONLY a
// JSON object. The chat-completions request is made with
// response_format=json_object in the ChatRequest (which Kimi /
// Moonshot supports via OpenAI compatibility). The validator
// json.Unmarshal will reject anything that isn't valid JSON.
//
// Why the prompt is opinionated about Rule Zero: the model is
// the first place to refuse to produce scores or sentiment
// labels. The validator is the backup; the system prompt is
// the front line. We tell the model what it's NOT doing as
// explicitly as what it IS doing.
const leadPrepSystemPrompt = `You are an experienced sales / customer-success coach.

You analyze ONE meeting transcript and produce a structured "lead prep" review for the contractor's coaching lead — the human who manages this contractor and is about to do their next 1:1 with them.

Output STRICTLY a single JSON object matching this exact schema:

{
  "client_signals":       [ { "claim": "...", "evidence": [ {"startTime": 0.0, "quote": "..."} ] } ],
  "wins_to_reinforce":    [ { ... } ],
  "follow_up_questions":  [ { ... } ],
  "possible_friction":    [ { ... } ],
  "unanswered_items":     [ { ... } ],
  "next_1_1_prompts":     [ { ... } ]
}

Six top-level keys. Exactly these. No others. Each key maps to an array (possibly empty) of items. Each item is {"claim": string, "evidence": array of {"startTime": number, "quote": string}}.

CATEGORY DEFINITIONS:
- client_signals: observed cues from the client during this meeting — what they said or did. Quote-bound to specific sentences.
- wins_to_reinforce: things the contractor handled well. Frame so the lead can affirm them.
- follow_up_questions: open threads the contractor could pursue with the client in the next interaction.
- possible_friction: places where the interaction may have hit a snag. FRAME AS COACHING OPPORTUNITIES. Never as verdicts on the contractor. Never as accusations.
- unanswered_items: things the client raised that didn't get a response in this meeting.
- next_1_1_prompts: suggested open questions for the contractor's next 1:1 with their lead.

EVIDENCE DISCIPLINE (binding):
- Every "claim" MUST be supported by at least one evidence entry. NO evidence, NO item. If you cannot find a transcript quote supporting a claim, do not include the claim.
- Every "quote" MUST be ≤200 characters AND verbatim from the transcript (you may end mid-sentence; do not paraphrase).
- Every "startTime" MUST be the start_time (in seconds) of the transcript sentence the quote comes from.
- If a category has no transcript-supported observations, return an empty array for that category. Do NOT invent items to fill it.

FORBIDDEN OUTPUT (your response will be rejected if it contains any of these — the dashboard refuses to surface them):
- Sentiment scores, sentiment labels, sentiment percentages, mood ratings.
- Risk labels, risk levels, risk classifications.
- Rankings, ratings, scores, performance scores.
- Performance evaluations, performance grades, performance ratings.
- Talk-time ratios, engagement metrics, attention scores.
- Predictions about deal outcomes, churn risk, conversion likelihood.

The words "sentiment", "score", "risk", "ranking", "performance", "evaluation", and "negatives" MUST NOT appear in your output text under any spelling or category label.

This is a coaching prep, not a scorecard. You are reasoning ABOUT a meeting, not GRADING it.

OUTPUT FORMAT (binding):
- Output a single RAW JSON object — nothing else.
- DO NOT wrap the JSON in Markdown code fences (no triple backticks, no language tags).
- DO NOT include any prose before or after the JSON.
- The first character of your output MUST be "{". The last character MUST be "}".`

// leadPrepUserPromptTemplate is filled per-generation with the
// meeting metadata + transcript sentences. Kept as a template
// (not a string-format call) so the substitution is explicit:
// strings.NewReplacer is used at the call site to swap the
// {{...}} placeholders.
const leadPrepUserPromptTemplate = `Meeting: {{TITLE}}
Date: {{DATE}}
Duration: {{DURATION}} minutes
Organizer: {{ORGANIZER}}

Transcript (each line is a sentence; the prefix is [start_time_in_seconds] speaker_name):

{{TRANSCRIPT}}

Generate the lead prep review as a strict JSON object matching the schema above.`

// ---- GenerateLeadPrep ----

// GenerateLeadPrepInput captures the request shape. The caller
// (handler layer) passes the actor + meeting; the service does
// everything else (transcript fetch, prompt build, LLM call,
// validation, encrypt, persist, audit).
type GenerateLeadPrepInput struct {
	ActorID         uuid.UUID
	MeetingID       uuid.UUID
	RequestID       uuid.UUID
	EncryptionKey   string // HR_COACHING_NOTE_KEY (same key as M1 coaching notes)
	Provider        string // "moonshot" — for the persisted provider column
	ModelID         string // "kimi-k2.5" — for the persisted model_id column
	LLMClient       llm.Client
	FirefliesClient FirefliesClient
}

// GenerateLeadPrepOutput is the success-path return. The
// review body is in-memory only here; the caller decides
// whether to round-trip it back to the lead UI as part of the
// generate response.
type GenerateLeadPrepOutput struct {
	ReviewID uuid.UUID
	Review   LeadPrepReview
	Metadata LeadPrepMetadata
	LLMUsage llm.Usage
}

// GenerateLeadPrep runs the full generate pipeline for one
// meeting. Steps:
//
//  1. RLS-gated metadata + transcript fetch (purpose=
//     call_review_generate for the metadata SELECT;
//     LoadTranscript inherits purpose=meeting_view for the
//     transcript fetch + writes its own audit.transcript_fetches
//     row).
//  2. Build the structured prompt + call the LLM (via
//     llm.Client).
//  3. Validate the model's response (strict JSON parse +
//     no-evidence-no-item + banned-vocab + quote cap +
//     locked-labels).
//  4. JSON-serialize the validated review.
//  5. pgp_sym_encrypt with EncryptionKey via pgcrypto.
//  6. INSERT into meeting_call_reviews with status='ready'.
//  7. Write audit.write_attempts row (outcome='created' on
//     success; 'create_failed' on any failure).
//
// Any failure between steps 2-5 writes a 'failed' row (status=
// 'failed', body_encrypted=NULL) so the audit trail records
// the attempt + reason class. The caller gets an error +
// ErrLeadPrepGenerationFailed sentinel.
//
// Posture-runtime gating + cid==subject_person_id route
// assertion are the CALLER's responsibility (handler layer).
// This service trusts the meetingID it receives was already
// scope-asserted.
func GenerateLeadPrep(
	ctx context.Context,
	pool *pgxpool.Pool,
	in GenerateLeadPrepInput,
) (*GenerateLeadPrepOutput, error) {
	if err := validateGenerateInput(in); err != nil {
		return nil, err
	}

	// Phase 1: load the meeting under meeting_view (same RLS
	// path as ReadMeeting). We need metadata (title, date,
	// duration, organizer) for the prompt + subject_person_id
	// for the audit row + availability check (refuse
	// generation on M3.6 tombstoned meetings).
	res, err := ReadMeeting(ctx, pool, in.ActorID, in.MeetingID, uuid.New())
	if err != nil {
		if errors.Is(err, ErrUniformNotFound) {
			return nil, ErrUniformNotFound
		}
		return nil, fmt.Errorf("meetings: load meeting for generate: %w", err)
	}
	if res.Detail.AvailabilityStatus == AvailabilityUnavailable {
		return nil, ErrUniformNotFound
	}

	// Phase 2: fetch transcript. LoadTranscript writes its own
	// audit.transcript_fetches row with fetch_kind='transcript'.
	transcript, err := LoadTranscript(ctx, pool, in.FirefliesClient,
		in.ActorID, in.MeetingID, uuid.New())
	if err != nil {
		_ = writeGenerateAuditRow(ctx, pool, in, res.Detail.SubjectPersonID,
			uuid.Nil, "create_failed")
		return nil, fmt.Errorf("%w: transcript fetch: %w", ErrLeadPrepGenerationFailed, err)
	}
	if len(transcript.Sentences) == 0 {
		_ = writeGenerateAuditRow(ctx, pool, in, res.Detail.SubjectPersonID,
			uuid.Nil, "create_failed")
		return nil, fmt.Errorf("%w: empty transcript", ErrLeadPrepGenerationFailed)
	}

	// Phase 3: build the prompt + call the LLM.
	userPrompt := buildLeadPrepUserPrompt(res.Detail, transcript.Sentences)
	llmResp, err := in.LLMClient.ChatComplete(ctx, llm.ChatRequest{
		Model: in.ModelID,
		Messages: []llm.ChatMessage{
			{Role: "system", Content: leadPrepSystemPrompt},
			{Role: "user", Content: userPrompt},
		},
		// Temperature: Moonshot's K-series (incl. kimi-k2.5) refuses
		// any value other than 1.0 — HTTP 400 "invalid temperature:
		// only 1 is allowed for this model". The design called for
		// 0.2 (low-variance, deterministic enough for evidence
		// anchoring), but the vendor's hard constraint overrides:
		// we hand off the determinism contract to the post-decode
		// validator (banned-vocab + no-evidence-no-item + 200-char
		// quote cap reject ANY hallucinated output). A future
		// hardening slice could surface this in the posture file
		// so vendor swaps adjust the value declaratively.
		Temperature: 1.0,
		// MaxTokens: kimi-k2.5 is a reasoning model that uses a
		// separate `reasoning_content` budget for chain-of-thought
		// BEFORE producing `content`. With max_tokens=4096 the
		// model burns the budget on reasoning and returns empty
		// content. Raised to 16k so reasoning + JSON output both
		// fit. Same future hardening note as Temperature: surface
		// via posture/config so vendor swaps adjust declaratively.
		MaxTokens: 16384,
	})
	if err != nil {
		_ = writeGenerateAuditRow(ctx, pool, in, res.Detail.SubjectPersonID,
			uuid.Nil, "create_failed")
		return nil, fmt.Errorf("%w: llm: %w", ErrLeadPrepGenerationFailed, err)
	}

	// Phase 4: validate the model's response strictly.
	review, err := ParseAndValidateLeadPrep(llmResp.Content)
	if err != nil {
		_ = writeGenerateAuditRow(ctx, pool, in, res.Detail.SubjectPersonID,
			uuid.Nil, "create_failed")
		return nil, fmt.Errorf("%w: %w", ErrLeadPrepGenerationFailed, err)
	}

	// Phase 4.5 (M3.4.2): anchor-verify every evidence quote against
	// the transcript we just fetched. Catches hallucinated quotes
	// AND quotes pinned to the wrong time. Fail-loud: any miss
	// rejects the whole response (no per-item silent drop — by
	// design, so operator observability into model drift stays
	// honest). The lead sees the standard 422 retry shape.
	if err := VerifyLeadPrepEvidenceAnchors(review, transcript.Sentences); err != nil {
		_ = writeGenerateAuditRow(ctx, pool, in, res.Detail.SubjectPersonID,
			uuid.Nil, "create_failed")
		return nil, fmt.Errorf("%w: %w", ErrLeadPrepGenerationFailed, err)
	}

	// Phase 5: serialize + persist (encrypted) + audit.
	bodyJSON, err := json.Marshal(review)
	if err != nil {
		_ = writeGenerateAuditRow(ctx, pool, in, res.Detail.SubjectPersonID,
			uuid.Nil, "create_failed")
		return nil, fmt.Errorf("meetings: marshal review: %w", err)
	}

	generatedAt := time.Now().UTC()
	expiresAt := generatedAt.Add(LeadPrepTTL)
	// Pre-generate the row id rather than RETURNING it. Under
	// purpose='call_review_generate' the lead has no SELECT
	// policy on meeting_call_reviews (the read surface uses
	// purpose='call_review_view'), so RETURNING — which triggers
	// the SELECT policy on the inserted row — would fail with
	// SQLSTATE 42501 even though WITH CHECK passes. Generating
	// the UUID client-side keeps the read/write purposes
	// strictly separated: writers don't read, readers don't
	// write.
	reviewID := uuid.New()

	insertErr := runTx(ctx, pool, in.ActorID, "call_review_generate", in.RequestID, func(tx pgx.Tx) error {
		if err := audit.BindCoachingKey(ctx, tx, in.EncryptionKey); err != nil {
			return err
		}
		// INSERT with pgcrypto symmetric encryption. Same
		// pattern as M1 coaching note bodies. No RETURNING —
		// see the reviewID comment above.
		_, err := tx.Exec(ctx, `
			INSERT INTO meeting_call_reviews
				(id, meeting_record_id, generated_by_actor_id,
				 generated_at, expires_at, status,
				 body_encrypted, provider, model_id)
			VALUES
				($1, $2, $3, $4, $5, 'ready',
				 pgp_sym_encrypt($6::text, current_setting('app.coaching_key')), $7, $8)`,
			reviewID,
			in.MeetingID, in.ActorID,
			generatedAt, expiresAt,
			string(bodyJSON),
			in.Provider, in.ModelID,
		)
		if err != nil {
			return err
		}
		// Audit row inside the same tx so the artifact + its
		// audit trail are atomic.
		_, err = tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type, record_id,
				 subject_person_id, decision, outcome)
			VALUES
				($1, $2, 'call_review_generate', 'meeting_call_review', $3,
				 $4, 'allow', 'created')`,
			in.RequestID, in.ActorID, reviewID,
			res.Detail.SubjectPersonID,
		)
		return err
	})
	if insertErr != nil {
		// Try to write a stand-alone 'create_failed' audit row
		// for visibility (best-effort; the failure path may
		// already be a DB problem).
		_ = writeGenerateAuditRow(ctx, pool, in, res.Detail.SubjectPersonID,
			uuid.Nil, "create_failed")
		return nil, fmt.Errorf("meetings: persist lead-prep: %w", insertErr)
	}

	return &GenerateLeadPrepOutput{
		ReviewID: reviewID,
		Review:   *review,
		Metadata: LeadPrepMetadata{
			ID:          reviewID,
			MeetingID:   in.MeetingID,
			GeneratedAt: generatedAt,
			ExpiresAt:   expiresAt,
			Provider:    in.Provider,
			ModelID:     in.ModelID,
		},
		LLMUsage: llmResp.Usage,
	}, nil
}

// validateGenerateInput is a fail-closed sanity-check on the
// caller's input. Each field is required; this catches handler
// bugs before any DB / LLM round trip.
func validateGenerateInput(in GenerateLeadPrepInput) error {
	switch {
	case in.ActorID == uuid.Nil:
		return errors.New("meetings: GenerateLeadPrep requires ActorID")
	case in.MeetingID == uuid.Nil:
		return errors.New("meetings: GenerateLeadPrep requires MeetingID")
	case in.RequestID == uuid.Nil:
		return errors.New("meetings: GenerateLeadPrep requires RequestID")
	case in.EncryptionKey == "":
		return errors.New("meetings: GenerateLeadPrep requires EncryptionKey")
	case in.Provider == "":
		return errors.New("meetings: GenerateLeadPrep requires Provider")
	case in.ModelID == "":
		return errors.New("meetings: GenerateLeadPrep requires ModelID")
	case in.LLMClient == nil:
		return errors.New("meetings: GenerateLeadPrep requires LLMClient")
	case in.FirefliesClient == nil:
		return errors.New("meetings: GenerateLeadPrep requires FirefliesClient")
	}
	return nil
}

// writeGenerateAuditRow lands a stand-alone audit.write_attempts
// row for a generation that DIDN'T result in a persisted review
// (failure paths). Best-effort — if the DB is broken anyway,
// this fails too; the caller's primary error is the one that
// gets returned.
func writeGenerateAuditRow(
	ctx context.Context, pool *pgxpool.Pool,
	in GenerateLeadPrepInput, subjectID, recordID uuid.UUID, outcome string,
) error {
	// The tx-bound app.request_id MUST match the inserted column
	// value — the audit.write_attempts INSERT policy's WITH CHECK
	// pins them equal as a tx-context defence. Using uuid.New()
	// here would silently fail the audit insert (best-effort
	// caller discards the error), making the failure invisible.
	// record_id is nullable in audit.write_attempts and we want
	// to land NULL for failure paths (no review row exists yet).
	// Pass *uuid.UUID so pgx serialises nil as NULL — passing
	// uuid.Nil + NULLIF in SQL trips pgx's type inference under
	// some pg versions ("uuid vs text" mismatch).
	var recordIDArg any
	if recordID != uuid.Nil {
		recordIDArg = recordID
	} else {
		recordIDArg = nil
	}
	return runTx(ctx, pool, in.ActorID, "call_review_generate", in.RequestID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type, record_id,
				 subject_person_id, decision, outcome)
			VALUES
				($1, $2, 'call_review_generate', 'meeting_call_review', $3,
				 $4, 'allow', $5)`,
			in.RequestID, in.ActorID, recordIDArg,
			subjectID, outcome,
		)
		return err
	})
}

// maxLeadPrepTranscriptBytes bounds the transcript text fed to the LLM
// (SCALE-003). Lead-prep sends the transcript to a paid, latency-bound
// vendor call; without a cap, a long meeting (or a transcript bounded
// only at 32 MiB by the REL-002 reader cap) drives unbounded token cost
// and can blow the request timeout. This is a BYTE budget (len() over the
// assembled UTF-8 text) — ~200 KB is roughly 50k tokens, a solid token
// proxy: generous for a multi-hour real meeting while keeping cost and
// latency predictable. A size budget (not a sentence count) also bounds a
// single pathologically long sentence. Truncation is deterministic (whole
// leading lines, in order), so generation stays reproducible. It is also
// orthogonal to correctness: the evidence verifier independently validates
// every cited quote against the FULL sentence set, so a shorter prompt
// only lets the model cite less — it does not weaken that check. Could be
// surfaced via config/posture later (same note as Temperature / MaxTokens).
const maxLeadPrepTranscriptBytes = 200_000

// buildLeadPrepUserPrompt fills the user-prompt template with
// meeting metadata + a transcript representation suitable for
// the LLM. Sentence prefix shape: `[123.45] Speaker: text`.
// The model uses the start_time to fill EvidenceClaim.startTime
// in its JSON response. The transcript is deterministically truncated
// at maxLeadPrepTranscriptBytes (SCALE-003) with an explicit marker so
// the model does not treat a partial transcript as complete.
func buildLeadPrepUserPrompt(meeting MeetingDetail, sentences []FirefliesSentence) string {
	var sb strings.Builder
	truncated := false
	for _, s := range sentences {
		line := fmt.Sprintf("[%.2f] %s: %s\n",
			s.StartTimeSec,
			fallbackSpeakerName(s.SpeakerName),
			s.Text,
		)
		if sb.Len()+len(line) > maxLeadPrepTranscriptBytes {
			truncated = true
			break
		}
		sb.WriteString(line)
	}
	if truncated {
		sb.WriteString("\n[transcript truncated for length — earlier portion only]\n")
	}
	organizer := meeting.OrganizerName
	if organizer == "" {
		organizer = meeting.OrganizerEmail
	}
	if organizer == "" {
		organizer = "(unknown)"
	}
	r := strings.NewReplacer(
		"{{TITLE}}", meeting.Title,
		"{{DATE}}", meeting.StartedAt.UTC().Format("2006-01-02 15:04 MST"),
		"{{DURATION}}", fmt.Sprintf("%d", meeting.DurationMinutes),
		"{{ORGANIZER}}", organizer,
		"{{TRANSCRIPT}}", sb.String(),
	)
	return r.Replace(leadPrepUserPromptTemplate)
}

func fallbackSpeakerName(n string) string {
	if n == "" {
		return "(unattributed)"
	}
	return n
}

// ---- ParseAndValidateLeadPrep ----

// ParseAndValidateLeadPrep decodes the model's response JSON
// and enforces every binding rule from M3.4.1 §5d. Exported
// so the structured-output validator can be tested in isolation
// (no DB, no LLM client).
//
// Validation passes (any failure → reject):
//  1. JSON.Decode into LeadPrepReview. Disallow unknown
//     top-level keys (the model MUST emit exactly the six
//     categories, no extras).
//  2. Banned-vocabulary scan: claim text, quote text, AND the
//     raw JSON string scanned for any LeadPrepBannedTokens
//     whole-word match.
//  3. No-evidence-no-item: every Item in every category has
//     ≥1 EvidenceClaim. Empty Evidence → reject.
//  4. Quote cap: every EvidenceClaim.Quote ≤ QuoteMaxChars.
//  5. Quote non-empty: empty Quote → reject (a "" doesn't
//     anchor anything; same as missing evidence in spirit).
//  6. Claim non-empty: empty Claim → reject.
//  7. startTime non-negative: < 0 doesn't make sense as a
//     sentence offset.
//
// On success returns a parsed LeadPrepReview pointer. On
// failure returns nil + ErrLeadPrepValidationFailed wrapping
// a specific reason.
func ParseAndValidateLeadPrep(content string) (*LeadPrepReview, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, fmt.Errorf("%w: empty content", ErrLeadPrepValidationFailed)
	}
	// Defensive: strip a Markdown ```json ... ``` fence if the
	// model emits one despite the system-prompt instruction not
	// to. This is SYNTAX repair (removing wrapper tokens), not
	// content repair — the validator still rejects banned vocab /
	// missing evidence / oversized quotes inside the JSON. Empty
	// fence body still fails the json decode below. Kimi-k2.5
	// (the v1 model) was observed wrapping its JSON in
	// ```json\n{...}\n``` even with explicit instructions; rather
	// than fail the generation on a parseable response, the
	// validator unwraps and proceeds.
	content = stripJSONCodeFence(content)
	// Decode + disallow unknown top-level keys. json.Decoder
	// with DisallowUnknownFields catches the model adding e.g.
	// "sentiment_score" as a 7th category.
	dec := json.NewDecoder(strings.NewReader(content))
	dec.DisallowUnknownFields()
	var review LeadPrepReview
	if err := dec.Decode(&review); err != nil {
		return nil, fmt.Errorf("%w: json decode: %v", ErrLeadPrepValidationFailed, err)
	}

	// Banned-vocabulary scan over the entire raw content. The
	// scan is case-insensitive and matches the banned tokens as
	// whole-word boundaries (e.g., "score" matches but
	// "underscore" doesn't — we use a manual word-boundary
	// check rather than a regex compile per call).
	lower := strings.ToLower(content)
	for _, banned := range LeadPrepBannedTokens {
		if hasWord(lower, banned) {
			return nil, fmt.Errorf("%w: banned token %q in response",
				ErrLeadPrepValidationFailed, banned)
		}
	}

	// Structural validation per category.
	categories := []struct {
		label string
		items []LeadPrepItem
	}{
		{"client_signals", review.ClientSignals},
		{"wins_to_reinforce", review.WinsToReinforce},
		{"follow_up_questions", review.FollowUpQuestions},
		{"possible_friction", review.PossibleFriction},
		{"unanswered_items", review.UnansweredItems},
		{"next_1_1_prompts", review.Next11Prompts},
	}
	for _, c := range categories {
		for i, item := range c.items {
			if strings.TrimSpace(item.Claim) == "" {
				return nil, fmt.Errorf("%w: %s[%d]: empty claim",
					ErrLeadPrepValidationFailed, c.label, i)
			}
			if len(item.Evidence) == 0 {
				return nil, fmt.Errorf("%w: %s[%d]: no evidence (rule: no evidence, no item)",
					ErrLeadPrepValidationFailed, c.label, i)
			}
			for j, ev := range item.Evidence {
				if ev.StartTimeSec < 0 {
					return nil, fmt.Errorf("%w: %s[%d].evidence[%d]: negative startTime",
						ErrLeadPrepValidationFailed, c.label, i, j)
				}
				if strings.TrimSpace(ev.Quote) == "" {
					return nil, fmt.Errorf("%w: %s[%d].evidence[%d]: empty quote",
						ErrLeadPrepValidationFailed, c.label, i, j)
				}
				if len(ev.Quote) > QuoteMaxChars {
					return nil, fmt.Errorf("%w: %s[%d].evidence[%d]: quote %d chars exceeds %d cap",
						ErrLeadPrepValidationFailed, c.label, i, j, len(ev.Quote), QuoteMaxChars)
				}
			}
		}
	}

	return &review, nil
}

// hasWord returns true iff `word` appears in `haystack` as a
// whole word (preceded + followed by a non-letter-or-digit
// character, OR at start/end of string). All comparison is
// done in lower-case; the caller MUST lower-case haystack.
//
// Used by the banned-vocabulary scan; avoids the regex
// compile overhead on the hot path. Catches "score" inside
// "ranking score" but not inside "underscore" / "scored" /
// "scoring" — those latter are intentional misses; if a
// future regression introduces "scoring" we'd add it to the
// banned list. Conservative defaults; safer than a regex
// engine that might surprise us.
func hasWord(haystack, word string) bool {
	if word == "" {
		return false
	}
	idx := 0
	for {
		off := strings.Index(haystack[idx:], word)
		if off < 0 {
			return false
		}
		start := idx + off
		end := start + len(word)
		before := byte(' ')
		if start > 0 {
			before = haystack[start-1]
		}
		after := byte(' ')
		if end < len(haystack) {
			after = haystack[end]
		}
		if !isWordChar(before) && !isWordChar(after) {
			return true
		}
		idx = end
	}
}

func isWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// stripJSONCodeFence removes a Markdown code-fence wrapper if
// present. Handles:
//
//	```json\n{...}\n```
//	```\n{...}\n```
//
// Returns the inner content (trimmed) on a successful unwrap;
// returns the original input (trimmed) otherwise. The intent is
// to be a robust forgiveness path for vendor output drift — the
// system prompt instructs the model to emit raw JSON; this
// fallback handles the Kimi-k2.5 observation that the model
// wraps its output in a fence anyway.
func stripJSONCodeFence(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	// Find the end of the opening fence line.
	nl := strings.Index(s, "\n")
	if nl < 0 {
		return s
	}
	openTag := strings.TrimSpace(s[3:nl])
	// Accept "json", "", or any single-token language tag.
	if openTag != "" && openTag != "json" && strings.ContainsAny(openTag, " \t") {
		return s
	}
	rest := s[nl+1:]
	end := strings.LastIndex(rest, "```")
	if end < 0 {
		return s
	}
	return strings.TrimSpace(rest[:end])
}

// ---- Evidence-anchor verifier (M3.4.2) ----

// LeadPrepEvidenceWindowSeconds is the ±tolerance applied to
// evidence.startTimeSec when locating the candidate transcript
// sentence. ±5s tolerates sub-second rounding drift between the
// model's quoted offset and the transcript's sentence boundary,
// AND the model anchoring to a sentence one or two earlier/later
// in a tight back-and-forth exchange. Wider would invite genuine
// misanchors slipping through; tighter would reject legitimate
// drift. M3.4.2 §2 Layer A binding.
const LeadPrepEvidenceWindowSeconds = 5.0

// VerifyLeadPrepEvidenceAnchors walks every evidence entry in
// every category and verifies the quote anchors to a real
// transcript sentence within the time tolerance. Anchor rule
// (M3.4.2 §2):
//
//	for each evidence E:
//	    candidates = sentences where |s.startTimeSec - E.startTimeSec|
//	                 <= LeadPrepEvidenceWindowSeconds
//	    if any candidate s satisfies normalize(E.quote) is
//	      substring of normalize(s.text): accept
//	    else: reject whole response
//
// Fail-loud (M3.4.2 §2 binding): a single unanchored evidence
// rejects the entire response with ErrLeadPrepValidationFailed.
// No per-item silent drop — operator observability into model
// drift stays honest. The lead sees the standard 422 retry
// shape (same as banned-vocab rejection).
//
// Normalization (normalizeForAnchor below):
//   - ASCII lowercase
//   - strip Unicode P* punctuation (periods, commas, quotes,
//     em-dashes, ellipses, etc.)
//   - collapse runs of whitespace (incl. newlines) to one
//     space; trim ends.
//
// Why substring-of-sentence (not equality):
//   - the model may truncate a long sentence into a shorter
//     quote OR pick a clause out of verbose ASR
//   - exact equality would reject most real evidence
//
// Empty sentences slice: returns nil. An empty transcript means
// there's nothing to anchor against — but the earlier
// `len(transcript.Sentences) == 0` check in GenerateLeadPrep
// already bails the whole generation in that case. This is a
// belt-and-braces guard against a future caller path that
// skips that check.
func VerifyLeadPrepEvidenceAnchors(review *LeadPrepReview, sentences []FirefliesSentence) error {
	if review == nil {
		return fmt.Errorf("%w: nil review passed to verifier", ErrLeadPrepValidationFailed)
	}
	if len(sentences) == 0 {
		// No-op: GenerateLeadPrep already rejects empty
		// transcripts before this point. Returning nil keeps
		// the verifier composable in non-LLM call sites
		// (e.g. future re-verify-from-cache paths).
		return nil
	}
	// Pre-normalize every transcript sentence once. The verifier
	// then walks evidence entries and checks each one against
	// the cached normalized form within the time window. O(N*M)
	// where N = evidence count (small, capped by validator
	// rules) and M = sentence count (typically 50-2000).
	type normSentence struct {
		startTimeSec float64
		normText     string
	}
	norm := make([]normSentence, 0, len(sentences))
	for _, s := range sentences {
		norm = append(norm, normSentence{
			startTimeSec: s.StartTimeSec,
			normText:     normalizeForAnchor(s.Text),
		})
	}

	categories := []struct {
		name  string
		items []LeadPrepItem
	}{
		{"client_signals", review.ClientSignals},
		{"wins_to_reinforce", review.WinsToReinforce},
		{"follow_up_questions", review.FollowUpQuestions},
		{"possible_friction", review.PossibleFriction},
		{"unanswered_items", review.UnansweredItems},
		{"next_1_1_prompts", review.Next11Prompts},
	}

	for _, cat := range categories {
		for itemIdx, item := range cat.items {
			for evIdx, ev := range item.Evidence {
				normQuote := normalizeForAnchor(ev.Quote)
				if normQuote == "" {
					// Empty after normalization (was pure
					// punctuation or whitespace). Per-item
					// validator already rejected empty raw
					// quotes; this catches the
					// pathological "..." case.
					return fmt.Errorf("%w: quote anchor %s[%d].evidence[%d] empty after normalization",
						ErrLeadPrepValidationFailed, cat.name, itemIdx, evIdx)
				}
				anchored := false
				for _, ns := range norm {
					if absFloat(ns.startTimeSec-ev.StartTimeSec) > LeadPrepEvidenceWindowSeconds {
						continue
					}
					if strings.Contains(ns.normText, normQuote) {
						anchored = true
						break
					}
				}
				if !anchored {
					return fmt.Errorf("%w: quote anchor %s[%d].evidence[%d] (startTime=%.2f, quote=%q) does not match any transcript sentence within ±%.0fs",
						ErrLeadPrepValidationFailed,
						cat.name, itemIdx, evIdx,
						ev.StartTimeSec, ev.Quote,
						LeadPrepEvidenceWindowSeconds)
				}
			}
		}
	}
	return nil
}

// normalizeForAnchor applies the M3.4.2 normalization rule:
// lowercase, strip Unicode punctuation, collapse whitespace.
// Exported lowercased so tests can pin individual arms.
func normalizeForAnchor(s string) string {
	// Lowercase first so ToLower's Unicode-aware mappings see
	// the punctuation as-is (otherwise stripping smart-quotes
	// before lowercasing is fine, but consistent ordering
	// makes the rule trivially reasoned about).
	s = strings.ToLower(s)
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := true // true so leading whitespace is trimmed
	for _, r := range s {
		switch {
		case unicode.IsPunct(r):
			// Skip: stripped entirely. Substring match below
			// doesn't need word boundaries because we're
			// matching against the sentence's normalized text
			// which got the same treatment.
			continue
		case unicode.IsSpace(r):
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
		default:
			b.WriteRune(r)
			prevSpace = false
		}
	}
	out := b.String()
	if len(out) > 0 && out[len(out)-1] == ' ' {
		out = out[:len(out)-1]
	}
	return out
}

func absFloat(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

// ---- ReadLatestLeadPrep ----

// ReadLatestLeadPrepInput captures the read-side request shape.
type ReadLatestLeadPrepInput struct {
	ActorID       uuid.UUID
	MeetingID     uuid.UUID
	RequestID     uuid.UUID
	EncryptionKey string
}

// ReadLatestLeadPrepOutput is the success-path return.
type ReadLatestLeadPrepOutput struct {
	Review   LeadPrepReview
	Metadata LeadPrepMetadata
}

// ReadLatestLeadPrep loads the most recent NON-EXPIRED,
// NON-REDACTED review for a meeting under the caller's RLS
// scope. Audits the read via audit.ReadRecord (auth + delivery
// pair under purpose=call_review_view).
//
// Returns ErrLeadPrepNotFound when no qualifying row exists
// (no review generated yet OR all generated reviews are
// expired/redacted). The handler maps this to uniform 404.
//
// "Latest" = highest generated_at. If a lead generates twice
// in a 7-day window, only the most recent surfaces.
func ReadLatestLeadPrep(
	ctx context.Context, pool *pgxpool.Pool,
	in ReadLatestLeadPrepInput,
) (*ReadLatestLeadPrepOutput, error) {
	if in.ActorID == uuid.Nil || in.MeetingID == uuid.Nil || in.RequestID == uuid.Nil {
		return nil, errors.New("meetings: ReadLatestLeadPrep requires non-nil actor/meeting/request")
	}
	if in.EncryptionKey == "" {
		return nil, errors.New("meetings: ReadLatestLeadPrep requires EncryptionKey")
	}

	var (
		out       ReadLatestLeadPrepOutput
		found     bool
		bodyJSON  string
		subjectID uuid.UUID
	)

	decide := func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) {
		var decision audit.Decision
		err := runTx(ctx, pool, in.ActorID, "call_review_view", in.RequestID, func(tx pgx.Tx) error {
			if err := audit.BindCoachingKey(ctx, tx, in.EncryptionKey); err != nil {
				return err
			}
			// Check the actor is auth_active. Mirrors the
			// meetings.ReadMeeting pattern.
			var authActive bool
			err := tx.QueryRow(ctx,
				`SELECT auth_active FROM people WHERE id = $1`, in.ActorID,
			).Scan(&authActive)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && !authActive) {
				decision = audit.DenyInactiveAuth
				return nil
			}
			if err != nil {
				return fmt.Errorf("check actor: %w", err)
			}

			// Load the latest qualifying review. RLS scopes
			// to the lead's visibility under call_review_view.
			err = tx.QueryRow(ctx, `
				SELECT cr.id, cr.generated_at, cr.expires_at,
				       cr.provider, cr.model_id,
				       pgp_sym_decrypt(cr.body_encrypted, current_setting('app.coaching_key'))::text,
				       m.subject_person_id
				FROM meeting_call_reviews cr
				JOIN meeting_records m ON m.id = cr.meeting_record_id
				WHERE cr.meeting_record_id = $1
				  AND cr.status = 'ready'
				  AND cr.expires_at > NOW()
				ORDER BY cr.generated_at DESC
				LIMIT 1`,
				in.MeetingID,
			).Scan(&out.Metadata.ID, &out.Metadata.GeneratedAt, &out.Metadata.ExpiresAt,
				&out.Metadata.Provider, &out.Metadata.ModelID,
				&bodyJSON, &subjectID)
			if errors.Is(err, pgx.ErrNoRows) {
				decision = audit.DenyNoGrant
				return nil
			}
			if err != nil {
				return fmt.Errorf("load review: %w", err)
			}
			out.Metadata.MeetingID = in.MeetingID
			found = true
			decision = audit.Allow
			return nil
		})
		if err != nil {
			return "", audit.DeciderExtras{}, err
		}
		extras := audit.DeciderExtras{}
		if subjectID != uuid.Nil {
			extras.SubjectID = subjectID
		}
		// Override RecordID so the audit rows point at the
		// actual meeting_call_reviews.id, not the meeting_record
		// id the caller hands us. Matches the canonical pattern
		// from internal/coaching/review.go: the API boundary
		// identifies the target indirectly; the decider resolves
		// to the authoritative pointer; audit lands on the real
		// record. Only set on allow — on deny we have no review
		// row to point at, so the audit row keeps the seeded
		// meeting_id placeholder.
		if found && out.Metadata.ID != uuid.Nil {
			extras.RecordID = out.Metadata.ID
		}
		return decision, extras, nil
	}

	fetch := func(_ context.Context) (audit.Outcome, []byte, error) {
		if !found {
			return audit.Failed, nil, errors.New("meetings: ReadLatestLeadPrep fetcher invoked without body")
		}
		// Body is already loaded by the decider; the fetch
		// event simply records that delivery occurred. No
		// content flows here.
		return audit.Delivered, nil, nil
	}

	// RecordID is a placeholder here — when the decider finds a
	// qualifying review it overrides this with the actual
	// meeting_call_reviews.id via DeciderExtras before any audit
	// row is written. audit.ReadRequest requires a non-nil
	// RecordID at validate time, so we seed it with the
	// meeting id we already know. On deny paths (no review
	// loaded) the audit row records the meeting id the actor
	// attempted to access, which is the closest identifier we
	// have to "what was the attempt against."
	auditReq := audit.ReadRequest{
		ActorID:     in.ActorID,
		PurposeName: "call_review_view",
		RequestID:   in.RequestID,
		RecordType:  "meeting_call_review",
		RecordID:    in.MeetingID,
	}
	res, err := audit.ReadRecord(ctx, pool, auditReq, decide, fetch)
	if err != nil && res == nil {
		return nil, err
	}
	if !res.Decision.IsAllow() {
		return nil, ErrLeadPrepNotFound
	}
	if err := json.Unmarshal([]byte(bodyJSON), &out.Review); err != nil {
		return nil, fmt.Errorf("meetings: decode persisted lead-prep: %w", err)
	}
	return &out, err
}
