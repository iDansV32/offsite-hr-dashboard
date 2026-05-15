package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// json_test.go — M5.x PR C.
//
// Pure-Go (no DB) coverage of the decodeJSON / decodeJSONOptional
// / writeDecodeError contract pinned in Doc 1 (design principles)
// "Locked hardening guarantees (M5.x PR C)":
//
//   - DisallowUnknownFields rejects extra JSON keys.
//   - http.MaxBytesReader caps bodies at 64 KiB by default.
//   - ErrNoBody / ErrBodyTooLarge / ErrMalformedJSON discriminate
//     so handlers can shape the right HTTP response.
//   - decodeJSONOptional swallows ErrNoBody (empty body OK) but
//     still rejects malformed-when-present (the closed hole).
//
// These run on every CI pass and need no migration / DB.

type decodeTestPayload struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

func makeRequest(body string) (*http.Request, *httptest.ResponseRecorder) {
	r := httptest.NewRequest("POST", "/x", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r, httptest.NewRecorder()
}

// TestDecodeJSON_HappyPath: a well-formed body decodes cleanly
// and dst is populated.
func TestDecodeJSON_HappyPath(t *testing.T) {
	r, w := makeRequest(`{"name": "ada", "count": 7}`)
	var dst decodeTestPayload
	if err := decodeJSON(w, r, &dst); err != nil {
		t.Fatalf("happy path returned err: %v", err)
	}
	if dst.Name != "ada" || dst.Count != 7 {
		t.Errorf("dst = %+v, want {ada 7}", dst)
	}
}

// TestDecodeJSON_UnknownField rejects an unknown JSON key. This
// is the core PR C invariant: old clients sending extra fields
// (or attacker-shaped requests with privilege bits) cannot
// silently bind.
func TestDecodeJSON_UnknownField(t *testing.T) {
	r, w := makeRequest(`{"name": "ada", "is_admin": true}`)
	var dst decodeTestPayload
	err := decodeJSON(w, r, &dst)
	if err == nil {
		t.Fatal("expected error on unknown field, got nil")
	}
	if !errors.Is(err, ErrMalformedJSON) {
		t.Errorf("err = %v, want errors.Is(err, ErrMalformedJSON)", err)
	}
	// dst should be partially populated up to the unknown
	// field (Go's decoder doesn't unwind), but that's OK
	// because the caller bails on the error before reading
	// dst. We still assert it didn't somehow bind is_admin
	// — there's no such field on the struct, so it can't.
}

// TestDecodeJSON_MalformedJSON: not-JSON or syntactically
// invalid JSON.
func TestDecodeJSON_MalformedJSON(t *testing.T) {
	cases := []string{
		`{`,
		`not json at all`,
		`{"name": "ada"`, // missing closing brace
		`{"name": 123}`,  // type mismatch
	}
	for _, body := range cases {
		t.Run(body, func(t *testing.T) {
			r, w := makeRequest(body)
			var dst decodeTestPayload
			err := decodeJSON(w, r, &dst)
			if err == nil {
				t.Errorf("body=%q: expected error, got nil", body)
				return
			}
			if !errors.Is(err, ErrMalformedJSON) {
				t.Errorf("body=%q: err = %v, want ErrMalformedJSON", body, err)
			}
		})
	}
}

// TestDecodeJSON_EmptyBody returns ErrNoBody so the caller can
// distinguish "no body present" from "body present but
// malformed."
func TestDecodeJSON_EmptyBody(t *testing.T) {
	// http.NoBody is the sentinel httptest uses for an
	// explicitly-empty body.
	r := httptest.NewRequest("POST", "/x", http.NoBody)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	var dst decodeTestPayload
	err := decodeJSON(w, r, &dst)
	if !errors.Is(err, ErrNoBody) {
		t.Errorf("err = %v, want ErrNoBody", err)
	}
}

// TestDecodeJSON_EmptyStringBody: a body that is a literal
// empty string also produces ErrNoBody (EOF on first read).
func TestDecodeJSON_EmptyStringBody(t *testing.T) {
	r, w := makeRequest(``)
	var dst decodeTestPayload
	err := decodeJSON(w, r, &dst)
	if !errors.Is(err, ErrNoBody) {
		t.Errorf("err = %v, want ErrNoBody", err)
	}
}

// TestDecodeJSON_TrailingTokens rejects content after the JSON
// value. Catches a "smuggling" shape where a client appends
// extra junk after a valid object.
//
// Post-PR-C-revision: the trailing-input check is a second
// Decode requiring io.EOF (Decoder.More() is not a general
// trailing-token check — it returns true only for continuation
// inside an array/object scope, so stray `]` or `}` slip past
// it). Cases below cover each shape the reviewer named:
//   - stray closing tokens (], })
//   - arbitrary junk
//   - a second JSON value
//   - huge trailing whitespace (trips MaxBytesReader cap)
//   - valid single value still passes
func TestDecodeJSON_TrailingTokens(t *testing.T) {
	rejectCases := []struct {
		name string
		body string
		// wantErr names the sentinel we expect. Most trailing
		// shapes are ErrMalformedJSON; the huge-whitespace case
		// trips MaxBytesReader and surfaces as ErrBodyTooLarge.
		wantErr error
	}{
		{
			name:    "trailing garbage text",
			body:    `{"name": "ada"} extra garbage`,
			wantErr: ErrMalformedJSON,
		},
		{
			name:    "trailing close-bracket",
			body:    `{"name": "ada"}]`,
			wantErr: ErrMalformedJSON,
		},
		{
			name:    "trailing close-brace",
			body:    `{"name": "ada"}}`,
			wantErr: ErrMalformedJSON,
		},
		{
			name:    "second JSON object",
			body:    `{"name": "ada"}{"name": "lovelace"}`,
			wantErr: ErrMalformedJSON,
		},
		{
			name:    "second JSON scalar",
			body:    `{"name": "ada"} 42`,
			wantErr: ErrMalformedJSON,
		},
		{
			name:    "trailing huge whitespace trips cap",
			body:    `{"name": "ada"}` + strings.Repeat(" ", 70*1024),
			wantErr: ErrBodyTooLarge,
		},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			r, w := makeRequest(tc.body)
			var dst decodeTestPayload
			err := decodeJSON(w, r, &dst)
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("err = %v, want errors.Is(err, %v)", err, tc.wantErr)
			}
		})
	}

	// Control case: a single well-formed value with only
	// insignificant trailing whitespace must still decode
	// cleanly. The second Decode pass should see io.EOF.
	t.Run("single value with trailing newline passes", func(t *testing.T) {
		r, w := makeRequest(`{"name": "ada", "count": 1}` + "\n  \t\n")
		var dst decodeTestPayload
		if err := decodeJSON(w, r, &dst); err != nil {
			t.Errorf("single value + whitespace should decode: %v", err)
		}
		if dst.Name != "ada" || dst.Count != 1 {
			t.Errorf("dst = %+v, want {ada 1}", dst)
		}
	})
}

