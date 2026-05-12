package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestNewMoonshotClient_RejectsEmptyConfig: boot-time
// fail-closed. Missing API key or API base → error.
func TestNewMoonshotClient_RejectsEmptyConfig(t *testing.T) {
	cases := []struct {
		name    string
		apiKey  string
		apiBase string
		wantErr string
	}{
		{"missing api key", "", "https://api.moonshot.ai/v1", "KIMI_API_KEY"},
		{"missing api base", "k-test", "", "KIMI_API_BASE"},
		{"both missing", "", "", "KIMI_API_KEY"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewMoonshotClient(tc.apiKey, tc.apiBase, 40)
			if err == nil {
				t.Fatalf("expected error for %+v", tc)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error %q should mention %q", err.Error(), tc.wantErr)
			}
		})
	}
}

// TestNewMoonshotClient_TimeoutDefaultsTo40s: a zero or
// negative timeout falls back to the documented default.
func TestNewMoonshotClient_TimeoutDefaultsTo40s(t *testing.T) {
	for _, ts := range []int{0, -1, -10} {
		c, err := NewMoonshotClient("k-test", "https://api.moonshot.ai/v1", ts)
		if err != nil {
			t.Fatalf("NewMoonshotClient(timeout=%d): %v", ts, err)
		}
		want := time.Duration(DefaultTimeoutSeconds) * time.Second
		if c.HTTPClient.Timeout != want {
			t.Errorf("timeout=%d → got %v, want %v", ts, c.HTTPClient.Timeout, want)
		}
	}
}

// TestNewMoonshotClient_StripsTrailingSlash: callers might
// configure KIMI_API_BASE with a trailing slash; we normalise
// so the constructed URL doesn't end up as ".../v1//chat/completions".
func TestNewMoonshotClient_StripsTrailingSlash(t *testing.T) {
	c, err := NewMoonshotClient("k-test", "https://api.moonshot.ai/v1/", 40)
	if err != nil {
		t.Fatalf("NewMoonshotClient: %v", err)
	}
	if c.APIBase != "https://api.moonshot.ai/v1" {
		t.Errorf("APIBase: got %q, want trailing-slash-stripped", c.APIBase)
	}
}

// TestChatComplete_HappyPath: a successful 200 with a single
// choice + usage produces a ChatResponse with the content,
// model echo, and token counts. Asserts the outbound request
// shape (URL, method, headers, body JSON) against an
// httptest.Server. This is the load-bearing test for the
// transport contract.
func TestChatComplete_HappyPath(t *testing.T) {
	var capturedReq *http.Request
	var capturedBody string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedReq = r
		body := make([]byte, r.ContentLength)
		r.Body.Read(body)
		capturedBody = string(body)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{
			"model": "kimi-k2.5",
			"choices": [{
				"message": {"role": "assistant", "content": "structured output"},
				"finish_reason": "stop"
			}],
			"usage": {"prompt_tokens": 123, "completion_tokens": 45, "total_tokens": 168}
		}`))
	}))
	defer srv.Close()

	c, err := NewMoonshotClient("k-test-key", srv.URL+"/v1", 5)
	if err != nil {
		t.Fatalf("NewMoonshotClient: %v", err)
	}

	resp, err := c.ChatComplete(context.Background(), ChatRequest{
		Model: "kimi-k2.5",
		Messages: []ChatMessage{
			{Role: "system", Content: "You are a helpful coach."},
			{Role: "user", Content: "Summarise."},
		},
		Temperature: 0.2,
	})
	if err != nil {
		t.Fatalf("ChatComplete: %v", err)
	}

	// Request shape.
	if capturedReq.Method != http.MethodPost {
		t.Errorf("method: got %s, want POST", capturedReq.Method)
	}
	if !strings.HasSuffix(capturedReq.URL.Path, "/v1/chat/completions") {
		t.Errorf("path: got %s, want suffix /v1/chat/completions", capturedReq.URL.Path)
	}
	if got := capturedReq.Header.Get("Authorization"); got != "Bearer k-test-key" {
		t.Errorf("auth header: got %q, want %q", got, "Bearer k-test-key")
	}
	if got := capturedReq.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("content-type: got %q", got)
	}

	// Body shape (decode + spot-check).
	var sent map[string]interface{}
	if err := json.Unmarshal([]byte(capturedBody), &sent); err != nil {
		t.Fatalf("decode sent body: %v", err)
	}
	if sent["model"] != "kimi-k2.5" {
		t.Errorf("sent model: got %v, want kimi-k2.5", sent["model"])
	}
	if msgs, ok := sent["messages"].([]interface{}); !ok || len(msgs) != 2 {
		t.Errorf("sent messages: got %v", sent["messages"])
	}
	if temp, ok := sent["temperature"].(float64); !ok || temp != 0.2 {
		t.Errorf("sent temperature: got %v", sent["temperature"])
	}

	// Response parsing.
	if resp.Content != "structured output" {
		t.Errorf("content: got %q", resp.Content)
	}
	if resp.Model != "kimi-k2.5" {
		t.Errorf("model echo: got %q", resp.Model)
	}
	if resp.Usage.PromptTokens != 123 || resp.Usage.CompletionTokens != 45 || resp.Usage.TotalTokens != 168 {
		t.Errorf("usage: got %+v", resp.Usage)
	}
}

// TestChatComplete_AuthFailureReturnsErrAuth: 401 → ErrAuth
// (sentinel). The lead-prep service maps this to a specific
// audit-row outcome class.
func TestChatComplete_AuthFailureReturnsErrAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
	}))
	defer srv.Close()

	c, _ := NewMoonshotClient("bad-key", srv.URL+"/v1", 5)
	_, err := c.ChatComplete(context.Background(), ChatRequest{
		Model:    "kimi-k2.5",
		Messages: []ChatMessage{{Role: "user", Content: "x"}},
	})
	if !errors.Is(err, ErrAuth) {
		t.Errorf("expected ErrAuth, got %v", err)
	}
}

// TestChatComplete_RateLimitReturnsErrRateLimit: 429 → sentinel
// so the caller can render a retryable message rather than a
// generic failure.
func TestChatComplete_RateLimitReturnsErrRateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"error":{"message":"rate limit exceeded"}}`))
	}))
	defer srv.Close()

	c, _ := NewMoonshotClient("k-test", srv.URL+"/v1", 5)
	_, err := c.ChatComplete(context.Background(), ChatRequest{
		Model:    "kimi-k2.5",
		Messages: []ChatMessage{{Role: "user", Content: "x"}},
	})
	if !errors.Is(err, ErrRateLimit) {
		t.Errorf("expected ErrRateLimit, got %v", err)
	}
}

