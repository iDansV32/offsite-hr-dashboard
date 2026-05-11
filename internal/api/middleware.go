package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ctxKey is unexported so context values cannot collide with other
// packages' context keys.
type ctxKey int

const (
	ctxActor ctxKey = iota
)

// Actor carries the authenticated actor's identity through the handler
// chain. The display name is the only field safe to echo to the client
// (in /api/me); ID and Role are for handler-internal use when calling
// the coaching/audit packages.
type Actor struct {
	ID          uuid.UUID
	DisplayName string
	Role        string
}

func actorFromContext(ctx context.Context) (Actor, bool) {
	a, ok := ctx.Value(ctxActor).(Actor)
	return a, ok
}

// devAuthMiddleware reads X-Dev-Actor-Id, looks up the actor in the
// people table, and binds it to the request context. Refuses any
// request without a valid actor header.
//
// This middleware is the ONLY place that turns an externally-supplied
// identifier into an Actor — handlers cannot accept actor_id from JSON
// bodies. The shape of the API is "real auth comes from request context;
// dev auth just plugs into the same context slot."
func (s *Server) devAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idHeader := r.Header.Get("X-Dev-Actor-Id")
		if idHeader == "" {
			writeUnauthenticated(w)
			return
		}
		actorID, err := uuid.Parse(idHeader)
		if err != nil {
			writeUnauthenticated(w)
			return
		}

		// Lookup display name + role for context. This query runs as
		// the migration role for now (the server has its own DB pool);
		// in real production auth, the identity provider supplies the
		// claims and we'd just verify the token.
		var actor Actor
		actor.ID = actorID
		err = s.pool.QueryRow(r.Context(),
			`SELECT display_name, role::text FROM people
			 WHERE id = $1 AND auth_active = true`, actorID,
		).Scan(&actor.DisplayName, &actor.Role)
		if errors.Is(err, pgx.ErrNoRows) {
			writeUnauthenticated(w)
			return
		}
		if err != nil {
			writeServerError(w, err)
			return
		}

		ctx := context.WithValue(r.Context(), ctxActor, actor)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// recoveryMiddleware turns panics in handlers into uniform 500s without
// leaking the panic message to the client.
func recoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				writeServerError(w, errors.New("panic in handler"))
			}
		}()
		next.ServeHTTP(w, r)
	})
}