// TestDecodeJSON_BodyTooLarge: a body exceeding the 64 KiB
// default cap returns ErrBodyTooLarge.
func TestDecodeJSON_BodyTooLarge(t *testing.T) {
	// 70 KiB of valid-but-oversized JSON.
	huge := strings.Repeat("a", 70*1024)
	body := `{"name": "` + huge + `"}`
	r, w := makeRequest(body)
	var dst decodeTestPayload
	err := decodeJSON(w, r, &dst)
	if err == nil {
		t.Fatal("expected ErrBodyTooLarge, got nil")
	}
	if !errors.Is(err, ErrBodyTooLarge) {
		t.Errorf("err = %v, want errors.Is(err, ErrBodyTooLarge)", err)
	}
}

// TestDecodeJSON_RespectsExplicitLimit: decodeJSONWithLimit
// honours a custom cap. Used to confirm the cap is parameterised
// (so any future endpoint that genuinely needs more KiB can
// override after Doc 2 review).
func TestDecodeJSON_RespectsExplicitLimit(t *testing.T) {
	body := `{"name": "ada", "count": 1}` // ~30 bytes
	r, w := makeRequest(body)
	var dst decodeTestPayload
	// Cap at 10 bytes — well under the body. Should fail.
	if err := decodeJSONWithLimit(w, r, &dst, 10); !errors.Is(err, ErrBodyTooLarge) {
		t.Errorf("cap=10 on %d-byte body: err = %v, want ErrBodyTooLarge", len(body), err)
	}
}