// TestChatComplete_GenericHTTPErrorTruncatesBody: 500-class
// errors return a wrapped error that includes up to 256 chars
// of the body. Defence-in-depth — a vendor that ever started
// echoing prompt content in error bodies wouldn't dump the
// whole prompt to logs.
func TestChatComplete_GenericHTTPErrorTruncatesBody(t *testing.T) {
	longBody := strings.Repeat("X", 1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(longBody))
	}))
	defer srv.Close()

	c, _ := NewMoonshotClient("k-test", srv.URL+"/v1", 5)
	_, err := c.ChatComplete(context.Background(), ChatRequest{
		Model:    "kimi-k2.5",
		Messages: []ChatMessage{{Role: "user", Content: "x"}},
	})
	if err == nil {
		t.Fatal("expected error for 500")
	}
	if !strings.Contains(err.Error(), "vendor http 500") {
		t.Errorf("error should mention http status: %v", err)
	}
	if strings.Count(err.Error(), "X") > 260 {
		t.Errorf("error body not truncated: contains %d X's", strings.Count(err.Error(), "X"))
	}
}

// TestChatComplete_EmptyChoicesReturnsErrEmptyResponse: a 200
// with no choices[] OR empty content is treated as a generation
// failure (no model output to validate against).
func TestChatComplete_EmptyChoicesReturnsErrEmptyResponse(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "empty choices array",
			body: `{"model":"kimi-k2.5","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":0,"total_tokens":1}}`,
		},
		{
			name: "empty content string",
			body: `{"model":"kimi-k2.5","choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":0,"total_tokens":1}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, _ := NewMoonshotClient("k-test", srv.URL+"/v1", 5)
			_, err := c.ChatComplete(context.Background(), ChatRequest{
				Model:    "kimi-k2.5",
				Messages: []ChatMessage{{Role: "user", Content: "x"}},
			})
			if !errors.Is(err, ErrEmptyResponse) {
				t.Errorf("expected ErrEmptyResponse, got %v", err)
			}
		})
	}
}

// TestChatComplete_ContextCancelReturnsErrTimeout: a context
// cancelled before / during the request maps to ErrTimeout
// (sentinel). The lead-prep service's audit row will record
// outcome='timeout' for this class.
//
// Handler uses select on both its own timer AND the request
// context so it never blocks past the test's lifetime — a
// pure <-r.Context().Done() works in theory but can race
// with the httptest.Server's shutdown sequence.
func TestChatComplete_ContextCancelReturnsErrTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
			// Safety net: should never reach here in this test.
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
			// Client cancelled; let the handler return so the
			// server can shut down cleanly when the test ends.
			return
		}
	}))
	defer srv.Close()

	c, _ := NewMoonshotClient("k-test", srv.URL+"/v1", 5)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := c.ChatComplete(ctx, ChatRequest{
		Model:    "kimi-k2.5",
		Messages: []ChatMessage{{Role: "user", Content: "x"}},
	})
	if !errors.Is(err, ErrTimeout) {
		t.Errorf("expected ErrTimeout, got %v", err)
	}
}

// TestChatComplete_RejectsInvalidRequest: empty model or empty
// messages refuses before any HTTP call.
func TestChatComplete_RejectsInvalidRequest(t *testing.T) {
	c, _ := NewMoonshotClient("k-test", "https://api.moonshot.ai/v1", 40)

	// Empty model.
	_, err := c.ChatComplete(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: "x"}},
	})
	if err == nil || !strings.Contains(err.Error(), "Model") {
		t.Errorf("empty Model: expected validation error, got %v", err)
	}

	// Empty messages.
	_, err = c.ChatComplete(context.Background(), ChatRequest{
		Model: "kimi-k2.5",
	})
	if err == nil || !strings.Contains(err.Error(), "message") {
		t.Errorf("empty Messages: expected validation error, got %v", err)
	}
}

// TestFakeClient_RecordsCallsAndReturnsCannedResponse: the
// FakeClient used by service-layer tests records every
// ChatComplete call and returns the pre-configured response.
// Covers the two main patterns the Stage 4 service tests will
// use: canned success and canned error.
func TestFakeClient_RecordsCallsAndReturnsCannedResponse(t *testing.T) {
	t.Run("happy path", func(t *testing.T) {
		fake := &FakeClient{
			Response: ChatResponse{
				Content: "canned",
				Model:   "kimi-k2.5",
				Usage:   Usage{PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3},
			},
		}
		req := ChatRequest{
			Model:    "kimi-k2.5",
			Messages: []ChatMessage{{Role: "user", Content: "hi"}},
		}
		resp, err := fake.ChatComplete(context.Background(), req)
		if err != nil {
			t.Fatalf("FakeClient: %v", err)
		}
		if resp.Content != "canned" {
			t.Errorf("content: got %q", resp.Content)
		}
		if len(fake.Calls) != 1 {
			t.Fatalf("calls: got %d, want 1", len(fake.Calls))
		}
		if fake.Calls[0].Model != "kimi-k2.5" {
			t.Errorf("recorded model: got %q", fake.Calls[0].Model)
		}
	})

	t.Run("canned error", func(t *testing.T) {
		fake := &FakeClient{Err: ErrRateLimit}
		_, err := fake.ChatComplete(context.Background(), ChatRequest{
			Model:    "kimi-k2.5",
			Messages: []ChatMessage{{Role: "user", Content: "x"}},
		})
		if !errors.Is(err, ErrRateLimit) {
			t.Errorf("expected ErrRateLimit, got %v", err)
		}
	})

	t.Run("OnCall observes per-call number", func(t *testing.T) {
		// OnCall is invoked AFTER the call is appended to
		// Calls, so n = len(Calls) at that point. The hook
		// runs before the return statement reads Response/Err,
		// which means OnCall mutations DO affect the current
		// call's return — useful for "fail the third call"
		// patterns at the service-test layer.
		fake := &FakeClient{Response: ChatResponse{Content: "ok"}}
		var seen []int
		fake.OnCall = func(n int, _ ChatRequest) {
			seen = append(seen, n)
			if n == 2 {
				fake.Err = ErrRateLimit
			}
		}
		req := ChatRequest{Model: "kimi-k2.5", Messages: []ChatMessage{{Role: "user", Content: "x"}}}

		if _, err := fake.ChatComplete(context.Background(), req); err != nil {
			t.Errorf("call 1: got %v", err)
		}
		if _, err := fake.ChatComplete(context.Background(), req); !errors.Is(err, ErrRateLimit) {
			t.Errorf("call 2 (OnCall flipped to ErrRateLimit): got %v", err)
		}
		// Call 3: Err is still set from OnCall on call 2.
		if _, err := fake.ChatComplete(context.Background(), req); !errors.Is(err, ErrRateLimit) {
			t.Errorf("call 3 (Err persists from prior OnCall): got %v", err)
		}
		if len(seen) != 3 || seen[0] != 1 || seen[1] != 2 || seen[2] != 3 {
			t.Errorf("OnCall sequence: got %v, want [1 2 3]", seen)
		}
	})
}
