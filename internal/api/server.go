// Package api implements the HTTP surface for the HR dashboard.
//
// Step 8 (SSO) wired real Google-Workspace authentication into the
// server. Local development still has a dev-auth shim driven by the
// X-Dev-Actor-Id header — but only when DEV_AUTH_ENABLED=true AND
// HR_ENV is not "production"/"prod". In all other environments the
// only way to obtain an authenticated session is the /auth/login →
// Google callback → session-cookie flow.
//
// Startup invariants enforced before serving (see validate()):
//
// Universal:
//  1. HR_COACHING_NOTE_KEY must be set.
//  2. At least one auth path must be available — dev auth enabled,
//     or full Google OAuth (CLIENT_ID + SECRET + REDIRECT_URL).
//  3. DEV_AUTH_ENABLED=true must not coexist with HR_ENV=production.
//
// Production-only (M2.0a — refuse to boot if any of these are wrong
// while HR_ENV=production/prod):
//  4. Encryption key must not be the .env.example default and must be
//     at least 16 characters.
//  5. HR_DASHBOARD_ADDR must be explicitly set (no default fallback).
//  6. DEV_AUTH_ENABLED must be off.
//  7. Full Google OAuth must be configured.
//  8. GOOGLE_OAUTH_HOSTED_DOMAIN must be set (the cheap guardrail that
//     restricts sign-in to the organisation's Workspace).
//  9. Session cookies must be Secure.
//  10. APP_DATABASE_URL must be set, must not contain the
//     .env.example local password, and must not target localhost.
//  11. If DATABASE_URL is set, the same checks apply with the
//     migration-role default password.
package api

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/auth"
	"offsite.com/hr-dashboard/internal/invites"
	"offsite.com/hr-dashboard/internal/llm"
	"offsite.com/hr-dashboard/internal/meetings"
	"offsite.com/hr-dashboard/internal/profilemedia"
	"offsite.com/hr-dashboard/internal/pulse"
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

	// DB URLs are not used by the server at runtime (pgxpool is
	// passed in already), but the production safety check refuses to
	// boot when these still hold the .env.example local-dev values.
	// MigrationDBURL is optional; AppDBURL is required in production.
	AppDBURL       string // value of APP_DATABASE_URL env var
	MigrationDBURL string // value of DATABASE_URL env var

	// PublicBaseURL is the externally-reachable origin used when
	// constructing the contractor-facing /pulse/{token} URL. Set via
	// HR_DASHBOARD_PUBLIC_URL. When empty, defaults to "http://"+Addr
	// (acceptable for local dev). Production runs must set this.
	PublicBaseURL string

	// UploadDir is the writable base directory used by the
	// M5.x profile-photo upload pipeline.  Each upload lands
	// at {UploadDir}/profile-photos/{personID}/{hash}.jpg.
	// Set via HR_DASHBOARD_UPLOAD_DIR.  When empty, defaults
	// to "var/uploads" relative to the server's working dir
	// — fine for local dev, must be explicit in production.
	UploadDir string
}

type Server struct {
	pool          *pgxpool.Pool
	addr          string
	encryptionKey string
	env           string // HR_ENV, used by pulsePreviewURLAllowed

	auth      *auth.Handlers
	devAuthOn bool

	// Rate limiters. Conservative defaults — not annoying for local
	// dev but enough to slow obvious abuse. Tuned together with the
	// per-route wiring in Handler().
	loginLimiter  *auth.Limiter // per-IP for /auth/login + /auth/callback
	writeLimiter  *auth.Limiter // per-actor for /api/* writes
	logoutLimiter *auth.Limiter // per-actor for POST /auth/logout
	pulseLimiter  *auth.Limiter // per-IP for the unauthenticated /pulse/{token} GET+POST

	// Pulse (M3.2a). Optional — wired by WithPulse. When nil, the
	// /api/pulse/... + /pulse/{token} routes return 503 so a
	// misconfigured deploy fails closed.
	pulseInvite    *pulse.InviteService
	pulseRead      *pulse.ReadService
	pulseRespond   *pulse.RespondService
	pulseMailer    pulse.Mailer
	pulsePublicURL string // base URL used to construct /pulse/{token} links

	// M3.4.1 Stage 3 — Fireflies live client for transcript
	// fetches. Optional: WithFirefliesClient wires it in
	// production; tests that don't exercise the transcript
	// endpoint leave it nil. The transcript handler refuses
	// (uniform 404) when firefliesClient is nil, matching the
	// "Fireflies posture not configured" branch of the gate.
	firefliesClient meetings.FirefliesClient

	// M5.1 slice D — account invite service. Optional: WithInvites
	// wires it in production; tests that don't exercise the invite
	// routes leave it nil. The handlers refuse with 503 when nil.
	inviteSvc *invites.Service

	// M3.4.1 Stage 4 — LLM client for lead-prep generation.
	// Optional: WithLLM wires it in production; tests that don't
	// exercise the generate path leave it nil. The lead-prep
	// handlers refuse (uniform 404) when llmClient is nil, even
	// if the LLM posture gate reports configured — fail-closed
	// for a deploy that signed the posture but didn't wire the
	// vendor secret.
	//
	// llmProvider + llmModelID are persisted on each generated
	// review so the lead UI can render "Generated by <provider> ·
	// <model_id>" without round-tripping a config request. The
	// values MUST match the posture file's model_id (M3.4.1 §3).
	// In production they come from KIMI_MODEL and the hardcoded
	// "moonshot" provider; tests inject directly via WithLLM.
	llmClient   llm.Client
	llmProvider string
	llmModelID  string

	// M5.x profile photos — managed-upload store.  Built in
	// NewServer from cfg.UploadDir; the POST /api/me/profile/photo
	// + GET /api/profile-photos/{personId}/{filename} handlers
	// use it.  Nil only if construction failed (NewServer would
	// have returned the error already), so handlers can deref
	// without an extra nil check.
	photoStore *profilemedia.Store
}

