package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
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
		if isAPIPath(r.URL.Path) {
			w.Header().Set("X-Content-Type-Options", "nosniff")
		}
		next.ServeHTTP(w, r)
	})
}

// isAPIPath reports whether the request's URL path resolves to
// the API surface, either directly (raw match) OR via the
// cleaning step net/http's ServeMux performs before dispatch.
// Returns true for any request that ServeMux would route or
// redirect into /api/...; returns false for non-API paths and
// for substring lookalikes (/apifoo, /api-docs, /apiv2/me).
//
// Two checks combine via OR:
//
//  1. Raw match — the path AS RECEIVED equals /api or starts
//     with /api/. Catches:
//     * the bare prefix       "/api"
//     * canonical sub-paths   "/api/me", "/api/contractors/x"
//     * non-canonical paths   "/api//me", "/api/../api/me"
//     (ServeMux cleans these to /api/me before issuing a
//     307; the raw form is still API-shaped)
//
//  2. Cleaned match — path.Clean(rawPath) equals /api or
//     starts with /api/. Catches paths whose RAW form is NOT
//     API-shaped but whose cleaned form IS:
//     * "//api/me"        → cleans to "/api/me"
//     * "/./api/me"       → cleans to "/api/me"
//     * "/foo/../api/me"  → cleans to "/api/me"
//     ServeMux's cleanPath equivalent emits 307s for these
//     into the API; the redirect response is still an API
//     response and must carry the nosniff invariant.
//
// path.Clean handles the leading-double-slash, dot, and dotdot
// cases identically to net/http's cleanPath. Both functions
// produce a leading-slash canonical form; ServeMux preserves
// trailing slashes that path.Clean strips, but the prefix
// match isn't affected by that difference (a path that cleans
// to /api/foo will still match the /api/ prefix whether or
// not the trailing slash is preserved).
//
// Substring lookalikes are excluded by construction: the
// literal helper requires "/api/" or exact "/api", so
// "/apifoo" (raw OR cleaned) returns false. Important so a
// future "/apifoo" route doesn't get pulled into the API
// invariant without explicit intent.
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
