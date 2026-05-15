package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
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

// isAPIPath reports whether the request's URL path is addressed
// to the API surface. The check covers:
//
//   - the bare prefix      "/api"
//   - any sub-path         "/api/me", "/api/me/profile", etc.
//   - non-canonical paths  "/api//me", "/api/../api/me"
//     (the raw path is read BEFORE ServeMux's cleanPath runs)
//
// Non-API paths return false unconditionally:
//
//   - empty / root      ""  /
//   - similar prefixes  "/apiv2", "/api-docs"  (no trailing /)
//   - other surfaces    "/auth/login", "/pulse/{token}", "/healthz"
//
// strings.HasPrefix(path, "/api/") + the explicit `== "/api"`
// equality gives exact coverage. "/apifoo" would have prefix
// "/api" but not "/api/", and "/apifoo" != "/api", so the
// check excludes it — important so a future "/apifoo" route
// can't be accidentally pulled into the API nosniff invariant
// without intent.
func isAPIPath(path string) bool {
	return path == "/api" || strings.HasPrefix(path, "/api/")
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
