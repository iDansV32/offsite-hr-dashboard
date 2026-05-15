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

// TestIsAPIRequestPath pins the *url.URL-level predicate, which
// (PR C revision 4) considers BOTH the decoded path (u.Path) and
// the escaped path (u.EscapedPath()).
//
// The escaped-path branch exists because net/http's ServeMux
// canonicalization operates on the escaped form: "%2f" stays
// opaque inside a segment so a "/..", "//", or "/." earlier in
// the path can collapse a whole "a%2fb" run into nothing during
// cleaning. A predicate that looked only at u.Path would miss
// requests whose decoded form is non-API but whose escaped form
// cleans into /api/... — ServeMux 307s them, the response IS an
// API redirect, and it must carry nosniff.
//
// The empirical anchor for the headline case in this table:
//
//	GET /a%2fb/../api/me
//	    u.Path           = "/a/b/../api/me"
//	    cleaned(u.Path)  = "/a/api/me"           ← NOT API
//	    u.EscapedPath()  = "/a%2fb/../api/me"
//	    cleaned(escaped) = "/api/me"             ← API
//	    live ServeMux    → 307 Location: /api/me ← API redirect
//
// rawPath captures the request's escaped form. We build each
// *url.URL through httptest.NewRequest so the URL is populated
// the same way an inbound HTTP request would be (in particular,
// "//api/me" stays a Path of "//api/me" instead of being parsed
// as a scheme-relative URL the way bare url.Parse does it).
func TestIsAPIRequestPath(t *testing.T) {
	cases := []struct {
		name string
		// raw is the path AS IT WOULD APPEAR in the request
		// line. We feed it through httptest.NewRequest so
		// u.Path / u.RawPath / u.EscapedPath() are populated
		// the same way net/http populates them server-side.
		raw  string
		want bool
	}{
		// (A) Decoded-path branch (revision 3 territory) —
		// pinned again here so a future regression in the
		// decoded path also shows up at this scope.
		{"plain /api/me", "/api/me", true},
		{"plain /api", "/api", true},
		{"plain /api/", "/api/", true},
		{"non-canonical /api//me", "/api//me", true},
		{"non-canonical /api/../api/me", "/api/../api/me", true},
		{"clean-only //api/me", "//api/me", true},
		{"clean-only /./api/me", "/./api/me", true},
		{"clean-only /foo/../api/me", "/foo/../api/me", true},

		// (B) Escaped-path branch — revision 4 gap.
		// The escaped form cleans to /api/me; the decoded form
		// does NOT. ServeMux uses the escaped form for cleaning
		// and 307s these into /api/... — they need nosniff.
		{"escaped-slash dotdot /a%2fb/../api/me", "/a%2fb/../api/me", true},
		{"escaped-slash + dotdot deep /x%2fy/z/../../api/me", "/x%2fy/z/../../api/me", true},

		// (C) Decoded-path catches percent-encoded characters
		// that ARE NOT slashes. "/%61pi/me" decodes to "/api/me"
		// — the decoded branch matches directly.
		{"percent-encoded letter /%61pi/me", "/%61pi/me", true},

		// (C') Revision 5 gap — escaped-path branch must
		// ALSO PathUnescape after cleaning. Decoded path
		// cleans to /x/api/me (not API); escaped form cleans
		// to /%61pi/me; the cleaned escaped form needs a
		// segment-decode pass (url.PathUnescape) to map %61
		// back to 'a' so the literal /api/ prefix matches.
		// Live ServeMux routes both to the /api/ pattern via
		// the same segment-unescape, emitting a 307 — those
		// responses must carry nosniff.
		{"clean-then-unescape /x%2fy/../%61pi/me", "/x%2fy/../%61pi/me", true},
		{"clean-then-unescape deep /x%2fy/z/../../%61pi/me", "/x%2fy/z/../../%61pi/me", true},

		// (D) Non-API surfaces stay false in both branches.
		{"root /", "/", false},
		{"healthz /healthz", "/healthz", false},
		{"auth /auth/login", "/auth/login", false},
		{"pulse /pulse/some-token", "/pulse/some-token", false},

		// (E) Substring lookalikes — false in both branches.
		// /apifoo (raw OR cleaned) is not API; the escaped
		// variant /apifo%6f also decodes to /apifoo and stays
		// non-API.
		{"lookalike /apifoo", "/apifoo", false},
		{"lookalike /api-docs", "/api-docs", false},
		{"lookalike /apiv2/me", "/apiv2/me", false},
		{"escaped lookalike /apifo%6f", "/apifo%6f", false},

		// (E') Double-encoded "%61pi" — "%2561pi" decodes to
		// "%61pi" on a single PathUnescape pass, NOT to "api".
		// ServeMux's matcher does the same single decode, so
		// "/%2561pi/me" matches no /api/ pattern and the
		// response (404 or catch-all) must not pick up nosniff.
		// Decoded URL.Path here is "/%61pi/me" — also not API.
		{"double-encoded /%2561pi/me", "/%2561pi/me", false},

		// (F) Encoded form that ServeMux does NOT route to API.
		// "/a%2fb%2f..%2fapi%2fme" — every separator inside
		// segments is %2f-escaped so the escaped-path cleaner
		// sees ONE segment that path.Clean cannot shorten;
		// ServeMux returns 404, not a /api 307. Decoded path
		// is "/a/b/../api/me" → cleans to "/a/api/me" → not
		// API either. Both branches return false; the response
		// correctly does NOT get nosniff.
		{"all-escaped non-route /a%2fb%2f..%2fapi%2fme", "/a%2fb%2f..%2fapi%2fme", false},

		// (G) nil URL — defensive; should never happen in a
		// real request but the helper must not panic.
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", tc.raw, nil)
			u := req.URL
			if got := isAPIRequestPath(u); got != tc.want {
				t.Errorf("isAPIRequestPath(httptest %q) = %v, want %v\n  u.Path=%q\n  u.EscapedPath()=%q\n  clean(u.Path)=%q\n  clean(EscapedPath)=%q",
					tc.raw, got, tc.want,
					u.Path, u.EscapedPath(),
					cleanForAPICheck(u.Path), cleanForAPICheck(u.EscapedPath()))
			}
		})
	}
	// nil-URL defensive case kept outside the table because it
	// doesn't fit the "build a request" shape.
	t.Run("nil URL", func(t *testing.T) {
		if isAPIRequestPath(nil) {
			t.Errorf("isAPIRequestPath(nil) = true, want false")
		}
	})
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
