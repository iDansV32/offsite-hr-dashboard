package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// json.go — M5.x PR C shared strict JSON decoder.
//
// Doc 2 (threat model) v1.4 "(M5.x PR C) API JSON request decoder
// accepts unknown / extra fields" and Doc 1 (design principles)
// "Locked hardening guarantees (M5.x PR C)" pin the contract:
// every API handler MUST decode request bodies through this
// helper.
//
// Three things this helper enforces that raw
// `json.NewDecoder(r.Body).Decode(&v)` does not:
//
//  1. DisallowUnknownFields — a JSON object carrying any field
//     not declared on the destination struct is rejected with
//     HTTP 400. Closes the over-binding hole: an old client (or
//     a malicious one) sending {"is_admin": true} against a
//     struct that later grows such a field is rejected at
//     decode time rather than silently bound.
//  2. MaxBytesReader — the request body is wrapped at the
//     transport layer with a 64 KiB cap. A body larger than
//     that fails fast at read time without exhausting memory.
//     If a future endpoint needs more, it must call
//     decodeJSONWithLimit explicitly and the larger cap should
//     be reviewed against Doc 2.
//  3. Sentinel errors — callers can distinguish "no body
//     present" from "body present but malformed" from "body
//     present but oversized," letting "best-effort" callsites
//     (optional-body endpoints) keep their no-body permissions
//     while becoming strict about what they accept WHEN a body
//     is present.

const (
	// defaultMaxBodyBytes is the 64 KiB cap applied by
	// decodeJSON. Empirically wider than any real
	// HR-dashboard request body in v0.5 — note bodies and
	// pulse free-text bodies are constrained server-side to
	// <8 KiB. Adjusting this value requires a Doc 2 review.
	defaultMaxBodyBytes = 64 * 1024
)

// Decode errors. Callers can distinguish via errors.Is so the
// handler picks the right HTTP response (400 invalid input vs
// 413 payload too large; or for "best-effort" callsites,
// silently treat ErrNoBody as "use defaults").
var (
	// ErrNoBody is returned when the request has no body
	// (Content-Length == 0 OR r.Body == http.NoBody). Strict
	// callsites should treat this as invalid_input; optional-
	// body callsites can ignore it and proceed with the zero
	// value of dst.
	ErrNoBody = errors.New("api: request has no body")

	// ErrBodyTooLarge is returned when MaxBytesReader's cap
	// trips. Handler should respond with HTTP 413.
	ErrBodyTooLarge = errors.New("api: request body exceeds size limit")

	// ErrMalformedJSON wraps any json.Decoder error that
	// indicates a syntactic / shape problem — unknown field,
	// type mismatch, trailing tokens, etc. Handler should
	// respond with HTTP 400.
	ErrMalformedJSON = errors.New("api: request body is not valid JSON")
)

// decodeJSON is the canonical decode entry point for API
// handlers. It enforces strict decoding (DisallowUnknownFields),
// caps the body at defaultMaxBodyBytes, and refuses trailing
// tokens after the JSON value.
//
// On success, dst is populated and the helper returns nil.
//
// Error mapping (use errors.Is to discriminate):
//
//   - ErrNoBody         — no body present. Strict handlers
//     should respond with invalid_input;
//     optional-body handlers can ignore
//     and continue with dst's zero value.
//   - ErrBodyTooLarge   — body exceeded the cap. HTTP 413
//     is appropriate.
//   - ErrMalformedJSON  — body parsed as JSON but failed
//     (unknown field, type mismatch,
//     trailing tokens, plain malformed).
//     HTTP 400.
//
// dst MUST be a non-nil pointer to a struct value.
//
// The helper expects to be called with a ResponseWriter so
// http.MaxBytesReader can install its 413 hook; in tests that
// do not have a real ResponseWriter, see decodeJSONReader.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	return decodeJSONWithLimit(w, r, dst, defaultMaxBodyBytes)
}

