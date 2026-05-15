package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// Handlers carries the dependencies the auth HTTP endpoints need.
// Wired up in api.NewServer; the constructor returns nil oauth fields
// when the Google OAuth credentials aren't configured, in which case
// /auth/login returns 503 rather than crashing.
type Handlers struct {
	Cfg         *Config
	Pool        *pgxpool.Pool
	Sessions    *SessionStore
	Identities  *PersonIdentityStore
	OAuthStates *OAuthStateStore
	Verifier    TokenVerifier
	OAuthConfig *oauth2.Config // nil when Google OAuth isn't configured
	NowFunc     func() time.Time

	// DevAuthEnabled is reflected in /auth/info so the UI knows
	// whether to render the dev actor selector. The session middleware
	// is the actual authority on whether to honour the header; this
	// is a UI-affordance hint only.
	DevAuthEnabled bool

	// ExchangeFunc swaps an authorization code for an id_token. The
	// default impl calls OAuthConfig.Exchange and extracts the
	// id_token extra. Tests override this to skip the live Google
	// round-trip — the rest of the callback (state check, identity
	// resolution, session creation) is exercised against the real DB.
	ExchangeFunc func(ctx context.Context, code string) (idToken string, err error)

	// PendingInviteClaim is the A1-binding hook called by
	// resolveIdentity AFTER LookupBySubject + LinkByEmail both
	// fail. Returns the resolved invitee's person_id + identity_id
	// when the claim succeeds; returns ErrIdentityNotLinked
	// (preserved as the third-branch neutral deny) when no pending
	// invite matches. The auth handler does NOT import
	// internal/invites directly — production wiring sets this hook
	// to a function backed by invites.ClaimPendingInviteByEmail.
	//
	// Tests can leave this nil to exercise the original two-branch
	// resolution, or set it to a stub to drive the third branch.
	PendingInviteClaim PendingInviteClaimer
}

// PendingInviteClaimer is the function shape resolveIdentity uses
// to attempt an invite claim. Implementation lives in
// internal/invites (slice D); this interface keeps the auth package
// free of an invite-package import.
type PendingInviteClaimer func(
	ctx context.Context,
	provider, claimsEmail, providerSubject string,
) (personID, identityID uuid.UUID, err error)

func NewHandlers(pool *pgxpool.Pool, cfg *Config, verifier TokenVerifier) *Handlers {
	cfg.Defaults()
	h := &Handlers{
		Cfg:         cfg,
		Pool:        pool,
		Sessions:    &SessionStore{Pool: pool},
		Identities:  &PersonIdentityStore{Pool: pool},
		OAuthStates: &OAuthStateStore{Pool: pool},
		Verifier:    verifier,
		NowFunc:     func() time.Time { return time.Now().UTC() },
	}
	if cfg.GoogleClientID != "" && cfg.GoogleClientSecret != "" && cfg.GoogleRedirectURL != "" {
		h.OAuthConfig = &oauth2.Config{
			ClientID:     cfg.GoogleClientID,
			ClientSecret: cfg.GoogleClientSecret,
			RedirectURL:  cfg.GoogleRedirectURL,
			Scopes:       []string{"openid", "email", "profile"},
			Endpoint:     google.Endpoint,
		}
	}
	h.ExchangeFunc = h.defaultExchange
	return h
}

// defaultExchange is the production implementation of ExchangeFunc.
// It performs the Google token-endpoint round-trip and pulls the
// id_token claim from the extra fields.
func (h *Handlers) defaultExchange(ctx context.Context, code string) (string, error) {
	tok, err := h.OAuthConfig.Exchange(ctx, code)
	if err != nil {
		return "", err
	}
	idToken, _ := tok.Extra("id_token").(string)
	if idToken == "" {
		return "", errors.New("no id_token in exchange response")
	}
	return idToken, nil
}

// ServeMux registers the auth routes on a mux. Caller is responsible
// for placing them outside the API auth middleware — /auth/* should
// never require a session.
func (h *Handlers) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/login", h.HandleLogin)
	mux.HandleFunc("GET /auth/callback", h.HandleCallback)
	mux.HandleFunc("POST /auth/logout", h.HandleLogout)
	mux.HandleFunc("GET /auth/info", h.HandleInfo)
}

