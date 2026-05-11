// Package api implements the HTTP surface for the HR dashboard.
//
// Step 8 (SSO) wired real Google-Workspace authentication into the
// server. Local development still has a dev-auth shim driven by the
// X-Dev-Actor-Id header — but only when DEV_AUTH_ENABLED=true AND
// HR_ENV is not "production"/"prod". In all other environments the
// only way to obtain an authenticated session is the /auth/login →
// Google callback → session-cookie flow.
//
// Startup invariants enforced before serving:
//
//  1. HR_COACHING_NOTE_KEY must be set. The server doesn't serve
//     coaching reads or writes without an encryption key.
//
//  2. If DEV_AUTH_ENABLED is "true", HR_ENV must NOT be "production"
//     or "prod". Refusing to start with dev auth in a
//     production-tagged environment is the lock that prevents dev
//     auth from accidentally shipping.
//
//  3. At least one auth path must be available — either dev auth
//     enabled, or the Google OAuth credentials configured. Starting
//     with neither would leave the server unreachable.
//
// These checks happen in validate(), which NewServer calls before
// returning a Server.
package api

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/auth"
)

// staticFiles embeds the /web directory at the repo root into the
// binary. The lead UI is served from here; no separate frontend
// deployment.
//
//go:embed all:web
var staticFiles embed.FS

type Config struct {
	Addr          string
	DevAuthEnv    string // value of DEV_AUTH_ENABLED env var
	Env           string // value of HR_ENV env var
	EncryptionKey string // value of HR_COACHING_NOTE_KEY env var

	// Auth configuration. Empty GoogleClientID disables OAuth (only
	// usable in local with dev auth enabled).
	AuthConfig auth.Config
}

type Server struct {
	pool          *pgxpool.Pool
	addr          string
	encryptionKey string

	auth        *auth.Handlers
	devAuthOn   bool
}

func NewServer(pool *pgxpool.Pool, cfg Config) (*Server, error) {
	if err := validate(cfg); err != nil {
		return nil, err
	}
	devAuthOn := cfg.DevAuthEnv == "true"

	// Build the auth handlers. Verifier is the production Google
	// verifier whenever a client ID is configured; otherwise leave it
	// nil — /auth/login will return 503 with a clear message.
	var verifier auth.TokenVerifier
	if cfg.AuthConfig.GoogleClientID != "" {
		verifier = &auth.GoogleVerifier{Audience: cfg.AuthConfig.GoogleClientID}
	}
	handlers := auth.NewHandlers(pool, &cfg.AuthConfig, verifier)
	handlers.DevAuthEnabled = devAuthOn

	return &Server{
		pool:          pool,
		addr:          cfg.Addr,
		encryptionKey: cfg.EncryptionKey,
		auth:          handlers,
		devAuthOn:     devAuthOn,
	}, nil
}

// validate enforces the startup invariants. Returns the most specific
// error so misconfiguration is obvious in logs.
func validate(cfg Config) error {
	if cfg.EncryptionKey == "" {
		return errors.New("HR_COACHING_NOTE_KEY must be set")
	}
	if cfg.Addr == "" {
		return errors.New("server Addr must be set")
	}

	devOn := cfg.DevAuthEnv == "true"
	envProd := cfg.Env == "production" || cfg.Env == "prod"
	if devOn && envProd {
		return fmt.Errorf("refusing to start with DEV_AUTH_ENABLED=true while HR_ENV=%q", cfg.Env)
	}

	oauthConfigured := cfg.AuthConfig.GoogleClientID != "" &&
		cfg.AuthConfig.GoogleClientSecret != "" &&
		cfg.AuthConfig.GoogleRedirectURL != ""
	if !devOn && !oauthConfigured {
		return errors.New("no auth path available: enable DEV_AUTH_ENABLED for local, or configure GOOGLE_OAUTH_CLIENT_ID/SECRET/REDIRECT_URL")
	}
	if envProd && !oauthConfigured {
		return errors.New("HR_ENV=production requires Google OAuth to be configured")
	}
	return nil
}

// Handler returns the configured http.Handler. main.go wraps this with
// http.Server for ListenAndServe; tests use httptest.NewServer with it.
//
// Route layout:
//
//	/auth/*       -> OAuth flow + logout (NO session middleware).
//	/api/...      -> JSON API behind RequireSession.
//	/             -> static files embedded from internal/api/web/.
//
// Go's stdlib mux gives the longest-prefix match precedence, so /api/
// and /auth/ always win over the catch-all root. The auth subtree must
// be reachable without an existing session — placing it outside the
// session middleware is the entire point.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Auth routes (login, callback, logout) — must NOT be wrapped in
	// the session middleware, since their whole job is establishing
	// (or revoking) a session.
	s.auth.Register(mux)

	// Authenticated API routes.
	authMux := http.NewServeMux()
	authMux.HandleFunc("GET /api/me", s.handleMe)
	authMux.HandleFunc("GET /api/contractors", s.handleListContractors)
	authMux.HandleFunc("GET /api/contractors/{id}/timeline", s.handleTimeline)
	authMux.HandleFunc("POST /api/coaching-notes", s.handleCreateNote)
	authMux.HandleFunc("POST /api/coaching-notes/{id}/redaction-requests", s.handleRequestRedaction)

	mux.Handle("/api/", s.auth.RequireSession(s.devAuthOn)(authMux))

	// Static files (lead UI). Strip the "web/" prefix from the embed
	// path so /index.html etc. resolve to the right files.
	webSub, err := fs.Sub(staticFiles, "web")
	if err != nil {
		// Embed paths are validated at build time; this is unreachable
		// in a correctly-built binary.
		panic(fmt.Sprintf("api: failed to scope embed FS: %v", err))
	}
	mux.Handle("/", http.FileServerFS(webSub))

	return recoveryMiddleware(mux)
}

// EnvConfig builds a Config from process environment. Convenience for
// main.go; tests construct Config directly.
func EnvConfig() Config {
	addr := os.Getenv("HR_DASHBOARD_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8090"
	}
	authCfg := auth.Config{
		GoogleClientID:     os.Getenv("GOOGLE_OAUTH_CLIENT_ID"),
		GoogleClientSecret: os.Getenv("GOOGLE_OAUTH_CLIENT_SECRET"),
		GoogleRedirectURL:  os.Getenv("GOOGLE_OAUTH_REDIRECT_URL"),
		GoogleHostedDomain: os.Getenv("GOOGLE_OAUTH_HOSTED_DOMAIN"),
		SecureCookies:      secureCookiesFor(os.Getenv("HR_ENV")),
	}
	if d := os.Getenv("HR_SESSION_IDLE_TTL"); d != "" {
		if parsed, err := time.ParseDuration(d); err == nil {
			authCfg.SessionIdleTTL = parsed
		}
	}
	if d := os.Getenv("HR_SESSION_ABSOLUTE_TTL"); d != "" {
		if parsed, err := time.ParseDuration(d); err == nil {
			authCfg.SessionAbsoluteTTL = parsed
		}
	}
	return Config{
		Addr:          addr,
		DevAuthEnv:    os.Getenv("DEV_AUTH_ENABLED"),
		Env:           os.Getenv("HR_ENV"),
		EncryptionKey: os.Getenv("HR_COACHING_NOTE_KEY"),
		AuthConfig:    authCfg,
	}
}

// secureCookiesFor returns true when the environment is anything but
// local — Secure cookies require HTTPS, which we don't run locally.
func secureCookiesFor(env string) bool {
	switch strings.ToLower(env) {
	case "", "local", "dev", "development":
		return false
	default:
		return true
	}
}
