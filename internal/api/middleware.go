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