func NewServer(pool *pgxpool.Pool, cfg Config) (*Server, error) {
	if err := validate(&cfg); err != nil {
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

	publicBaseURL := strings.TrimRight(cfg.PublicBaseURL, "/")
	if publicBaseURL == "" {
		// Local-dev default. validateProdHasPublicBaseURL would refuse
		// a production deploy missing this; for local + test it falls
		// back to http://<listen-addr>.
		publicBaseURL = "http://" + cfg.Addr
	}

	// M5.x profile photos — managed-upload store.  Defaults
	// to ./var/uploads for local dev; an operator-set
	// HR_DASHBOARD_UPLOAD_DIR overrides.  Construction also
	// mkdir-alls the per-folder layout so the first upload
	// after a clean deploy doesn't race to create the tree.
	uploadDir := cfg.UploadDir
	if uploadDir == "" {
		uploadDir = "var/uploads"
	}
	photoStore, err := profilemedia.NewStore(uploadDir)
	if err != nil {
		return nil, fmt.Errorf("api: build profile-photo store: %w", err)
	}

	return &Server{
		pool:          pool,
		addr:          cfg.Addr,
		encryptionKey: cfg.EncryptionKey,
		env:           cfg.Env,
		auth:          handlers,
		devAuthOn:     devAuthOn,

		// Limit values are deliberately generous for a single-instance
		// prototype — tight enough to slow brute attempts, loose
		// enough that no human flow hits them under normal use.
		//
		//   /auth/login + /auth/callback: 20/min per IP, burst 20.
		//   /api/* writes (per actor):   60/min, burst 30.
		//   POST /auth/logout (per actor): 10/min, burst 5.
		//   /pulse/{token} GET+POST (per IP): 30/min, burst 10.
		//
		// idleTTL is the inactivity window after which a bucket is
		// evicted from the in-memory map.
		loginLimiter: auth.NewLimiter(20.0/60.0, 20, 10*time.Minute),
		//lint:ignore SA4000 rates are written as N-per-60s to match the table above; 60/60 is deliberate, not a typo
		writeLimiter:  auth.NewLimiter(60.0/60.0, 30, 10*time.Minute),
		logoutLimiter: auth.NewLimiter(10.0/60.0, 5, 10*time.Minute),
		pulseLimiter:  auth.NewLimiter(30.0/60.0, 10, 10*time.Minute),

		pulsePublicURL: publicBaseURL,
		photoStore:     photoStore,
	}, nil
}

// WithPulse wires the M3.2a pulse plumbing. Callers pass the
// service objects (constructed by main.go with the right pools +
// encryption key) and the Mailer instance. The Server stores them
// and registers the pulse routes inside Handler().
//
// Callers should pass nil pulseRespond when no pulse_responder pool
// is configured — the contractor /pulse/{token} surface then 503s
// rather than returning 200 on a deny (uniform "service unavailable"
// is the right shape when the responder pool is missing entirely).
func (s *Server) WithPulse(invite *pulse.InviteService, read *pulse.ReadService, respond *pulse.RespondService, mailer pulse.Mailer) *Server {
	s.pulseInvite = invite
	s.pulseRead = read
	s.pulseRespond = respond
	s.pulseMailer = mailer
	return s
}

// WithInvites wires the account-invite service. The auth handlers
// also get a PendingInviteClaim hook so the OAuth callback's
// branch-3 claim path activates. Production wiring calls this
// once after constructing the InviteService. Same explicit-opt-in
// shape as WithPulse / WithLLM.
func (s *Server) WithInvites(svc *invites.Service) *Server {
	s.inviteSvc = svc
	// Bind the A1 claim hook into the auth handlers. The hook
	// signature returns (personID, identityID, error) — the
	// invites package extends that to (personID, identityID,
	// inviteID, error); the adapter drops the inviteID since
	// the auth handler doesn't need it.
	s.auth.PendingInviteClaim = func(ctx context.Context, provider, email, subject string) (uuid.UUID, uuid.UUID, error) {
		personID, identityID, _, err := invites.ClaimPendingInviteByEmail(ctx, svc.AppPool, provider, email, subject, uuid.New())
		if err != nil {
			if errors.Is(err, invites.ErrUniformNotFound) {
				return uuid.Nil, uuid.Nil, auth.ErrIdentityNotLinked
			}
			return uuid.Nil, uuid.Nil, err
		}
		return personID, identityID, nil
	}
	return s
}

// WithFirefliesClient wires the Fireflies live client used by the
// M3.4.1 Stage 3 transcript endpoint. Optional: when not called,
// the transcript route refuses (uniform 404) because the deploy
// hasn't configured a way to actually fetch transcripts. Same
// shape as WithPulse — explicit opt-in by the boot code rather
// than implicit reflection over env vars.
func (s *Server) WithFirefliesClient(client meetings.FirefliesClient) *Server {
	s.firefliesClient = client
	return s
}

// WithLLM wires the LLM client + the provider/model identity
// strings used by the M3.4.1 Stage 4 lead-prep endpoints.
// Optional: when not called, the lead-prep routes refuse with
// uniform 404 — the gate-runtime check matches the deploy hasn't
// wired the vendor.
//
// provider + modelID become the "Generated by <provider> ·
// <model_id>" UI string and the persisted-row identity. They
// MUST match the posture file's model_id field; the m3 posture
// gate (CI) and the M3_POSTURE_LLM_MODEL_ID env var (runtime
// gate) both enforce this match at deploy time.
func (s *Server) WithLLM(client llm.Client, provider, modelID string) *Server {
	s.llmClient = client
	s.llmProvider = provider
	s.llmModelID = modelID
	return s
}

// pulsePreviewURLAllowed reports whether the API may surface the
// contractor-facing /pulse/{token} URL back to the lead in the
// invitation-creation response. Returns true only when both:
//
//  1. HR_ENV is NOT production/prod (so production never gets the
//     URL via API even with a misconfigured Mailer).
//  2. The configured Mailer is a ConsoleMailer (or any mailer that
//     reports AllowsPreviewURL=true). The future SMTPMailer will
//     return false.
//
// This is the runtime gate referenced by InviteService.AllowPreviewURL.
// Server.handleCreatePulse calls pulsePreviewURLAllowed to decide
// whether to echo PreviewURL in the JSON response.
func (s *Server) pulsePreviewURLAllowed() bool {
	if IsProductionEnv(s.env) {
		return false
	}
	if s.pulseMailer == nil {
		return false
	}
	return s.pulseMailer.AllowsPreviewURL()
}

// validate enforces the startup invariants. Returns the most specific
// error so misconfiguration is obvious in logs. May mutate cfg to
// apply safe defaults (e.g., Addr) in non-production environments.
func validate(cfg *Config) error {
	// Fail closed on an unrecognized HR_ENV before any gate reads it:
	// a typo or unlisted label must refuse to start, not silently get
	// the permissive (non-production) treatment.
	if !isKnownEnv(cfg.Env) {
		return fmt.Errorf("unrecognized HR_ENV=%q: must be one of local, dev, development, staging, test, production, prod (empty defaults to local)", cfg.Env)
	}
	devOn := cfg.DevAuthEnv == "true"
	envProd := IsProductionEnv(cfg.Env)

	// --- encryption key ---
	if cfg.EncryptionKey == "" {
		return errors.New("HR_COACHING_NOTE_KEY must be set")
	}
	if envProd {
		if cfg.EncryptionKey == envExampleEncryptionKey {
			return errors.New("HR_COACHING_NOTE_KEY is the .env.example default — refusing to start with HR_ENV=production")
		}
		if len(cfg.EncryptionKey) < minProdKeyLen {
			return fmt.Errorf("HR_COACHING_NOTE_KEY must be at least %d characters when HR_ENV=production", minProdKeyLen)
		}
	}

	// --- listen address ---
	if cfg.Addr == "" {
		if envProd {
			return errors.New("HR_DASHBOARD_ADDR must be explicitly set when HR_ENV=production")
		}
		cfg.Addr = "127.0.0.1:8090"
	}

	// --- dev auth + env interaction ---
	if devOn && envProd {
		return fmt.Errorf("refusing to start with DEV_AUTH_ENABLED=true while HR_ENV=%q", cfg.Env)
	}

	// --- dev auth must not be internet-reachable (defense in depth) ---
	// Beyond the env gate: if a non-local instance advertises a public URL
	// (a tunnel/ngrok or a real deploy) and dev auth is on, the
	// X-Dev-Actor-Id header lets anyone who reaches that URL impersonate
	// any active person. Refuse regardless of HR_ENV, keyed on
	// reachability — this covers the "staging" path over the real-data DB,
	// which the production-only gate above does not. Local/test envs are
	// exempt: a fixture public URL there is not a real exposure.
	if devOn && !isLocalEnv(cfg.Env) && isPubliclyReachable(cfg.PublicBaseURL) {
		return fmt.Errorf("refusing to start: DEV_AUTH_ENABLED=true with a non-local HR_DASHBOARD_PUBLIC_URL (%s) — dev-auth header impersonation must not be reachable on the public internet", cfg.PublicBaseURL)
	}

	// --- auth path availability ---
	// In production-tagged envs, give the production-specific error
	// message first so the operator sees exactly which env vars are
	// missing rather than the generic "enable DEV_AUTH_ENABLED" hint
	// (which is meaningless in prod).
	oauthConfigured := cfg.AuthConfig.GoogleClientID != "" &&
		cfg.AuthConfig.GoogleClientSecret != "" &&
		cfg.AuthConfig.GoogleRedirectURL != ""
	if envProd {
		switch {
		case cfg.AuthConfig.GoogleClientID == "":
			return errors.New("HR_ENV=production requires GOOGLE_OAUTH_CLIENT_ID")
		case cfg.AuthConfig.GoogleClientSecret == "":
			return errors.New("HR_ENV=production requires GOOGLE_OAUTH_CLIENT_SECRET")
		case cfg.AuthConfig.GoogleRedirectURL == "":
			return errors.New("HR_ENV=production requires GOOGLE_OAUTH_REDIRECT_URL")
		}
	}
	if !devOn && !oauthConfigured {
		return errors.New("no auth path available: enable DEV_AUTH_ENABLED for local, or configure GOOGLE_OAUTH_CLIENT_ID/SECRET/REDIRECT_URL")
	}

	// --- production-only checks ---
	if envProd {
		if cfg.AuthConfig.GoogleHostedDomain == "" {
			return errors.New("HR_ENV=production requires GOOGLE_OAUTH_HOSTED_DOMAIN to restrict sign-in to the organisation's Workspace")
		}
		if !cfg.AuthConfig.SecureCookies {
			return errors.New("HR_ENV=production requires Secure cookies — Config.AuthConfig.SecureCookies must be true (EnvConfig sets this automatically)")
		}
		if err := validateProdDBURL("APP_DATABASE_URL", cfg.AppDBURL, appDevPasswordSubstring); err != nil {
			return err
		}
		// MigrationDBURL is optional from the server's POV (it doesn't
		// connect with it), but if the operator left the local-dev
		// value in env we want to refuse — that signals a confused
		// production deployment.
		if cfg.MigrationDBURL != "" {
			if err := validateProdDBURL("DATABASE_URL", cfg.MigrationDBURL, migrationDevPasswordSubstring); err != nil {
				return err
			}
		}
		// HR_DASHBOARD_PUBLIC_URL must be an explicit https URL in
		// production. Without it the /pulse/{token} links would
		// default to "http://"+Addr, which is unusable (and a
		// security regression) for real contractor emails.
		if cfg.PublicBaseURL == "" {
			return errors.New("HR_ENV=production requires HR_DASHBOARD_PUBLIC_URL")
		}
		if !strings.HasPrefix(cfg.PublicBaseURL, "https://") {
			return errors.New("HR_ENV=production requires HR_DASHBOARD_PUBLIC_URL to start with https://")
		}
	}

	return nil
}

const (
	// envExampleEncryptionKey is the literal value shipped in
	// .env.example for HR_COACHING_NOTE_KEY. We block it in prod so a
	// "forgot to set the real key" deploy fails closed rather than
	// silently encrypting everything with a public placeholder.
	envExampleEncryptionKey = "local-dev-key-not-for-production"
	// minProdKeyLen is a heuristic lower bound. A real per-environment
	// key supplied by a secret store is going to be much longer; this
	// catches the case of someone setting HR_COACHING_NOTE_KEY="x" to
	// "satisfy" the empty-check.
	minProdKeyLen = 16

	// Default DB passwords from .env.example. validateProdDBURL refuses
	// any production URL that still contains them.
	appDevPasswordSubstring       = "app_dev_password"
	migrationDevPasswordSubstring = "migration_dev_password"
)

// validateProdDBURL refuses obviously-misconfigured production DB
// URLs: empty, still carrying the .env.example default password, or
// targeting localhost. The localhost check catches the
// "I forgot to change DATABASE_URL" case; a real production deploy
// connects to a managed DB host, not 127.0.0.1.
func validateProdDBURL(name, url, defaultPasswordSubstring string) error {
	if url == "" {
		return fmt.Errorf("%s must be set when HR_ENV=production", name)
	}
	if strings.Contains(url, defaultPasswordSubstring) {
		return fmt.Errorf("%s contains the .env.example default password — refusing to start with HR_ENV=production", name)
	}
	if strings.Contains(url, "@127.0.0.1") || strings.Contains(url, "@localhost") {
		return fmt.Errorf("%s targets localhost — refusing to start with HR_ENV=production", name)
	}
	return nil
}

// Handler returns the configured http.Handler. main.go wraps this with
// http.Server for ListenAndServe; tests use httptest.NewServer with it.
//
// Route layout & middleware stack:
//
//	GET  /auth/info       public                   (no middleware)
//	GET  /auth/login      public + IP rate limit
//	GET  /auth/callback   public + IP rate limit
//	POST /auth/logout     RequireSession + CSRF + per-actor rate limit
//	/api/...              RequireSession + CSRF + per-actor rate limit (writes only)
//	/                     static files (no middleware)
//
// Notes:
//   - The CSRF middleware is method-aware: it short-circuits on
//     GET/HEAD/OPTIONS so timeline reads aren't affected.
//   - Rate-limit middleware on /api/* counts every authenticated
//     request, not just writes. Read volume from a single lead is
//     well below the 60/min ceiling.
//   - /auth/login + /auth/callback are wrapped individually because
//     they need a per-IP bucket, not per-actor.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Health endpoints. Public, no auth, no CSRF, no rate limit
	// (operational probes should never be rejected by an
	// over-eager limiter). No sensitive config in the responses.
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)

	// Public auth endpoints: /auth/info has no rate limit (cheap GET);
	// /auth/login + /auth/callback are per-IP to slow brute attempts.
	mux.HandleFunc("GET /auth/info", s.auth.HandleInfo)
	mux.Handle("GET /auth/login",
		s.loginLimiter.RateLimitByIP(http.HandlerFunc(s.auth.HandleLogin)))
	mux.Handle("GET /auth/callback",
		s.loginLimiter.RateLimitByIP(http.HandlerFunc(s.auth.HandleCallback)))

	// Authenticated logout: requires a session, requires a CSRF
	// token, rate-limited per actor.
	logoutChain := s.auth.RequireSession(s.devAuthOn)(
		s.auth.RequireCSRFForWrites(
			s.logoutLimiter.RateLimitByActor(
				http.HandlerFunc(s.auth.HandleLogout))))
	mux.Handle("POST /auth/logout", logoutChain)

	// Authenticated API surface.
	apiMux := http.NewServeMux()
	apiMux.HandleFunc("GET /api/me", s.handleMe)
	apiMux.HandleFunc("GET /api/contractors", s.handleListContractors)
	apiMux.HandleFunc("GET /api/contractors/{id}/timeline", s.handleTimeline)
	apiMux.HandleFunc("POST /api/coaching-notes", s.handleCreateNote)
	apiMux.HandleFunc("POST /api/coaching-notes/{id}/redaction-requests", s.handleRequestRedaction)

	// Redaction review queue (M2.1, M2.2a). Role check lives inside
	// each handler — lead/contractor actors get a uniform 404 so the
	// queue can't be discovered by probing.
	//
	// /resolved is registered BEFORE /{requestId} so Go's stdlib mux
	// picks the literal route over the path-parameter pattern. (The
	// 1.22 mux ranks more-specific patterns first regardless of
	// declaration order, but listing /resolved first keeps intent
	// readable.)
	// Sources (M2.3). All paths audit-checked at the service layer.
	// /open is registered before /{id} so the literal segment wins.
	apiMux.HandleFunc("POST /api/coaching-notes/{id}/sources", s.handleAttachSource)
	apiMux.HandleFunc("GET /api/sources/{id}/open", s.handleOpenSource)
	apiMux.HandleFunc("POST /api/sources/{id}/redact", s.handleRedactSource)
	apiMux.HandleFunc("GET /api/sources/{id}", s.handleReadSource)

	apiMux.HandleFunc("GET /api/redaction-queue", s.handleListRedactionQueue)
	apiMux.HandleFunc("GET /api/redaction-queue/resolved", s.handleListResolvedRedactionQueue)
	apiMux.HandleFunc("GET /api/redaction-queue/{requestId}", s.handleRedactionQueueDetail)
	apiMux.HandleFunc("POST /api/redaction-queue/{requestId}/approve", s.handleApproveRedaction)
	apiMux.HandleFunc("POST /api/redaction-queue/{requestId}/reject", s.handleRejectRedaction)

	// Meetings (M3.1a). List is RLS-only; detail + open both flow
	// through meetings.ReadMeeting which lands the audit-row pair.
	// /open registered before /{id} so the literal segment wins
	// (matches the sources pattern).
	apiMux.HandleFunc("GET /api/contractors/{id}/meetings", s.handleListMeetings)
	// M3.4.1 Stage 1 — meeting detail page endpoint. Lead-scoped
	// via RLS plus the route-level cid==subject_person_id check
	// enforced inside the handler (design §6a, binding). Audits
	// one read-row pair via meetings.ReadMeeting; mismatched
	// contractor id collapses to uniform 404 AFTER the load
	// succeeds but BEFORE any rendering.
	apiMux.HandleFunc("GET /api/contractors/{cid}/meetings/{mid}", s.handleContractorMeetingDetail)
	// M3.4.1 Stage 3 — transcript-sentences endpoint. Gated at
	// runtime on the Fireflies posture being configured. Same
	// route-level cid==subject_person_id assertion; refuses with
	// uniform 404 on any gate failure (posture, scope, RLS,
	// availability). Writes one audit.transcript_fetches row per
	// attempt; transcript content is NEVER persisted.
	apiMux.HandleFunc("GET /api/contractors/{cid}/meetings/{mid}/transcript", s.handleContractorMeetingTranscript)
	// M3.4.1 Stage 2 — Fireflies-native summary endpoint. Same
	// three-gate stack as the transcript endpoint. Writes one
	// audit.transcript_fetches row with fetch_kind='summary'
	// per attempt; summary content is NEVER persisted.
	// Response carries only Fireflies-native fields (overview,
	// shortSummary, actionItems, topicsDiscussed, outline) —
	// no sentiment / score / risk / ranking / performance.
	apiMux.HandleFunc("GET /api/contractors/{cid}/meetings/{mid}/summary", s.handleContractorMeetingSummary)
	// M3.4.1 Stage 4 — lead-prep generate (POST) + read (GET).
	// Four-gate stack: BOTH posture gates required (Fireflies +
	// LLM), BOTH clients wired, route cid==subject_person_id
	// assertion, service-level RLS/availability/validation.
	//
	// POST generates a new artifact (7-day TTL, pgcrypto-
	// encrypted body, structured-output validator rejects banned
	// vocabulary). GET returns the latest non-expired non-
	// redacted artifact for the (lead, meeting) pair.
	//
	// Both endpoints set Cache-Control: no-store. POST is lead-
	// triggered ONLY (no auto-generate); the UI button is the
	// audit trigger. Re-clicks generate new rows.
	apiMux.HandleFunc("POST /api/contractors/{cid}/meetings/{mid}/lead-prep", s.handleContractorMeetingLeadPrepGenerate)
	apiMux.HandleFunc("GET /api/contractors/{cid}/meetings/{mid}/lead-prep", s.handleContractorMeetingLeadPrepRead)
	// M3.5 sync-status indicator. RLS-only, lead-scoped, no audit
	// purpose (aggregate counts only). Registered before
	// /api/meetings/{id} so Go 1.22+ ServeMux's literal-preferred
	// matching routes "sync-status" away from the uuid-shaped
	// detail handler.
	apiMux.HandleFunc("GET /api/meetings/sync-status", s.handleMeetingsSyncStatus)
	apiMux.HandleFunc("GET /api/meetings/{id}/open", s.handleOpenMeeting)
	apiMux.HandleFunc("GET /api/meetings/{id}", s.handleReadMeeting)

	// M4.3 commit C — Clients / Events / Offers (lead create +
	// read). Every handler in clientsledger.go gates on
	// m4ClientsEnabled() at the top, returning uniform 404 when
	// the feature flag is unset. Routes register unconditionally
	// so the flag toggle takes effect on the NEXT request
	// without a process restart (per A1 binding).
	apiMux.HandleFunc("GET  /api/clients", s.handleListClients)
	apiMux.HandleFunc("POST /api/clients", s.handleCreateClient)
	apiMux.HandleFunc("GET  /api/clients/{id}", s.handleReadClient)
	apiMux.HandleFunc("POST /api/clients/{id}/contacts", s.handleAddContact)
	apiMux.HandleFunc("POST /api/clients/{id}/events", s.handleCreateEvent)
	apiMux.HandleFunc("GET  /api/events/{id}", s.handleReadEvent)
	apiMux.HandleFunc("POST /api/events/{id}/offers", s.handleCreateDraftOffer)

	// M4.3 commit D — offer state transitions. Flips draft to sent
	// and freezes the snapshot (A4). Same flag gate as commit C.
	apiMux.HandleFunc("POST /api/events/{eventId}/offers/{offerId}/send", s.handleSendOffer)

	// M4.3 commit E — assignment + contractor read-only surface.
	// Lead assigns a contractor to an event; contractor reads
	// their own assigned events (audited per A8). Same flag gate.
	apiMux.HandleFunc("POST /api/events/{eventId}/assignments", s.handleAssignContractor)
	apiMux.HandleFunc("GET  /api/me/client-events", s.handleListContractorEvents)
	apiMux.HandleFunc("GET  /api/me/client-events/{eventId}", s.handleReadContractorEvent)

	// M4.3 commit F — ledger append (lead-only) + projected
	// total / signed delta surfaced inline on both event-detail
	// responses. Same flag gate as the rest of M4.3.
	apiMux.HandleFunc("POST /api/events/{eventId}/ledger", s.handleAppendLedgerEntry)

	// M4.2 slice C — subject-authored profile surface.
	// GET /api/me/profile        — actor reads own
	// PATCH /api/me/profile      — actor upserts own
	// GET /api/people/{id}/profile — actor reads someone
	//                                 (self OR lead-of); lead
	//                                 reads are audited under
	//                                 record_type='person_profile'.
	apiMux.HandleFunc("GET   /api/me/profile", s.handleGetMyProfile)
	apiMux.HandleFunc("PATCH /api/me/profile", s.handlePatchMyProfile)
	apiMux.HandleFunc("GET   /api/people/{personId}/profile", s.handleGetPersonProfile)

	// M5.x profile photos — managed upload + authenticated
	// serve.  POST writes a re-encoded 512×512 JPEG to disk
	// and updates the actor's profile_photo_url; GET serves
	// the bytes after running the same authorization gate the
	// profile-read endpoint uses.
	apiMux.HandleFunc("POST /api/me/profile/photo", s.handleUploadMyProfilePhoto)
	apiMux.HandleFunc("GET  /api/profile-photos/{personId}/{filename}", s.handleServeProfilePhoto)

	// M4.1 slice C — Team roster read-only surface.
	// GET /api/team             — actor reads their own team
	// GET /api/teams/{teamId}   — actor reads explicit team
	//                              (must match own resolved
	//                              teamId; otherwise uniform 404)
	// Both audit one team_view auth + delivery pair per
	// successful fetch (A3). Pulse + kudos are honest stubs
	// in slice C; slices D + E fill them in without changing
	// the JSON keys.
	apiMux.HandleFunc("GET /api/team", s.handleGetMyTeam)
	apiMux.HandleFunc("GET /api/teams/{teamId}", s.handleGetExplicitTeam)

	// M4.1 slice E — team pulse aggregate (descriptive metrics
	// only; no free-text bodies). Default = All Team; lead may
	// pass ?memberId={contractorId} for the per-teammate
	// filter. Contractors are §5.4-blocked from per-teammate
	// scoping. Audits one team_view auth + delivery pair per
	// fetch (A3); no new audit purpose.
	apiMux.HandleFunc("GET /api/teams/{teamId}/pulse", s.handleGetTeamPulse)

	// M4.1 slice D — Kudos thread (create + read + tombstone).
	// GET    /api/teams/{teamId}/kudos          — list page
	// POST   /api/teams/{teamId}/kudos          — create
	// DELETE /api/teams/{teamId}/kudos/{postId} — tombstone
	// A2 binding: NO PATCH route — body edits are deferred.
	// GET emits one team_view auth + delivery pair per fetch
	// (A3); POST + DELETE emit one team_kudos_write row each
	// (outcome=created / redacted). Cross-team attempts are
	// uniform 404; same-team-but-non-moderator on DELETE is
	// 403 forbidden.
	apiMux.HandleFunc("GET    /api/teams/{teamId}/kudos", s.handleGetKudos)
	apiMux.HandleFunc("POST   /api/teams/{teamId}/kudos", s.handleCreateKudos)
	apiMux.HandleFunc("DELETE /api/teams/{teamId}/kudos/{postId}", s.handleDeleteKudos)

	// M5.1 slice D — account invites. Authenticated, inside the
	// /api/ chain (CSRF + per-actor rate limit on writes). The
	// service is wired by WithInvites; until then handlers return
	// 500 (service-not-configured branch).
	apiMux.HandleFunc("POST /api/invites", s.handleCreateInvite)
	apiMux.HandleFunc("GET  /api/invites", s.handleListInvites)
	apiMux.HandleFunc("POST /api/invites/{id}/revoke", s.handleRevokeInvite)
	apiMux.HandleFunc("POST /api/invites/{id}/email-retry", s.handleEmailRetryInvite)

	// Pulse (M3.2a) — lead-side. Authenticated routes inside the
	// /api/ chain (RequireSession + CSRF + per-actor rate limit).
	apiMux.HandleFunc("POST /api/pulse/invitations", s.handleCreatePulse)
	apiMux.HandleFunc("GET /api/contractors/{id}/pulse", s.handlePulseMetrics)
	apiMux.HandleFunc("GET /api/contractors/{id}/pulse/invitations", s.handleListPulseInvitations)
	apiMux.HandleFunc("GET /api/pulse/responses/{id}", s.handleReadPulseFreeText)

	// M5.1 slice E — bulk pulse send from the team page +
	// template list for the modal dropdown. The bulk send is
	// lead-only and authenticated; cross-team / non-lead actors
	// collapse to uniform 404.
	apiMux.HandleFunc("POST /api/teams/{teamId}/pulses", s.handleBulkSendPulses)
	apiMux.HandleFunc("GET  /api/pulse/templates", s.handleListPulseTemplates)

	// PR C: /api chain wires RequireSession + CSRF + per-actor
	// rate-limit around apiMux. The X-Content-Type-Options:
	// nosniff header is NOT set here; it's applied at the
	// outermost layer in apiPrefixNosniffMiddleware (see the
	// return statement of this function) so the header lands
	// on every API response — including the canonicalization
	// 307s that the stdlib http.ServeMux emits BEFORE this
	// chain runs (e.g. `GET /api` → 307 to /api/).
	apiChain := s.auth.RequireSession(s.devAuthOn)(
		s.auth.RequireCSRFForWrites(
			s.writeLimiter.RateLimitByActor(apiMux)))
	mux.Handle("/api/", apiChain)

	// Pulse (M3.2a) — UNAUTHENTICATED contractor surface. Outside
	// the /api/ chain because contractors have no session. Per-IP
	// rate-limited; the CSRF middleware deliberately does NOT apply
	// (contractors can't supply a session-bound CSRF token).
	//
	// The handler itself enforces the security boundary: token
	// hashing happens server-side, the responder Postgres role is
	// the only path to the underlying rows, and every "invalid /
	// expired / consumed" case collapses to the same uniform copy.
	//
	// IMPORTANT: r.URL.Path includes the raw token. The request log
	// middleware uses auth.RedactSensitivePath so /pulse/{token}
	// renders as /pulse/[redacted] in structured logs. Panic
	// recovery uses the same scrubber.
	pulseChain := s.pulseLimiter.RateLimitByIP(http.HandlerFunc(s.handlePulseTokenRoute))
	mux.Handle("GET /pulse/{token}", pulseChain)
	mux.Handle("POST /pulse/{token}", pulseChain)

	// M5.1 slice D — invite landing. Public surface (no session
	// required). Per-IP rate limited via the same pulseLimiter
	// bucket since the abuse shape is identical (token-bound
	// path, no CSRF available). The path is registered in
	// auth.RedactSensitivePath so structured request logs render
	// it as /invite/[redacted].
	inviteChain := s.pulseLimiter.RateLimitByIP(http.HandlerFunc(s.handleInviteLanding))
	mux.Handle("GET /invite/{token}", inviteChain)

	// Static files (lead UI). Strip the "web/" prefix from the embed
	// path so /index.html etc. resolve to the right files.
	webSub, err := fs.Sub(staticFiles, "web")
	if err != nil {
		// Embed paths are validated at build time; this is unreachable
		// in a correctly-built binary.
		panic(fmt.Sprintf("api: failed to scope embed FS: %v", err))
	}
	mux.Handle("/", spaFallbackHandler(webSub))

	// Outer wrap order (top = outermost):
	//   RequestLogMiddleware — generates request_id, captures status
	//   recoveryMiddleware   — catches handler panics, writes 500
	//   [route-specific middleware: rate limit / auth / csrf]
	//   handler
	//
	// Recovery sits INSIDE log so the eventual http_request log line
	// captures recovery's 500 in the status field. The log middleware
	// itself is straight-line code; a panic there is virtually
	// impossible, and we accept that risk to avoid the alternative
	// (status=0 / status=200 on every panic).
	//
	// PR C revision 2: apiPrefixNosniffMiddleware sits at the
	// OUTERMOST layer so X-Content-Type-Options: nosniff lands
	// on every API response — including the stdlib
	// http.ServeMux canonicalization 307s (`GET /api` →
	// /api/, `GET /api//me` → /api/me, `GET /api/../api/me` →
	// /api/me) that fire BEFORE the registered /api/ handler
	// runs. The middleware checks isAPIPath(r.URL.Path) so
	// non-API surfaces (/auth/login, /pulse/{token}, /healthz,
	// static files) are not affected.
	return apiPrefixNosniffMiddleware(auth.RequestLogMiddleware(recoveryMiddleware(mux)))
}

