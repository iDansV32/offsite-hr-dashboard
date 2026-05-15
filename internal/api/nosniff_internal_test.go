package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// nosniff_internal_test.go — M5.x PR C.
//
// Pure-Go (no DB, no httptest server) coverage of
// apiPrefixNosniffMiddleware + isAPIPath. The integration
// tests in nosniff_test.go pin end-to-end behaviour against
// the live mux; this file pins the helper's contract on its
// own so a regression in the wiring fails at the unit level
// too.
//
// The middleware must:
//
//   * Set X-Content-Type-Options: nosniff for any request
//     addressed to /api (the bare prefix) or /api/<anything>,
//     INCLUDING non-canonical paths the stdlib http.ServeMux
//     redirects with a 307 before dispatch.
//   * NOT set the header for non-API paths, so /auth/login,
//     /pulse/{token}, /healthz, etc. are not pulled into the
//     API invariant without an explicit decision.
//   * Preserve every other header the inner handler writes.
//   * Propagate panics — recovery is a separate middleware's
//     job; this one stays narrow.

// TestAPIPrefixNosniffMiddleware_SetsForAPIPaths drives the
// middleware with the five status classes the chain can
// produce (200, 401, 403, 429, 500) AND with the canonical +
// non-canonical /api paths that should attract the header.
// The outer middleware does NOT care about status code; it
// sets the header before the inner handler runs.
func TestAPIPrefixNosniffMiddleware_SetsForAPIPaths(t *testing.T) {
	apiPaths := []string{
		"/api",                          // bare prefix; ServeMux 307s this to /api/
		"/api/",                         // canonical /api/ root
		"/api/me",                       // canonical handler path
		"/api/me/profile",               // nested handler path
		"/api//me",                      // non-canonical; ServeMux 307s
		"/api/../api/me",                // non-canonical; ServeMux 307s
		"/api/contractors/123/timeline", // deep path
	}
	statuses := []int{
		http.StatusOK,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusTooManyRequests,
		http.StatusTemporaryRedirect,
		http.StatusInternalServerError,
	}
	for _, path := range apiPaths {
		for _, status := range statuses {
			t.Run(path+"_"+http.StatusText(status), func(t *testing.T) {
				next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{}`))
				})
				wrapped := apiPrefixNosniffMiddleware(next)
				rec := httptest.NewRecorder()
				req := httptest.NewRequest("GET", path, nil)
				wrapped.ServeHTTP(rec, req)

				if rec.Code != status {
					t.Errorf("status = %d, want %d", rec.Code, status)
				}
				if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
					t.Errorf("path=%q status=%d: X-Content-Type-Options = %q, want nosniff", path, status, got)
				}
			})
		}
	}
}

// TestAPIPrefixNosniffMiddleware_SkipsNonAPIPaths asserts the
// middleware does NOT set nosniff for paths outside the /api
// surface. Adding the header to those surfaces is a separate
// decision; the middleware stays narrow so non-API routes
// don't get accidentally pulled into the invariant.
func TestAPIPrefixNosniffMiddleware_SkipsNonAPIPaths(t *testing.T) {
	nonAPIPaths := []string{
		"/",                  // root
		"/index.html",        // static
		"/auth/login",        // OAuth
		"/auth/callback",     // OAuth
		"/auth/logout",       // logout
		"/pulse/some-token",  // unauthenticated contractor surface
		"/invite/some-token", // unauthenticated invite landing
		"/healthz",           // liveness
		"/readyz",            // readiness
		"/apifoo",            // similar prefix but NOT /api: must not match
		"/api-docs",          // ditto
		"/apiv2/me",          // ditto
	}
	for _, path := range nonAPIPaths {
		t.Run(path, func(t *testing.T) {
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
			wrapped := apiPrefixNosniffMiddleware(next)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("GET", path, nil)
			wrapped.ServeHTTP(rec, req)

			if got := rec.Header().Get("X-Content-Type-Options"); got != "" {
				t.Errorf("path=%q: X-Content-Type-Options = %q, want empty (non-API path should not be pulled into the API nosniff invariant)", path, got)
			}
		})
	}
}

// TestIsAPIPath pins the path classification table directly so
// a regression in the helper fails at the smallest scope.
//
// Three categories of true-cases:
//  1. Raw match — the path AS RECEIVED is API-shaped.
//  2. Non-canonical raw match — path has /api/ prefix but
//     non-canonical interior (//, /../). Cleaning normalises
//     it to a /api/... target.
//  3. Cleaned match (PR C revision 3) — RAW path is NOT
//     /api-prefixed, but path.Clean(raw) IS. ServeMux emits
//     a 307 redirect to the cleaned /api/... form before
//     dispatch; that redirect response is still an API
//     response and must carry nosniff.
func TestIsAPIPath(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		// (1) API surface, raw match — true.
		{"/api", true},
		{"/api/", true},
		{"/api/me", true},
		{"/api/me/profile", true},
		{"/api/contractors/x", true},

		// (2) Non-canonical with /api/ prefix — raw match
		// still succeeds because the prefix is present
		// regardless of interior junk; cleaned form also
		// matches (defence in depth).
		{"/api//me", true},
		{"/api/../api/me", true},

		// (3) Clean-path matches — RAW path is NOT
		// /api-prefixed, but ServeMux cleans into /api/...
		// before dispatch. These were the gap revision 3
		// closes.
		{"//api/me", true},          // leading double slash
		{"/./api/me", true},         // leading current-dir
		{"/foo/../api/me", true},    // dotdot resolves to /api/me
		{"/a/b/../../api/me", true}, // deeper dotdot resolution
		{"//api", true},             // collapses to /api

		// Non-API — false.
		{"", false},
		{"/", false},
		{"/auth/login", false},
		{"/auth/callback", false},
		{"/pulse/some-token", false},
		{"/invite/some-token", false},
		{"/healthz", false},
		{"/readyz", false},
		{"/index.html", false},

		// Substring lookalikes — false. These would slip past
		// a naive `strings.HasPrefix(path, "/api")` check;
		// the `== "/api" || HasPrefix(path, "/api/")` shape
		// rejects them correctly, AND the cleaned form
		// (which equals the raw form for these) also rejects.
		{"/apifoo", false},
		{"/api-docs", false},
		{"/apiv2/me", false},
		{"/apib", false},
		// Cleaned form of a lookalike is still a lookalike.
		{"//apifoo", false},       // cleans to "/apifoo" — still false
		{"/./api-docs", false},    // cleans to "/api-docs" — still false
		{"/foo/../apifoo", false}, // cleans to "/apifoo" — still false
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			if got := isAPIPath(tc.path); got != tc.want {
				t.Errorf("isAPIPath(%q) = %v, want %v (cleaned=%q)", tc.path, got, tc.want, cleanForAPICheck(tc.path))
			}
		})
	}
}

// TestCleanForAPICheck pins the cleaning helper's exact output
// for the cases isAPIPath consumes. Keeps the dependency
// explicit so a future change to the cleaner (e.g. switching
// away from path.Clean) shows up here, not as a mysterious
// failure deeper in the wrap chain.
func TestCleanForAPICheck(t *testing.T) {
	cases := []struct {
		raw, want string
	}{
		// Identity cases (already canonical).
		{"/api", "/api"},
		{"/api/", "/api"}, // path.Clean strips trailing slash; OK for prefix check
		{"/api/me", "/api/me"},
		{"/healthz", "/healthz"},
		{"/apifoo", "/apifoo"},

		// Cleaning cases.
		{"//api/me", "/api/me"},
		{"/./api/me", "/api/me"},
		{"/foo/../api/me", "/api/me"},
		{"/a/b/../../api/me", "/api/me"},
		{"//api", "/api"},
		{"///api/me", "/api/me"},

		// Lookalikes — clean unchanged.
		{"//apifoo", "/apifoo"},
		{"/./api-docs", "/api-docs"},
		{"/foo/../apifoo", "/apifoo"},

		// Edges.
		{"", "/"},
		{"/", "/"},
		{"/.", "/"},
		{"/..", "/"},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			if got := cleanForAPICheck(tc.raw); got != tc.want {
				t.Errorf("cleanForAPICheck(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

// TestAPIPrefixNosniffMiddleware_PreservesInnerHeaders: setting
// nosniff must not clobber other headers the inner handler
// writes. Spot-checked with Content-Type (the one writeJSON
// sets) plus a representative custom header.
func TestAPIPrefixNosniffMiddleware_PreservesInnerHeaders(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("X-Request-Id", "test-123")
		w.WriteHeader(http.StatusOK)
	})
	wrapped := apiPrefixNosniffMiddleware(next)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/profile-photos/x/y.jpg", nil)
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

// TestAPIPrefixNosniffMiddleware_PanicPropagates: the nosniff
// middleware does NOT swallow panics — that's
// recoveryMiddleware's job. The test asserts the panic
// propagates so a future "while we're here, recover too"
// change would fail loudly here.
func TestAPIPrefixNosniffMiddleware_PanicPropagates(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(errors.New("boom"))
	})
	wrapped := apiPrefixNosniffMiddleware(next)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/anything", nil)

	defer func() {
		rec := recover()
		if rec == nil {
			t.Errorf("apiPrefixNosniffMiddleware swallowed a panic from the inner handler; that's recoveryMiddleware's responsibility, not this one")
		}
	}()
	wrapped.ServeHTTP(rec, req)
}