// decodeJSONWithLimit is the explicit-cap form. Use this only
// when an endpoint has been Doc 2 reviewed for a larger body
// (no such endpoint exists in v0.5; the helper exists so any
// future exception is a deliberate, single-callsite override).
func decodeJSONWithLimit(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) error {
	// MaxBytesReader's behavior on read past the cap:
	// installs a hook that, on first overflow, also calls
	// w.WriteHeader(413) IF the response is not yet written.
	// We rely on the error return for our own response
	// shaping, so we wrap then read.
	if r.Body == nil || r.Body == http.NoBody {
		return ErrNoBody
	}
	limited := http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(limited)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		// Empty body: io.EOF.
		if errors.Is(err, io.EOF) {
			return ErrNoBody
		}
		// MaxBytesReader cap tripped.
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return fmt.Errorf("%w: %d bytes (cap %d)", ErrBodyTooLarge, mbe.Limit, maxBytes)
		}
		return fmt.Errorf("%w: %v", ErrMalformedJSON, err)
	}
	// Reject ANY trailing content after the JSON value. This
	// catches:
	//   * a second JSON value:    {"a":1}{"b":2}
	//   * stray closing tokens:    {"a":1}]   /  {"a":1}}
	//   * arbitrary junk:          {"a":1}garbage
	//   * huge trailing whitespace (trips MaxBytesReader cap)
	//
	// Decoder.More() was originally used here but is NOT a
	// general trailing-input check — it reports whether more
	// elements exist in the CURRENT array / object scope being
	// streamed. At top level after a single decode it is false
	// for any input that isn't an explicit array/object
	// continuation, so things like `]` or `}` slip through.
	//
	// The correct shape is a second Decode pass: any successful
	// decode means there's a second JSON value, any decoder
	// error other than io.EOF means there's trailing junk or
	// the MaxBytesReader cap tripped on whitespace bytes. Only
	// io.EOF — clean end of input after the first value —
	// passes.
	var trailing json.RawMessage
	tailErr := dec.Decode(&trailing)
	switch {
	case tailErr == nil:
		return fmt.Errorf("%w: trailing JSON value after primary body", ErrMalformedJSON)
	case errors.Is(tailErr, io.EOF):
		// Clean end of input — the only passing shape.
	default:
		// MaxBytesReader cap tripped on trailing whitespace.
		var mbe *http.MaxBytesError
		if errors.As(tailErr, &mbe) {
			return fmt.Errorf("%w: %d bytes (cap %d) including trailing content", ErrBodyTooLarge, mbe.Limit, maxBytes)
		}
		return fmt.Errorf("%w: trailing content after JSON value (%v)", ErrMalformedJSON, tailErr)
	}
	return nil
}

// decodeJSONOptional is the "best-effort" form for endpoints
// where an empty body is intentionally accepted (e.g.
// POST /api/redaction-queue/{id}/reject — caller may omit the
// body; the route still executes with default values).
//
// Behavior:
//   - No body / empty body → returns nil, dst unchanged.
//   - Malformed JSON or oversized body → returns the same
//     errors as decodeJSON. Even "best-effort" callers should
//     reject a body that is malformed when present.
//
// The intent is to preserve the original "best-effort decode"
// semantics for empty bodies while making the present-but-
// malformed case loud, which closes the over-binding hole on
// every callsite uniformly.
func decodeJSONOptional(w http.ResponseWriter, r *http.Request, dst any) error {
	err := decodeJSON(w, r, dst)
	if errors.Is(err, ErrNoBody) {
		return nil
	}
	return err
}

// writeDecodeError maps the sentinel errors returned by
// decodeJSON / decodeJSONWithLimit to the canonical API error
// responses. Centralised so every handler treats decode
// failures uniformly.
//
// Caller pattern:
//
//	if err := decodeJSON(w, r, &req); err != nil {
//	    writeDecodeError(w, err)
//	    return
//	}
func writeDecodeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrBodyTooLarge):
		writeJSON(w, http.StatusRequestEntityTooLarge, APIError{
			Code:    codeInvalidInput,
			Message: "Request body exceeds the size limit.",
		})
	case errors.Is(err, ErrNoBody):
		writeInvalidInput(w, "Request body is required.")
	default:
		// ErrMalformedJSON and any other parser error.
		writeInvalidInput(w, "Body is not valid JSON.")
	}
}