// spaFallbackHandler wraps the embedded static-file server with a
// fallback to index.html for any client-side route that doesn't
// match a real static file. This is what lets the SPA serve
// arbitrary URLs like /contractors/{cid}/meetings/{mid} (M3.4.1
// Stage 1) — the browser navigates to the URL, the server
// returns index.html, and the SPA's JS reads location.pathname
// and renders the right view.
//
// Contract:
//   - If the requested path resolves to an actual file in the
//     embed (e.g. "/", "/index.html", "/app.js", "/styles.css"),
//     serve it normally. The default behaviour of /, which
//     resolves to index.html via FileServerFS, is preserved.
//   - Otherwise, serve index.html. The SPA reads
//     location.pathname client-side and dispatches.
//
// API routes are registered with explicit prefixes on apiMux and
// are not affected by this handler — they win the route match
// before the fallback fires. The mux registration order
// (apiMux mounted on / via mux.Handle) means apiMux handles its
// own 404s for unknown /api/* paths; only paths that miss every
// registered API prefix reach this fallback. Those are always
// SPA routes by construction.
//
// One subtle case: a path like "/foo.css" that doesn't exist in
// the embed would also be served index.html under this contract.
// That's a deliberate choice — the alternative (404 on unknown
// "asset-like" paths) requires us to enumerate which extensions
// count as assets, and a future SPA route called e.g. "/about"
// would then have to dodge the asset list. The browser will
// surface the wrong-content-type if a developer mistakenly
// references a missing CSS file; that's a cheap cost in exchange
// for not having to maintain an asset-extension allowlist.
func spaFallbackHandler(webSub fs.FS) http.Handler {
	fileServer := http.FileServerFS(webSub)
	indexBytes, indexErr := fs.ReadFile(webSub, "index.html")
	if indexErr != nil {
		// Embed paths validated at build time; this is unreachable
		// in a correctly-built binary, same as the fs.Sub call.
		panic(fmt.Sprintf("api: failed to read embedded index.html: %v", indexErr))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Root path delegates to FileServerFS so it serves
		// index.html naturally (preserving the existing
		// Content-Type, Etag, Last-Modified headers).
		clean := r.URL.Path
		if clean == "" || clean == "/" {
			fileServer.ServeHTTP(w, r)
			return
		}
		// Check whether the requested path exists in the embed.
		// fs.Stat returns nil error iff the file exists. Strip
		// the leading "/" because embed FS paths are relative.
		if _, err := fs.Stat(webSub, strings.TrimPrefix(clean, "/")); err == nil {
			fileServer.ServeHTTP(w, r)
			return
		}
		// Unknown path → serve index.html. The SPA's JS reads
		// location.pathname and dispatches. We write the bytes
		// directly rather than redirecting so the URL is preserved
		// (the SPA needs to see /contractors/.../meetings/... in
		// location.pathname).
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(indexBytes)
	})
}

