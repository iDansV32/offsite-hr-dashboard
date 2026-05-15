package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strings"

	"offsite.com/hr-dashboard/internal/auth"
)

// actorFromContext is a thin wrapper around auth.ActorFromContext so
// API handlers don't all need to import the auth package directly.
// Returns the auth.SessionActor bound by auth.Handlers.RequireSession.
func actorFromContext(ctx context.Context) (auth.SessionActor, bool) {
	return auth.ActorFromContext(ctx)
}

// apiPrefixNosniffMiddleware ensures every API response carries
// X-Content-Type-Options: nosniff, INCLUDING the canonicalization
// 307s that Go's stdlib http.ServeMux emits BEFORE any registered
// /api handler runs.
//
// Doc 1 (design principles) "Locked hardening guarantees (M5.x
// PR C)" requires nosniff on every API response. Three response-
// producing layers exist on the /api path:
//
//  1. Handlers via writeJSON → already sets nosniff (PR C).
//  2. Middleware short-circuits (RequireSession 401, CSRF 403,
//     RateLimitByActor 429, recoveryMiddleware 500) → emit raw
//     responses that don't route through writeJSON.
//  3. Stdlib ServeMux canonicalization redirects, fired BEFORE
//     dispatch:
//     * `GET /api`           → 307 to /api/
//     * `GET /api//me`       → 307 to /api/me  (collapsed slashes)
//     * `GET /api/../api/me` → 307 to /api/me  (cleaned path)
//
// A wrap that's INSIDE the /api/ route only catches (1) and (2).
// To cover (3), this middleware sits AROUND the whole mux that
// Server.Handler() returns, sets nosniff on any request whose
// path matches /api OR starts with /api/, and then delegates.
//
// Path scope is narrow by design: only requests addressed to
// the API surface get the header here. Non-API routes
// (/auth/login, /pulse/{token}, /invite/{token}, the static
// file server, /healthz, /readyz) are NOT affected. Adding
// nosniff to those surfaces is a separate decision and would
// land via a different middleware or a similar prefix wrap on
// a different surface. Doc 1's invariant scopes nosniff to
// "every API response."
//
// Setting the header before calling next.ServeHTTP guarantees
// it lands in the response: net/http buffers headers until
// WriteHeader fires; nothing in this codebase ever calls
// Header().Del("X-Content-Type-Options") so the value sticks.
//
// Threat-model entry: Doc 2 v1.4 "(M5.x PR C) Content-Type
// without nosniff" — the writeJSON wiring + middleware wrap
// + this outer prefix wrap together close every API response
// surface.
func apiPrefixNosniffMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isAPIRequestPath(r.URL) {
			w.Header().Set("X-Content-Type-Options", "nosniff")
		}
		next.ServeHTTP(w, r)
	})
}

// isAPIRequestPath reports whether the request's URL resolves to
// the API surface, considering BOTH path representations net/http
// exposes:
//
//   - u.Path           — the DECODED path. Percent-escapes like
//     "%2f" are already collapsed into literal '/' by url.Parse,
//     so a segment like "a%2fb" becomes "a/b" here. This is what
//     application handlers see.
//   - u.EscapedPath()  — the ESCAPED path. "%2f" stays opaque
//     inside a segment. This is the input net/http ServeMux's
//     cleanPath equivalent operates on when deciding to issue a
//     canonicalization 3xx before dispatch, so escaped slashes
//     inside one segment are NOT treated as segment separators
//     by the cleaner.
//
// The two forms diverge for paths that contain "%2f": e.g.
// "/a%2fb/../api/me" has u.Path = "/a/b/../api/me" (cleans to
// "/a/api/me") but u.EscapedPath() = "/a%2fb/../api/me" (cleans
// to "/api/me" — the ".." eats the whole "a%2fb" segment). The
// stdlib ServeMux emits a 307 to "/api/me" for that request, so
// the response IS an API redirect and must carry nosniff. A
// predicate that looked only at u.Path would miss it.
//
// The predicate returns true if isAPIPath holds for EITHER form,
// raw or after cleaning. False for non-API paths and for
// substring lookalikes (/apifoo, /api-docs, /apiv2/me, plus
// their escaped-form equivalents).
func isAPIRequestPath(u *url.URL) bool {
	if u == nil {
		return false
	}
	if isAPIPath(u.Path) {
		return true
	}
	return isAPIPath(u.EscapedPath())
}

// isAPIPath is the string-level predicate. It returns true when
// the path EITHER:
//
//  1. Already matches /api or /api/... as-is. Catches:
//     * the bare prefix     "/api"
//     * canonical sub-paths "/api/me", "/api/contractors/x"
//     * non-canonical paths "/api//me", "/api/../api/me" — the
//     raw form is still API-shaped even though ServeMux will
//     307 to a cleaner form.
//
//  2. Cleans to /api or /api/... — useful for inputs whose raw
//     form is NOT API-shaped but whose cleaned form IS:
//     * "//api/me"        → cleans to "/api/me"
//     * "/./api/me"       → cleans to "/api/me"
//     * "/foo/../api/me"  → cleans to "/api/me"
//
// cleanForAPICheck uses path.Clean, which lines up with ServeMux's
// cleanPath equivalent on the inputs that matter for redirect
// detection (collapsing "//", "/.", and "/.." segments). They are
// not bit-for-bit identical — ServeMux preserves a trailing slash
// that path.Clean strips — but the API check is a prefix match so
// the trailing-slash difference doesn't affect classification.
//
// Substring lookalikes ("/apifoo", "/api-docs", "/apiv2/me") are
// excluded by construction: the literal helper demands either
// the exact "/api" or the "/api/" prefix.
func isAPIPath(p string) bool {
	if isAPIPathLiteral(p) {
		return true
	}
	return isAPIPathLiteral(cleanForAPICheck(p))
}

// isAPIPathLiteral is the exact-string predicate. Both the raw
// path check and the cleaned-path check route through it so
// the API-surface rule is defined once.
func isAPIPathLiteral(p string) bool {
	return p == "/api" || strings.HasPrefix(p, "/api/")
}

// cleanForAPICheck mirrors net/http ServeMux's cleanPath: an
// HTTP path is forced to have a leading slash, then passed
// through path.Clean to collapse "//", "/.", and "/.." into
// the canonical form. path.Clean("") returns ".", so the
// empty-string case is normalised to "/" first.
//
// Trailing-slash preservation (which the stdlib cleanPath
// does explicitly) doesn't matter here — the API predicate is
// a prefix match and a path that cleans to /api/foo matches
// regardless of whether the trailing slash was preserved.
func cleanForAPICheck(p string) string {
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	return path.Clean(p)
}

// recoveryMiddleware turns panics in handlers into uniform 500s without
// leaking the panic message to the client. The log line includes the
// operational request_id (when the log middleware has installed one)
// and the panic value rendered with %v — we never log request bodies
// or response bodies from here, so there's no path for note text or
// secrets to leak via panic logs.
func recoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				requestID := ""
				if info := auth.RequestInfoFrom(r.Context()); info != nil {
					requestID = info.RequestID
				}
				slog.Error("panic in handler",
					"request_id", requestID,
					// Same scrubbing as the request log middleware:
					// /pulse/{token} and any other bearer-token URL
					// surface gets its credential segment redacted.
					"path", auth.RedactSensitivePath(r.URL.Path),
					"method", r.Method,
					"panic", fmt.Sprintf("%v", rec),
				)
				writeServerError(w, errors.New("panic in handler"))
			}
		}()
		next.ServeHTTP(w, r)
	})
}
