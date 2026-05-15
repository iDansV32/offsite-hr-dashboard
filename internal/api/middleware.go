package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"offsite.com/hr-dashboard/internal/auth"
)

// actorFromContext is a thin wrapper around auth.ActorFromContext so
// API handlers don't all need to import the auth package directly.
// Returns the auth.SessionActor bound by auth.Handlers.RequireSession.
func actorFromContext(ctx context.Context) (auth.SessionActor, bool) {
	return auth.ActorFromContext(ctx)
}

// apiNosniffMiddleware ensures every response on the /api chain
// carries X-Content-Type-Options: nosniff, including responses
// produced by middleware that short-circuits before the route
// handler runs (RequireSession's 401, RequireCSRFForWrites's
// 403, RateLimitByActor's 429, panic recovery's 500).
//
// Doc 1 (design principles) "Locked hardening guarantees (M5.x
// PR C)" requires nosniff on every API response. The writeJSON
// helper sets it on every handler-produced response — but
// auth and rate-limit middleware can reject a request BEFORE
// it reaches the handler, using their own response writers
// that don't go through writeJSON. This middleware is the
// outermost wrap on the /api chain so the header is in place
// regardless of which layer ultimately writes the response.
//
// Setting the header before calling next.ServeHTTP guarantees
// it lands in the response: net/http buffers headers until
// WriteHeader fires; nothing in this codebase ever calls
// Header().Del("X-Content-Type-Options") so the value sticks.
//
// Threat-model entry: Doc 2 v1.4 "(M5.x PR C) Content-Type
// without nosniff" — middleware-rejected responses were the
// remaining gap the writeJSON wiring left open.
func apiNosniffMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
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