// handleHealthz reports process liveness. Does not touch the database,
// does not return any configuration. The probe just needs to know
// "is the binary still up and serving HTTP?".
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

// handleReadyz reports whether the server is ready to handle requests.
// Checks DB connectivity with a cheap `SELECT 1`. Returns 503 if the
// pool can't acquire / query within a short timeout.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	var one int
	if err := s.pool.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		// Do NOT include the error string in the response — it could
		// carry connection-string details on some drivers. Logged
		// server-side instead.
		slog.Warn("readyz: db check failed", "err", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"db_unavailable"}`))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ready"}`))
}

// EnvConfig builds a Config from process environment. Convenience for
// main.go; tests construct Config directly. Defaults are not applied
// here — validate() decides which defaults are safe for the
// production-tagged environment.
func EnvConfig() Config {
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
		Addr:           os.Getenv("HR_DASHBOARD_ADDR"),
		DevAuthEnv:     os.Getenv("DEV_AUTH_ENABLED"),
		Env:            normalizeEnv(os.Getenv("HR_ENV")),
		EncryptionKey:  os.Getenv("HR_COACHING_NOTE_KEY"),
		AuthConfig:     authCfg,
		AppDBURL:       os.Getenv("APP_DATABASE_URL"),
		MigrationDBURL: os.Getenv("DATABASE_URL"),
		PublicBaseURL:  os.Getenv("HR_DASHBOARD_PUBLIC_URL"),
		UploadDir:      os.Getenv("HR_DASHBOARD_UPLOAD_DIR"),
	}
}

