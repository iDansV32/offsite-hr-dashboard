// Package llm wraps the analytical-model vendor's API in a thin
// Go client so the rest of the dashboard can compose prompts +
// parse outputs without touching transport details.
//
// Vendor: Moonshot AI / Kimi K-series. The API is OpenAI-
// compatible (chat completions shape with /v1 base), so the
// client looks like a minimal OpenAI client. If the dashboard
// ever switches vendors, the Client interface stays; only the
// MoonshotClient implementation gets replaced.
//
// What this package does NOT do:
//   - Prompt construction. The lead-prep service owns prompts.
//   - Output validation. The lead-prep service runs the
//     "no evidence, no item" rule + the banned-vocabulary scan
//     against the parsed response.
//   - Posture gating. The handler layer checks gateStatus()
//     before calling this package.
//   - Persistence. Responses are returned in process memory;
//     the caller decides what (if anything) to store.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// maxLLMResponseBytes caps how much of a single chat-completion HTTP
// response is read into memory. Completions are bounded by MaxTokens
// (tens of KB of text), so 16 MiB is far above any real response while
// still bounding a runaway or garbage body — without a cap, io.ReadAll
// on a hostile/oversized response can exhaust the (single-replica)
// process (REL-002).
const maxLLMResponseBytes = 16 << 20 // 16 MiB

// readLimited reads up to maxBytes from r and returns an error if the
// source would exceed it, so an oversized response fails fast instead of
// being read unboundedly into memory. The +1 read distinguishes "exactly
// at the cap" (allowed) from "over the cap" (rejected). Mirrors the
// helper of the same name in internal/meetings (kept per-package rather
// than introducing a shared util package for one small function).
func readLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("response exceeded %d-byte limit", maxBytes)
	}
	return body, nil
}

