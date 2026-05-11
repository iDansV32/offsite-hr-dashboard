// Package api implements the HTTP surface for the HR dashboard.
//
// Step 7.2 is intentionally narrow: stdlib net/http, dev-auth-only,
// five endpoints. Real auth (Google Workspace SSO, magic-link) is a
// later step; the dev auth shim is shaped so the rest of the server
// already treats "actor comes from request context" as the only path —
// real auth will just replace devAuthMiddleware with a token-verifying
// equivalent.
//
// Three startup invariants the server enforces before serving:
//
//   1. DEV_AUTH_ENABLED must be exactly "true". Without it the server
//      has no auth at all and refuses to start.
//
//   2. HR_ENV must NOT be "production" or "prod" while DEV_AUTH_ENABLED
//      is set. Refusing to start with dev auth in a production-tagged
//      environment is the second lock — you can't accidentally deploy
//      dev auth.
//
//   3. HR_COACHING_NOTE_KEY must be set. The server doesn't serve
//      coaching reads or writes without an encryption key.
//
// These checks happen in Validate(), which main.go calls before
// ListenAndServe.
package api

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"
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
}

type Server struct {
	pool          *pgxpool.Pool
	addr          string
	encryptionKey string
}

func NewServer(pool *pgxpool.Pool, cfg Config) (*Server, error) {
	if err := validate(cfg); err != nil {
		return nil, err
	}
	return &Server{
		pool:          pool,
		addr:          cfg.Addr,
		encryptionKey: cfg.EncryptionKey,
	}, nil
}

// validate enforces the three startup invariants. Returns the most
// specific error so misconfiguration is obvious in logs.
func validate(cfg Config) error {
	if cfg.DevAuthEnv != "true" {
		return errors.New("DEV_AUTH_ENABLED must be 'true' to start (no real auth implemented yet)")
	}
	switch cfg.Env {
	case "production", "prod":
		return fmt.Errorf("refusing to start with DEV_AUTH_ENABLED=true while HR_ENV=%q", cfg.Env)
	}
	if cfg.EncryptionKey == "" {
		return errors.New("HR_COACHING_NOTE_KEY must be set")
	}
	if cfg.Addr == "" {
		return errors.New("server Addr must be set")
	}
	return nil
}

// Handler returns the configured http.Handler. main.go wraps this with
// http.Server for ListenAndServe; tests use httptest.NewServer with it.
//
// Route precedence:
//   /api/...     -> JSON API behind dev-auth middleware.
//   /            -> static files embedded from internal/api/web/.
//
// Go's stdlib mux gives the longest-prefix match precedence, so /api/
// always wins over the catch-all root.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Authenticated API routes.
	authMux := http.NewServeMux()
	authMux.HandleFunc("GET /api/me", s.handleMe)
	authMux.HandleFunc("GET /api/contractors", s.handleListContractors)
	authMux.HandleFunc("GET /api/contractors/{id}/timeline", s.handleTimeline)
	authMux.HandleFunc("POST /api/coaching-notes", s.handleCreateNote)
	authMux.HandleFunc("POST /api/coaching-notes/{id}/redaction-requests", s.handleRequestRedaction)

	authHandler := s.devAuthMiddleware(authMux)
	mux.Handle("/api/", authHandler)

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
	return Config{
		Addr:          addr,
		DevAuthEnv:    os.Getenv("DEV_AUTH_ENABLED"),
		Env:           os.Getenv("HR_ENV"),
		EncryptionKey: os.Getenv("HR_COACHING_NOTE_KEY"),
	}
}