// secureCookiesFor returns true when the environment is anything but
// local — Secure cookies require HTTPS, which we don't run locally.
func secureCookiesFor(env string) bool {
	switch normalizeEnv(env) {
	case "", "local", "dev", "development":
		return false
	default:
		return true
	}
}

// normalizeEnv canonicalises an HR_ENV value before any gate compares
// it. Casing and surrounding whitespace must never be able to flip a
// security check: without this, HR_ENV="Production" or "prod " reads as
// a non-production environment and silently disables the dev-auth
// refusal, the OAuth requirement, and the ConsoleMailer ban.
func normalizeEnv(env string) string {
	return strings.ToLower(strings.TrimSpace(env))
}

// IsProductionEnv reports whether an HR_ENV value names a production
// environment. It fails closed by normalising first, so every caller
// (validate, the preview-URL gates, cmd/hr_dashboard_server) shares one
// definition instead of re-implementing the comparison inconsistently.
func IsProductionEnv(env string) bool {
	switch normalizeEnv(env) {
	case "production", "prod":
		return true
	default:
		return false
	}
}

// isKnownEnv reports whether HR_ENV is a recognised environment name.
// HR_ENV is a CLOSED set: the production names above plus the
// non-production names below. validate() refuses to start on anything
// else, so a typo or an unlisted label (e.g. "production-eu") cannot
// silently fall into the permissive (non-production) branch and disable
// the dev-auth refusal, OAuth requirement, or ConsoleMailer ban. This is
// the fail-closed property: unknown means refuse, not "assume safe".
func isKnownEnv(env string) bool {
	switch normalizeEnv(env) {
	case "production", "prod": // production (strict gates)
		return true
	case "", "local", "dev", "development", "staging", "test": // non-production
		return true
	default:
		return false
	}
}

// isLocalEnv reports whether HR_ENV names a purely-local or test
// environment — one that is never a real public deployment. Used to
// scope the public-exposure dev-auth guard: a fixture public URL in a
// local/test env is not a real internet exposure, whereas a public URL
// under "staging"/"production" is.
func isLocalEnv(env string) bool {
	switch normalizeEnv(env) {
	case "", "local", "dev", "development", "test":
		return true
	default:
		return false
	}
}

// isPubliclyReachable reports whether a public base URL points at a
// non-local host — i.e. the instance is reachable off-box (a tunnel like
// ngrok, or a real deployment). Empty means not published. Fails closed:
// a set-but-unparseable URL counts as reachable.
func isPubliclyReachable(publicURL string) bool {
	publicURL = strings.TrimSpace(publicURL)
	if publicURL == "" {
		return false
	}
	u, err := url.Parse(publicURL)
	if err != nil {
		return true
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return false
	default:
		return true
	}
}
