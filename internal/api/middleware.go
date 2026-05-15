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
//     "%2f" have already been collapsed into literal '/' by
//     url.Parse, and percent-escaped letters ("%61" → 'a') are
//     already decoded. This is what application handlers see.
//   - u.EscapedPath()  — the ESCAPED path. "%2f" stays opaque
//     inside a segment AND letter escapes like "%61" stay
//     opaque. This is the input net/http ServeMux's cleanPath
//     equivalent operates on, AND ServeMux pathUnescapes each
//     segment individually before walking the routing tree
//     (see net/http/routing_tree.go firstSegment).
//
// The branches diverge for paths with "%2f" inside a segment
// (revision 4) and for paths whose first segment is letter-
// escaped (revision 5):
//
//	GET /x%2fy/../%61pi/me
//	  u.Path           = "/x/y/../api/me"
//	  clean(u.Path)    = "/x/api/me"        ← NOT API
//	  u.EscapedPath()  = "/x%2fy/../%61pi/me"
//	  clean(escaped)   = "/%61pi/me"        ← still escaped
//	  unescape(cleaned)= "/api/me"          ← API after segment decode
//	  live ServeMux    → 307 from /api/ match → API response
//
// The escaped-path branch therefore runs through cleanForAPICheck
// (keeping %2f opaque inside a segment during cleaning) and THEN
// url.PathUnescape on the cleaned form (collapsing letter escapes
// like %61 back into the literals ServeMux's pattern matching
// sees). Without that second step the predicate would miss API
// 307s whose cleaned escaped form has percent-encoded letters in
// the first segment.
//
// Returns true if the decoded check OR the escaped+unescape
// check matches. False for non-API paths and substring
// lookalikes — including their escaped-form variants
// ("/%2561pi/me" double-encodes the '%' so a single unescape
// yields "/%61pi/me", which still doesn't literal-match "/api").
func isAPIRequestPath(u *url.URL) bool {
	if u == nil {
		return false
	}
	if isAPIPath(u.Path) {
		return true
	}
	return isAPIEscapedPath(u.EscapedPath())
}

// isAPIEscapedPath mirrors the ServeMux canonicalization path for
// the escaped form of a request URL:
//
//  1. cleanForAPICheck collapses "//", "/.", and "/.." in the
//     escaped form, keeping "%2f" inside a segment opaque (so a
//     ".." earlier in the path can eat the whole "a%2fb" run).
//  2. url.PathUnescape on the cleaned form maps every percent-
//     escape — including letter escapes like %61 — back to its
//     decoded byte. ServeMux's pattern matcher does the same
//     per-segment before walking the routing tree, so a request
//     with EscapedPath "/%61pi/me" is matched against the same
//     "/api/" pattern as "/api/me" itself.
//
// url.PathUnescape is applied to the WHOLE cleaned path rather
// than segment-by-segment. The difference is bounded: a segment
// like "api%2fme" unescapes textually to "api/me", which would
// then literally match the "/api/me" prefix here even though
// ServeMux treats it as a single literal segment "api/me" that
// does NOT match the multi-segment "/api/" pattern. Setting
// nosniff on those edge cases is a harmless over-application —
// the predicate's job is to make sure NO API response goes
// without nosniff; an occasional non-API 404 picking up the
// header doesn't violate the invariant.
//
// PathUnescape returns an error for malformed escape sequences;
// we propagate that as "not API" — a path that fails decoding
// has no business being treated as an API surface.
func isAPIEscapedPath(escaped string) bool {
	cleaned := cleanForAPICheck(escaped)
	unescaped, err := url.PathUnescape(cleaned)
	if err != nil {
		return false
	}
	return isAPIPathLiteral(unescaped)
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
