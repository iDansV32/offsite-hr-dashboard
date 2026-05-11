// Package auth implements server-side OAuth (Google Workspace), session
// management, and the request-context actor binding used by API
// handlers.
//
// The shape is deliberately conservative:
//   * Google tokens never reach the browser. The browser holds only a
//     session cookie carrying an opaque 256-bit random token; the DB
//     stores sha256(token).
//   * OAuth callback flow uses a separate oauth_states table for
//     state/nonce. State is bound to the browser via a short-TTL
//     cookie set at /auth/login.
//   * Identity linking never auto-creates people. Google `sub` is the
//     stable key. First-time login attempts a one-time link by exact
//     verified email to an existing people row that has no Google
//     identity yet; otherwise the login is denied with a neutral
//     message.
//   * Sessions are sliding 12h inactivity + 30d absolute max.
//   * Dev auth remains for local development only. The server still
//     refuses to start with HR_ENV=production, regardless of the flag.
package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// Config carries the auth subsystem's startup configuration. Read from
// the environment by FromEnv; tests construct directly.
type Config struct {
	// Google OAuth client config. Required for /auth/login to work; if
	// any of these is empty, the server still starts but logging in
	// returns 503 with a clear message.
	GoogleClientID     string
	GoogleClientSecret string
	GoogleRedirectURL  string
	// Optional Workspace domain restriction. When non-empty, the ID
	// token's `hd` claim must match.
	GoogleHostedDomain string

	// Cookie configuration.
	SessionCookieName string // "hr_session" by default
	OAuthStateCookie  string // "hr_oauth_state" by default
	SecureCookies     bool   // false in local; true otherwise

	// Session lifetimes.
	SessionIdleTTL     time.Duration // 12h sliding
	SessionAbsoluteTTL time.Duration // 30d absolute

	// OAuth state TTL (one-time, short).
	OAuthStateTTL time.Duration // 10m
}

// Defaults applies sensible defaults for any zero-valued config field.
// Called by FromEnv and the test helpers so callers don't have to
// re-specify these every time.
func (c *Config) Defaults() {
	if c.SessionCookieName == "" {
		c.SessionCookieName = "hr_session"
	}
	if c.OAuthStateCookie == "" {
		c.OAuthStateCookie = "hr_oauth_state"
	}
	if c.SessionIdleTTL == 0 {
		c.SessionIdleTTL = 12 * time.Hour
	}
	if c.SessionAbsoluteTTL == 0 {
		c.SessionAbsoluteTTL = 30 * 24 * time.Hour
	}
	if c.OAuthStateTTL == 0 {
		c.OAuthStateTTL = 10 * time.Minute
	}
}

// SessionActor is the authenticated identity bound into request
// context by the auth middleware. Mirrors what dev-auth used to set
// in api.Actor — the API layer remains identical above the auth
// boundary.
type SessionActor struct {
	PersonID    uuid.UUID
	DisplayName string
	Role        string
	IdentityID  uuid.UUID // 0 for dev-auth-only sessions
	Email       string    // empty for dev auth
	SessionID   uuid.UUID // 0 for dev auth (no session row)
	CSRFToken   string    // empty for dev auth (no CSRF check applies)
}

// Errors returned by the auth subsystem. Handlers translate these into
// uniform HTTP responses; the auth middleware logs the specific reason
// server-side but returns a neutral 401 / redirect to login.
var (
	ErrNoSession         = errors.New("auth: no session")
	ErrSessionExpired    = errors.New("auth: session expired")
	ErrSessionRevoked    = errors.New("auth: session revoked")
	ErrIdentityNotLinked = errors.New("auth: identity not linked to any person")
	ErrUnverifiedEmail   = errors.New("auth: email not verified")
	ErrHostedDomainMismatch = errors.New("auth: hosted domain not allowed")
	ErrOAuthStateInvalid = errors.New("auth: oauth state invalid or expired")
)

// hashToken takes the raw 256-bit token (or state/nonce) and returns
// the sha256 we store in the DB. The cookie carries the raw bytes;
// the DB never sees the raw value, so a DB leak does not let the
// attacker replay active sessions.
func hashToken(raw string) []byte {
	sum := sha256.Sum256([]byte(raw))
	return sum[:]
}

// setSessionCookie writes the session cookie with the conservative
// flags: HttpOnly, SameSite=Lax, Path=/, host-only (no Domain), Secure
// when Config.SecureCookies is true. Browsers will only send it back
// to the same origin that issued it.
func setSessionCookie(w http.ResponseWriter, cfg *Config, rawToken string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     cfg.SessionCookieName,
		Value:    rawToken,
		Path:     "/",
		Expires:  expires,
		HttpOnly: true,
		Secure:   cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
	})
}

// clearSessionCookie writes an immediately-expired cookie with the
// same name + path so the browser drops it. Used by /auth/logout.
func clearSessionCookie(w http.ResponseWriter, cfg *Config) {
	http.SetCookie(w, &http.Cookie{
		Name:     cfg.SessionCookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
	})
}

// setOAuthStateCookie writes the in-flight state cookie used to bind
// /auth/callback to the same browser that initiated /auth/login.
// Scoped to /auth/ to avoid sending it on every request.
func setOAuthStateCookie(w http.ResponseWriter, cfg *Config, state string) {
	http.SetCookie(w, &http.Cookie{
		Name:     cfg.OAuthStateCookie,
		Value:    state,
		Path:     "/auth/",
		MaxAge:   int(cfg.OAuthStateTTL.Seconds()),
		HttpOnly: true,
		Secure:   cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
	})
}

func clearOAuthStateCookie(w http.ResponseWriter, cfg *Config) {
	http.SetCookie(w, &http.Cookie{
		Name:     cfg.OAuthStateCookie,
		Value:    "",
		Path:     "/auth/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
	})
}

// contextKey is unexported so context values cannot collide with other
// packages' context keys.
type contextKey int

const (
	ctxActor contextKey = iota
)

// WithActor binds an authenticated actor into the request context.
// API handlers read it back via ActorFromContext.
func WithActor(ctx context.Context, a SessionActor) context.Context {
	return context.WithValue(ctx, ctxActor, a)
}

// ActorFromContext returns the actor bound by the auth middleware, or
// (zero, false) if no actor was bound.
func ActorFromContext(ctx context.Context) (SessionActor, bool) {
	a, ok := ctx.Value(ctxActor).(SessionActor)
	return a, ok
}
