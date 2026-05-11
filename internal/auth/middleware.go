package auth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// RequireSession returns an http middleware that resolves the request
// actor and binds it into context, or refuses the request with 401.
//
// Resolution order:
//
//  1. If devAuthEnabled is true AND the request carries an
//     X-Dev-Actor-Id header, look that actor up in people directly.
//     Header wins over session in local — it lets a dev switch
//     actors without re-OAuthing.
//
//  2. Otherwise, read the session cookie, look up the session row,
//     and resolve the joined person + identity profile.
//
// When dev auth is disabled (production / staging), step 1 is skipped
// entirely. The server's startup invariant refuses to start with
// DEV_AUTH_ENABLED=true while HR_ENV=production, so production is
// always session-only.
//
// 401s use a small JSON shape so the front-end can distinguish "you're
// not signed in" from server errors and redirect to /auth/login.
func (h *Handlers) RequireSession(devAuthEnabled bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if devAuthEnabled {
				if devID := strings.TrimSpace(r.Header.Get("X-Dev-Actor-Id")); devID != "" {
					actor, err := h.resolveDevActor(r.Context(), devID)
					if err != nil {
						writeUnauthenticated(w, "invalid_dev_actor")
						return
					}
					ctx := WithActor(r.Context(), actor)
					stampActorOnRequestInfo(ctx, actor, "dev")
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
			}

			cookie, err := r.Cookie(h.Cfg.SessionCookieName)
			if err != nil || cookie.Value == "" {
				writeUnauthenticated(w, "no_session")
				return
			}
			actor, err := h.LookupSessionActor(r.Context(), cookie.Value)
			if err != nil {
				// Clear the cookie so the browser doesn't keep
				// re-sending a token that won't ever resolve.
				clearSessionCookie(w, h.Cfg)
				switch {
				case errors.Is(err, ErrNoSession),
					errors.Is(err, ErrSessionExpired),
					errors.Is(err, ErrSessionRevoked):
					writeUnauthenticated(w, "session_invalid")
				default:
					slog.Warn("auth: session lookup error", "err", err)
					writeUnauthenticated(w, "session_invalid")
				}
				return
			}
			ctx := WithActor(r.Context(), actor)
			stampActorOnRequestInfo(ctx, actor, "session")
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// resolveDevActor turns an X-Dev-Actor-Id header value into a
// SessionActor. The actor must be auth_active. SessionID and
// IdentityID stay zero — handlers that need to discriminate
// session-vs-dev can do so via SessionID != uuid.Nil.
func (h *Handlers) resolveDevActor(ctx context.Context, idHeader string) (SessionActor, error) {
	actorID, err := uuid.Parse(idHeader)
	if err != nil {
		return SessionActor{}, ErrNoSession
	}
	var actor SessionActor
	actor.PersonID = actorID
	err = h.Pool.QueryRow(ctx, `
		SELECT display_name, role::text
		FROM people
		WHERE id = $1 AND auth_active = true`, actorID,
	).Scan(&actor.DisplayName, &actor.Role)
	if errors.Is(err, pgx.ErrNoRows) {
		return SessionActor{}, ErrNoSession
	}
	if err != nil {
		return SessionActor{}, err
	}
	return actor, nil
}

// RequireCSRFForWrites enforces a per-session synchronizer-token check
// on state-changing methods. GET/HEAD/OPTIONS pass through untouched.
//
// The token lives in the sessions row, is surfaced to the front-end
// via /api/me, and is expected back on the X-CSRF-Token header. A
// mismatch (including absence) returns 403.
//
// Dev-auth requests bypass CSRF: the X-Dev-Actor-Id header can't be
// set by a cross-site HTML form, and any cross-site JS fetch that
// could set it is gated by CORS preflight (we never opt in to
// permissive CORS). The middleware below relies on RequireSession to
// have populated the actor in context — chain it AFTER RequireSession.
func (h *Handlers) RequireCSRFForWrites(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		actor, ok := ActorFromContext(r.Context())
		if !ok {
			// Should be unreachable when chained after RequireSession,
			// but fail closed in case the chain is reordered.
			writeForbidden(w, "no_actor")
			return
		}
		// Dev-auth actors have no session row and no CSRF token. Skip.
		if actor.SessionID == uuid.Nil {
			next.ServeHTTP(w, r)
			return
		}
		provided := r.Header.Get("X-CSRF-Token")
		if provided == "" {
			writeForbidden(w, "missing_csrf_token")
			return
		}
		if subtle.ConstantTimeCompare([]byte(provided), []byte(actor.CSRFToken)) != 1 {
			writeForbidden(w, "invalid_csrf_token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// writeForbidden emits a 403 with the same envelope shape used by 401s
// from RequireSession. `reason` is the machine-readable detail.
func writeForbidden(w http.ResponseWriter, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"code":    "forbidden",
		"message": "Request was rejected.",
		"reason":  reason,
	})
}

// writeUnauthenticated emits a uniform 401 JSON body that matches the
// api package's error envelope ({code, message}). The `reason` field
// carries a machine-readable sub-detail (no_session, invalid_dev_actor,
// session_invalid) for the front-end to decide between "redirect to
// /auth/login" and "show an error toast" — it's a hint, not part of
// the canonical shape.
func writeUnauthenticated(w http.ResponseWriter, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"code":    "unauthenticated",
		"message": "Authentication required.",
		"reason":  reason,
	})
}