// TestDecodeJSONOptional_SwallowsEmptyBody: best-effort path
// returns nil on an empty body so the caller proceeds with dst's
// zero value.
func TestDecodeJSONOptional_SwallowsEmptyBody(t *testing.T) {
	r, w := makeRequest(``)
	var dst decodeTestPayload
	if err := decodeJSONOptional(w, r, &dst); err != nil {
		t.Errorf("empty body should be nil error, got %v", err)
	}
	// dst should be zero value.
	if dst.Name != "" || dst.Count != 0 {
		t.Errorf("dst on empty body = %+v, want zero", dst)
	}
}

// TestDecodeJSONOptional_RejectsMalformedWhenPresent: the PR C
// hardening — empty body is allowed, but a body that IS present
// must be valid. This closes the silent-decode-failure hole the
// "_ = json.NewDecoder(...).Decode(&req)" pattern had.
func TestDecodeJSONOptional_RejectsMalformedWhenPresent(t *testing.T) {
	r, w := makeRequest(`{"name": "ada", "is_admin": true}`)
	var dst decodeTestPayload
	err := decodeJSONOptional(w, r, &dst)
	if err == nil {
		t.Fatal("expected error on unknown field even in best-effort mode, got nil")
	}
	if !errors.Is(err, ErrMalformedJSON) {
		t.Errorf("err = %v, want ErrMalformedJSON", err)
	}
}

// TestWriteDecodeError_MapsCorrectly: each sentinel maps to its
// expected HTTP status code.
func TestWriteDecodeError_MapsCorrectly(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
	}{
		{"too large", ErrBodyTooLarge, http.StatusRequestEntityTooLarge},
		{"no body", ErrNoBody, http.StatusBadRequest},
		{"malformed", ErrMalformedJSON, http.StatusBadRequest},
		{"unknown", errors.New("some other error"), http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			writeDecodeError(w, tc.err)
			if w.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tc.wantStatus)
			}
			// Body should be a JSON APIError envelope.
			if !strings.HasPrefix(w.Body.String(), `{"code":`) {
				t.Errorf("body = %q, want JSON APIError envelope", w.Body.String())
			}
			// nosniff must be set (propagates via writeJSON).
			if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}
		})
	}
}

// TestWriteJSON_SetsNosniff: pin the nosniff header on the
// shared response writer. Propagates to every error helper
// (writeNotFound / writeInvalidInput / etc.) and every
// success-shape callsite that routes through writeJSON.
func TestWriteJSON_SetsNosniff(t *testing.T) {
	w := httptest.NewRecorder()
	writeJSON(w, http.StatusOK, map[string]string{"ok": "true"})
	if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff (Doc 1 PR C hardening guarantee)", got)
	}
	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
}

// TestWriteJSON_NosniffOnEveryStatusCode: the header is set
// regardless of which status the helper writes. Quick coverage
// for the canonical error helpers that route through writeJSON.
func TestWriteJSON_NosniffOnEveryStatusCode(t *testing.T) {
	cases := []struct {
		name string
		fn   func(http.ResponseWriter)
	}{
		{"writeNotFound", func(w http.ResponseWriter) { writeNotFound(w) }},
		{"writeInvalidInput", func(w http.ResponseWriter) { writeInvalidInput(w, "x") }},
		{"writeUnauthenticated", func(w http.ResponseWriter) { writeUnauthenticated(w) }},
		{"writeServerError", func(w http.ResponseWriter) { writeServerError(w, errors.New("x")) }},
		{"writeConflict", func(w http.ResponseWriter) { writeConflict(w, "x", "y") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			tc.fn(w)
			if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("%s did not set nosniff", tc.name)
			}
		})
	}
}