// HandleInfo returns the configured auth paths so the UI can render
// the right sign-in affordances. Public — does not require a session.
//
// Shape:
//
//	{"googleEnabled": true, "devAuthEnabled": false}
//
// Neither field is sensitive: clients learn nothing they couldn't
// derive by trying /auth/login (503 vs 302) or by inspecting whether
// X-Dev-Actor-Id is honoured.
func (h *Handlers) HandleInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(fmt.Sprintf(
		`{"googleEnabled":%t,"devAuthEnabled":%t}`,
		h.OAuthConfig != nil,
		h.DevAuthEnabled,
	)))
}

// ----------------------------------------------------------------------------
// /auth/login
// ----------------------------------------------------------------------------

// HandleLogin starts the OAuth flow. Generates state + nonce, stores
// hashes in oauth_states, sets the state cookie, redirects to Google.
func (h *Handlers) HandleLogin(w http.ResponseWriter, r *http.Request) {
	if h.OAuthConfig == nil {
		http.Error(w, "Google OAuth is not configured on this server.", http.StatusServiceUnavailable)
		return
	}

	returnTo := sanitizeReturnTo(r.URL.Query().Get("return_to"))

	rawState, rawNonce, err := h.OAuthStates.Issue(r.Context(), returnTo, h.Cfg.OAuthStateTTL)
	if err != nil {
		slog.Error("auth: issue oauth state", "err", err)
		http.Error(w, "Could not start sign-in.", http.StatusInternalServerError)
		return
	}

	setOAuthStateCookie(w, h.Cfg, rawState)

	authURL := h.OAuthConfig.AuthCodeURL(rawState,
		oauth2.AccessTypeOnline,
		oauth2.SetAuthURLParam("nonce", rawNonce),
		oauth2.SetAuthURLParam("prompt", "select_account"),
	)
	if h.Cfg.GoogleHostedDomain != "" {
		authURL += "&hd=" + url.QueryEscape(h.Cfg.GoogleHostedDomain)
	}
	http.Redirect(w, r, authURL, http.StatusFound)
}

// ----------------------------------------------------------------------------
// /auth/callback
// ----------------------------------------------------------------------------

// HandleCallback completes the OAuth flow. Verifies state from cookie
// matches URL state, consumes the stored state/nonce, exchanges the
// code, verifies the ID token, performs identity lookup or one-time
// link-by-email, creates the session, sets the cookie, redirects.
func (h *Handlers) HandleCallback(w http.ResponseWriter, r *http.Request) {
	if h.OAuthConfig == nil {
		http.Error(w, "Google OAuth is not configured on this server.", http.StatusServiceUnavailable)
		return
	}

	urlState := r.URL.Query().Get("state")
	cookieState, err := r.Cookie(h.Cfg.OAuthStateCookie)
	if err != nil || cookieState.Value == "" {
		h.denyCallback(w, r, "missing oauth state cookie")
		return
	}
	clearOAuthStateCookie(w, h.Cfg)
	if !bytesEqual([]byte(urlState), []byte(cookieState.Value)) {
		h.denyCallback(w, r, "state mismatch")
		return
	}

	code := r.URL.Query().Get("code")
	if code == "" {
		if errParam := r.URL.Query().Get("error"); errParam != "" {
			h.denyCallback(w, r, "google error: "+errParam)
			return
		}
		h.denyCallback(w, r, "missing code")
		return
	}

	idToken, err := h.ExchangeFunc(r.Context(), code)
	if err != nil {
		h.denyCallback(w, r, "code exchange failed: "+err.Error())
		return
	}

	claims, err := h.Verifier.Verify(r.Context(), idToken)
	if err != nil {
		h.denyCallback(w, r, "id token verification failed: "+err.Error())
		return
	}

	// Consume the oauth_states row, using the nonce from the ID token.
	returnTo, err := h.OAuthStates.Consume(r.Context(), urlState, claims.Nonce)
	if err != nil {
		h.denyCallback(w, r, "consume state: "+err.Error())
		return
	}

	if err := h.enforceIdentityPolicy(claims); err != nil {
		h.denyCallback(w, r, err.Error())
		return
	}

	identity, err := h.resolveIdentity(r.Context(), claims)
	if err != nil {
		h.denyCallback(w, r, err.Error())
		return
	}

	// Create the session, set the cookie, redirect home.
	sess, rawToken, err := h.Sessions.Create(r.Context(),
		identity.PersonID, identity.ID,
		r.Header.Get("User-Agent"),
		h.Cfg.SessionIdleTTL, h.Cfg.SessionAbsoluteTTL,
	)
	if err != nil {
		slog.Error("auth: create session", "err", err)
		http.Error(w, "Could not start session.", http.StatusInternalServerError)
		return
	}
	setSessionCookie(w, h.Cfg, rawToken, sess.AbsoluteExpiresAt)

	returnTo = sanitizeReturnTo(returnTo)
	http.Redirect(w, r, returnTo, http.StatusFound)
}