// ChatMessage is one element of a chat-completion request.
// Role is "system", "user", or "assistant". Content is the
// message text.
type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ChatRequest is the input to a chat-completion call. Mirrors
// the OpenAI Chat Completions API shape that Moonshot/Kimi
// supports. Only the fields the dashboard actually uses are
// represented — Temperature can drive determinism in tests, and
// additional fields can be added when a future feature needs
// them.
//
// Model is REQUIRED at request time. The lead-prep service
// passes the model id configured in the env (KIMI_MODEL) which
// MUST match the value pinned in providers/moonshot/posture.md's
// model_id frontmatter. The M3.0a CI gate refuses a deploy that
// has a mismatch; this struct trusts the gate.
type ChatRequest struct {
	Model       string        `json:"model"`
	Messages    []ChatMessage `json:"messages"`
	Temperature float64       `json:"temperature,omitempty"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
}

// ChatResponse is the parsed result. We project only the fields
// the lead-prep service actually needs: the assistant's text
// content and token usage for cost / quota monitoring. The raw
// JSON's choices[] array is unwrapped into the first choice
// (Moonshot always returns at least one when the request
// succeeded; we surface zero-choice responses as ErrEmptyResponse
// so a future regression doesn't silently produce empty
// lead-prep artifacts).
type ChatResponse struct {
	Content string
	Model   string
	Usage   Usage
}

// Usage carries the token-count tuple. PromptTokens are the
// input; CompletionTokens are the model's output;
// TotalTokens = sum. Logged per generation by the lead-prep
// service for cost observability.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
}

// Client is the interface the lead-prep service depends on. The
// production implementation is MoonshotClient; tests use
// FakeClient. The interface is deliberately tiny — one method —
// so future vendor swaps don't require interface-wide changes.
type Client interface {
	// ChatComplete sends a single chat-completion request and
	// returns the parsed response. Errors are sentinel where
	// useful (ErrAuth, ErrRateLimit, ErrTimeout, ErrEmptyResponse);
	// other failure classes return a wrapped generic error so the
	// caller can decide whether to retry or fail the cycle.
	ChatComplete(ctx context.Context, req ChatRequest) (ChatResponse, error)
}

// ---- Sentinel errors ----
//
// Callers use errors.Is to distinguish these. The lead-prep
// service maps them to specific audit-row outcomes and HTTP
// status codes.

var (
	// ErrAuth — 401 from the vendor. The API key is wrong or
	// revoked. Operator action required; retrying doesn't help.
	ErrAuth = errors.New("llm: vendor auth failed")

	// ErrRateLimit — 429 from the vendor. The lead-prep service
	// surfaces this to the lead with a "try again in a moment"
	// message rather than logging it as a generic failure.
	ErrRateLimit = errors.New("llm: vendor rate limited")

	// ErrTimeout — context.DeadlineExceeded or context.Canceled
	// during the call. Same class as the Fireflies timeout
	// classify in meetings.LoadTranscript.
	ErrTimeout = errors.New("llm: vendor request timed out")

	// ErrEmptyResponse — vendor returned 200 but with an empty
	// choices[] array or empty content. Treat as a generation
	// failure (no model output to validate against).
	ErrEmptyResponse = errors.New("llm: vendor returned empty response")
)

// MoonshotClient is the OpenAI-compatible HTTP+JSON client for
// Moonshot's Kimi API. Configured via env at boot:
//
//	KIMI_API_KEY=<key>
//	KIMI_API_BASE=https://api.moonshot.ai/v1
//	KIMI_MODEL=<the-model-id; same string as the posture's model_id>
//	KIMI_TIMEOUT_S=40
//
// Same env convention as the operator's existing webexec
// integration; one secret, two consumers.
type MoonshotClient struct {
	APIKey     string
	APIBase    string
	HTTPClient *http.Client
}

// NewMoonshotClient validates the required config + builds the
// underlying http.Client with the configured timeout. The
// timeout applies to the full request lifecycle (connection +
// body read). A timeout of zero is treated as 40 seconds
// (DefaultTimeoutSeconds).
//
// APIBase is the full base URL including the /v1 segment, e.g.
// "https://api.moonshot.ai/v1". The client appends
// "/chat/completions" for each call. Returns an error if either
// APIKey or APIBase is empty — boot-time fail-closed.
func NewMoonshotClient(apiKey, apiBase string, timeoutSeconds int) (*MoonshotClient, error) {
	if apiKey == "" {
		return nil, errors.New("llm: KIMI_API_KEY is required")
	}
	if apiBase == "" {
		return nil, errors.New("llm: KIMI_API_BASE is required")
	}
	if timeoutSeconds <= 0 {
		timeoutSeconds = DefaultTimeoutSeconds
	}
	return &MoonshotClient{
		APIKey:     apiKey,
		APIBase:    strings.TrimRight(apiBase, "/"),
		HTTPClient: &http.Client{Timeout: time.Duration(timeoutSeconds) * time.Second},
	}, nil
}

// DefaultTimeoutSeconds matches the operator's webexec value
// (KIMI_TIMEOUT_S=40 in /Users/ivandans/offsite/webexec/.env.example).
// Lead-prep generation involves several thousand tokens of input
// + output; 40s is a reasonable upper bound. Configurable per
// deploy via KIMI_TIMEOUT_S.
const DefaultTimeoutSeconds = 40

// ChatComplete implements the Client contract. Sends a JSON
// POST to {APIBase}/chat/completions with Bearer auth, parses
// the response, and returns the first choice's content + token
// usage.
//
// Error classification:
//   - context.DeadlineExceeded / Canceled  → ErrTimeout
//   - HTTP 401                              → ErrAuth
//   - HTTP 429                              → ErrRateLimit
//   - HTTP 2xx with empty choices[]/content → ErrEmptyResponse
//   - HTTP 2xx with valid content           → no error
//   - Any other transport / parse failure   → wrapped fmt.Errorf
//
// The body content is NEVER logged from this client — that's
// the lead-prep service's audit + log responsibility, and it
// handles redaction. This client logs nothing.
func (c *MoonshotClient) ChatComplete(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	if req.Model == "" {
		return ChatResponse{}, errors.New("llm: ChatRequest requires Model")
	}
	if len(req.Messages) == 0 {
		return ChatResponse{}, errors.New("llm: ChatRequest requires at least one message")
	}

	body, err := json.Marshal(req)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("llm: marshal request: %w", err)
	}

	url := c.APIBase + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return ChatResponse{}, fmt.Errorf("llm: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)

	resp, err := c.HTTPClient.Do(httpReq)
	if err != nil {
		// Net/transport error — classify timeout vs generic.
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return ChatResponse{}, ErrTimeout
		}
		return ChatResponse{}, fmt.Errorf("llm: post vendor: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := readLimited(resp.Body, maxLLMResponseBytes)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("llm: read response: %w", err)
	}

	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return ChatResponse{}, ErrAuth
	case resp.StatusCode == http.StatusTooManyRequests:
		return ChatResponse{}, ErrRateLimit
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		// Generic non-2xx. The body MAY contain a vendor error
		// message; we include up to 256 chars for diagnostic
		// context but no more (the body could echo prompt text
		// in a future API change, and we don't want to log that
		// through a different path).
		return ChatResponse{}, fmt.Errorf("llm: vendor http %d: %s",
			resp.StatusCode, truncate(string(respBody), 256))
	}

	var parsed chatCompletionsResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return ChatResponse{}, fmt.Errorf("llm: decode response: %w", err)
	}
	if len(parsed.Choices) == 0 || parsed.Choices[0].Message.Content == "" {
		return ChatResponse{}, ErrEmptyResponse
	}
	return ChatResponse{
		Content: parsed.Choices[0].Message.Content,
		Model:   parsed.Model,
		Usage: Usage{
			PromptTokens:     parsed.Usage.PromptTokens,
			CompletionTokens: parsed.Usage.CompletionTokens,
			TotalTokens:      parsed.Usage.TotalTokens,
		},
	}, nil
}

// chatCompletionsResponse is the OpenAI-compatible response
// wire shape. Moonshot/Kimi returns this structure verbatim;
// we project into ChatResponse with only the fields the
// lead-prep service consumes.
type chatCompletionsResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// ---- FakeClient ----

// FakeClient is the test double. Tests configure the canned
// response or canned error; FakeClient records each ChatComplete
// call so assertions can check the request shape (model id,
// messages, temperature).
type FakeClient struct {
	Response ChatResponse
	Err      error
	Calls    []ChatRequest
	// OnCall, if non-nil, is invoked synchronously per call.
	// Tests use it to mutate Response/Err between calls (e.g.,
	// simulate "first call rate-limited, second call succeeds").
	OnCall func(call int, req ChatRequest)
}

// ChatComplete records the call + returns the configured
// response/error. Single-threaded test execution is assumed
// (no mutex; the production scheduler/handler calls this
// synchronously per generation).
func (f *FakeClient) ChatComplete(_ context.Context, req ChatRequest) (ChatResponse, error) {
	f.Calls = append(f.Calls, req)
	if f.OnCall != nil {
		f.OnCall(len(f.Calls), req)
	}
	return f.Response, f.Err
}

// Compile-time check.
var _ Client = (*MoonshotClient)(nil)
var _ Client = (*FakeClient)(nil)
