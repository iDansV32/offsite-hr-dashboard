package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// nosniff_internal_test.go — M5.x PR C revision.
//
// Pure-Go (no DB, no httptest server) coverage of
// apiNosniffMiddleware. The integration tests in
// nosniff_test.go pin end-to-end behaviour against the live
// /api chain; this file pins the helper's contract on its own
// so a regression in the wiring fails at the unit level too.
//
// The middleware must set X-Content-Type-Options: nosniff on
// EVERY response, regardless of what the inner handler does.
// Five status classes are exercised: the middleware short-
// circuit triplet (401, 403, 429), recoveryMiddleware's 500
// path, and handler-success 200.

func TestAPINosniffMiddleware_Synthetic_AllStatusCodes(t *testing.T) {
	cases := []struct {
		name   string
		status int
	}{
		{"200_success", http.StatusOK},
		{"401_unauthorized_from_session_check", http.StatusUnauthorized},
		{"403_forbidden_from_csrf_check", http.StatusForbidden},
		{"429_too_many_requests_from_rate_limit", http.StatusTooManyRequests},
		{"500_internal_server_error_from_panic_recovery", http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Synthetic inner handler that mimics a
				// middleware writer: sets a content type,
				// writes a status, writes a body. Critically
				// does NOT set nosniff itself — the wrap is
				// what's supposed to set it.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"code":"x","message":"x"}`))
			})

			wrapped := apiNosniffMiddleware(next)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("GET", "/api/anything", nil)
			wrapped.ServeHTTP(rec, req)

			if rec.Code != tc.status {
				t.Errorf("status = %d, want %d", rec.Code, tc.status)
			}
			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff (the middleware MUST set this even when the inner handler doesn't)", got)
			}
		})
	}
}

// TestAPINosniffMiddleware_PreservesInnerHeaders: setting
// nosniff must not clobber other headers the inner handler
// writes. Spot-checked with Content-Type (the one writeJSON
// sets) plus a representative custom header.
func TestAPINosniffMiddleware_PreservesInnerHeaders(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("X-Request-Id", "test-123")
		w.WriteHeader(http.StatusOK)
	})
	wrapped := apiNosniffMiddleware(next)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/anything", nil)
	wrapped.ServeHTTP(rec, req)

	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("nosniff missing: %q", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "image/jpeg" {
		t.Errorf("Content-Type clobbered: got %q, want image/jpeg", got)
	}
	if got := rec.Header().Get("X-Request-Id"); got != "test-123" {
		t.Errorf("X-Request-Id clobbered: got %q, want test-123", got)
	}
}

// TestAPINosniffMiddleware_PanicPropagates: the nosniff
// middleware does NOT swallow panics — that's recoveryMiddleware's
// job. We assert the panic propagates so the test would catch
// any future "while we're here, let me also recover" creep that
// would interfere with the panic-recovery semantics.
func TestAPINosniffMiddleware_PanicPropagates(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(errors.New("boom"))
	})
	wrapped := apiNosniffMiddleware(next)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/anything", nil)

	defer func() {
		rec := recover()
		if rec == nil {
			t.Errorf("apiNosniffMiddleware swallowed a panic from the inner handler; that's recoveryMiddleware's responsibility, not this one")
		}
	}()
	wrapped.ServeHTTP(rec, req)
}