// enforceIdentityPolicy applies the configured restrictions to the
// ID-token claims: email_verified must be true; hosted-domain check
// when configured.
func (h *Handlers) enforceIdentityPolicy(claims *TokenClaims) error {
	if !claims.EmailVerified {
		return ErrUnverifiedEmail
	}
	if h.Cfg.GoogleHostedDomain != "" && !strings.EqualFold(claims.HostedDomain, h.Cfg.GoogleHostedDomain) {
		return ErrHostedDomainMismatch
	}
	return nil
}

// resolveIdentity implements the link policy:
//  1. Lookup by (provider, sub). If found, refresh email snapshot
//     and last_seen_at, return.
//  2. Otherwise, attempt one-time link-by-email to an existing
//     people row that has no existing google identity AND
//     auth_active=true.
//  3. Otherwise, attempt the pending-invite claim (M5.1 A1) — a
//     DEDICATED branch that links a Google identity to a
//     pre-created auth_active=false invitee. The branch only
//     activates when PendingInviteClaim is wired. People are
//     never auto-created.
//  4. Otherwise: ErrIdentityNotLinked.
//
// Branches 2 and 3 are DELIBERATELY distinct:
//   - Branch 2 (LinkByEmail) only matches auth_active=true rows,
//     so a stranger with a victim's email can't displace any
//     existing identity.
//   - Branch 3 (PendingInviteClaim) only matches rows that have a
//     pending account_invites row — meaning the email was
//     pre-vouched by an admin / invite_manager / lead. The claim
//     does the auth_active flip + invite-status flip atomically.
//
// A1 binding (design §0): do NOT broaden LinkByEmail to also
// match auth_active=false rows. The semantic gap between "an
// existing active person whose Google identity hasn't been
// linked yet" and "a pre-created invitee whose entire account
// activation hinges on a specific invite row" is large enough
// that they need separate code paths.
func (h *Handlers) resolveIdentity(ctx context.Context, claims *TokenClaims) (PersonIdentity, error) {
	existing, err := h.Identities.LookupBySubject(ctx, "google", claims.Subject)
	if err == nil {
		_ = h.Identities.MarkSeen(ctx, existing.ID, claims.Email, claims.EmailVerified)
		existing.Email = claims.Email
		existing.EmailVerified = claims.EmailVerified
		return existing, nil
	}
	if !errors.Is(err, ErrIdentityNotLinked) {
		return PersonIdentity{}, err
	}

	personID, err := h.Identities.LinkByEmail(ctx, "google", claims.Email)
	if err == nil {
		identity, err := h.Identities.Create(ctx, "google", claims.Subject, personID, claims.Email, claims.EmailVerified)
		if err != nil {
			return PersonIdentity{}, err
		}
		return identity, nil
	}
	if !errors.Is(err, ErrIdentityNotLinked) {
		return PersonIdentity{}, err
	}

	// Branch 3 — pending invite claim. Only attempted when the
	// hook is wired (production path); tests that exercise the
	// original two-branch behavior leave it nil and fall through
	// to the neutral deny.
	if h.PendingInviteClaim != nil {
		invitePersonID, identityID, claimErr := h.PendingInviteClaim(ctx, "google", claims.Email, claims.Subject)
		if claimErr == nil {
			return PersonIdentity{
				ID:              identityID,
				Provider:        "google",
				ProviderSubject: claims.Subject,
				PersonID:        invitePersonID,
				Email:           claims.Email,
				EmailVerified:   claims.EmailVerified,
			}, nil
		}
		// The hook returns ErrIdentityNotLinked when no pending
		// invite matches. Any other error surfaces as a server
		// fault (rather than collapsing into the neutral deny)
		// so a misconfigured deploy doesn't silently accept
		// every sign-in attempt as "no invite."
		if !errors.Is(claimErr, ErrIdentityNotLinked) {
			return PersonIdentity{}, claimErr
		}
	}
	return PersonIdentity{}, ErrIdentityNotLinked
}

func (h *Handlers) denyCallback(w http.ResponseWriter, r *http.Request, reason string) {
	slog.Warn("auth: callback denied", "reason", reason)
	// Generic message to the caller — specifics live in server logs.
	http.Error(w,
		"Sign-in could not be completed. Try again, or contact an administrator if the problem persists.",
		http.StatusUnauthorized,
	)
}

// ----------------------------------------------------------------------------
// /auth/logout
// ----------------------------------------------------------------------------

// HandleLogout revokes the current session (if any) and clears the
// cookie. Always returns 204 — the act of "I want to be logged out"
// shouldn't depend on whether there was a session to revoke.
func (h *Handlers) HandleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(h.Cfg.SessionCookieName); err == nil && c.Value != "" {
		if sess, lookupErr := h.Sessions.Lookup(r.Context(), c.Value, h.Cfg.SessionIdleTTL); lookupErr == nil {
			_ = h.Sessions.Revoke(r.Context(), sess.ID)
		}
	}
	clearSessionCookie(w, h.Cfg)
	w.WriteHeader(http.StatusNoContent)
}

// ----------------------------------------------------------------------------
// Helpers
// ----------------------------------------------------------------------------

// sanitizeReturnTo validates a post-login redirect target. Returns the
// input unchanged when it is a safe app-local relative path; returns
// "/" otherwise.
//
// Safe means ALL of:
//   - non-empty
//   - starts with exactly one leading "/" (rejects "//evil.example",
//     which http.Redirect would honour as a scheme-relative URL
//     and use to bounce the user off-domain after authentication)
//   - contains no backslashes (some browsers normalise "\" to "/",
//     turning "/\evil.example" into a scheme-relative redirect)
//   - contains no ASCII control characters (CR/LF/NUL/etc., which can
//     smuggle headers via http.Redirect's Location value)
//   - parses as a URL with empty Scheme and empty Host
//
// PR A: previously this gate was strings.HasPrefix(returnTo, "/"),
// which accepted "//evil.example" — a scheme-relative URL that
// http.Redirect sends off-site. That is an open-redirect on the
// post-authentication boundary and a phishing primer.
func sanitizeReturnTo(returnTo string) string {
	const fallback = "/"
	if returnTo == "" {
		return fallback
	}
	// Reject scheme-relative ("//...") explicitly. strings.HasPrefix
	// must match exactly one leading slash.
	if !strings.HasPrefix(returnTo, "/") || strings.HasPrefix(returnTo, "//") {
		return fallback
	}
	// Reject backslashes — some clients fold these to "/", which can
	// reconstruct a scheme-relative redirect from a single-slash input.
	if strings.ContainsRune(returnTo, '\\') {
		return fallback
	}
	// Reject ASCII control characters. http.Redirect copies the
	// Location header verbatim; CR/LF here would split headers.
	for _, r := range returnTo {
		if r < 0x20 || r == 0x7f {
			return fallback
		}
	}
	// Parse as a URL and require it to be purely relative — no
	// Scheme, no Host. This catches stranger encodings that the
	// string checks above don't.
	parsed, err := url.Parse(returnTo)
	if err != nil {
		return fallback
	}
	if parsed.Scheme != "" || parsed.Host != "" {
		return fallback
	}
	if !strings.HasPrefix(parsed.Path, "/") {
		return fallback
	}
	return returnTo
}

// LookupSessionActor resolves a request to a SessionActor by reading
// the session cookie, looking up the session row, and joining to the
// person + identity for the display fields. Used by the auth
// middleware. Returns ErrNoSession when no cookie or no active row.
func (h *Handlers) LookupSessionActor(ctx context.Context, sessionCookieValue string) (SessionActor, error) {
	sess, err := h.Sessions.Lookup(ctx, sessionCookieValue, h.Cfg.SessionIdleTTL)
	if err != nil {
		return SessionActor{}, err
	}
	var actor SessionActor
	actor.SessionID = sess.ID
	actor.PersonID = sess.PersonID
	actor.IdentityID = sess.IdentityID
	actor.CSRFToken = sess.CSRFToken
	err = h.Pool.QueryRow(ctx, `
		SELECT p.display_name, p.role::text, COALESCE(pi.email, '')
		FROM people p
		LEFT JOIN person_identities pi ON pi.id = $2
		WHERE p.id = $1 AND p.auth_active = true`,
		sess.PersonID, sess.IdentityID,
	).Scan(&actor.DisplayName, &actor.Role, &actor.Email)
	if err != nil {
		return SessionActor{}, fmt.Errorf("lookup actor profile: %w", err)
	}
	return actor, nil
}
