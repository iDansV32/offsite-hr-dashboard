package auth_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/oauth2"

	"offsite.com/hr-dashboard/internal/auth"
)

// ---- shared helpers ----

func openPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dbURL := os.Getenv("APP_DATABASE_URL")
	if dbURL == "" {
		t.Skip("APP_DATABASE_URL must be set for auth tests")
	}
	pool, err := pgxpool.New(context.Background(), dbURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// openMigPool returns a pool authenticated as the migration role.
// Used for direct people / identity inserts that bypass RLS — the
// app pool can't insert into people, so test fixtures need the
// privileged pool.
func openMigPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL must be set for auth tests")
	}
	pool, err := pgxpool.New(context.Background(), dbURL)
	if err != nil {
		t.Fatalf("connect migration: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// insertPersonWithEmail creates a person with an email so link-by-email
// and lookup-by-subject tests can find them. Uses a random UUID and a
// random local-part so tests don't collide on the people_email_unique
// partial index.
func insertPersonWithEmail(t *testing.T, mig *pgxpool.Pool, role, email string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := mig.QueryRow(context.Background(), `
		INSERT INTO people (role, display_name, identity_source, email)
		VALUES ($1, $2, 'magic_link', $3) RETURNING id`,
		role, "auth_test_"+role, email,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert person: %v", err)
	}
	return id
}

func uniqEmail(prefix string) string {
	return prefix + "+" + uuid.NewString() + "@authtest.example"
}

func newHandlers(t *testing.T, app *pgxpool.Pool) *auth.Handlers {
	t.Helper()
	cfg := &auth.Config{
		// OAuth credentials filled so HandleLogin/HandleCallback don't
		// short-circuit on the unconfigured-OAuth branch.
		GoogleClientID:     "test-client-id",
		GoogleClientSecret: "test-client-secret",
		GoogleRedirectURL:  "http://localhost/auth/callback",
		SessionCookieName:  "hr_session_test_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		OAuthStateCookie:   "hr_oauth_state_test_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		SessionIdleTTL:     200 * time.Millisecond,
		SessionAbsoluteTTL: 1 * time.Second,
		OAuthStateTTL:      5 * time.Minute,
	}
	return auth.NewHandlers(app, cfg, nil)
}

// ---- enforceIdentityPolicy is invoked via HandleCallback below ----

// ---- SessionStore ----

func TestSessionStore_CreateLookupRevoke(t *testing.T) {
	mig := openMigPool(t)
	app := openPool(t)

	personID := insertPersonWithEmail(t, mig, "lead", uniqEmail("session"))
	identityID := insertIdentity(t, app, "google", uuid.NewString(), personID, "session@example.com")

	store := &auth.SessionStore{Pool: app}
	ctx := context.Background()

	sess, raw, err := store.Create(ctx, personID, identityID, "test-agent",
		200*time.Millisecond, 1*time.Second)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if raw == "" {
		t.Fatal("expected raw token")
	}

	// Lookup happy path.
	got, err := store.Lookup(ctx, raw, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if got.ID != sess.ID || got.PersonID != personID {
		t.Errorf("lookup returned wrong session: %+v", got)
	}

	// Wrong token → ErrNoSession.
	if _, err := store.Lookup(ctx, "bogus", 200*time.Millisecond); !errors.Is(err, auth.ErrNoSession) {
		t.Errorf("wrong token: got %v, want ErrNoSession", err)
	}

	// Revoke → ErrSessionRevoked.
	if err := store.Revoke(ctx, sess.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := store.Lookup(ctx, raw, 200*time.Millisecond); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Errorf("revoked: got %v, want ErrSessionRevoked", err)
	}
}

func TestSessionStore_AbsoluteExpiry(t *testing.T) {
	mig := openMigPool(t)
	app := openPool(t)

	personID := insertPersonWithEmail(t, mig, "lead", uniqEmail("abs"))
	identityID := insertIdentity(t, app, "google", uuid.NewString(), personID, "abs@example.com")

	store := &auth.SessionStore{Pool: app}
	ctx := context.Background()

	// Tiny absolute TTL so the test exercises the expiry branch
	// without sleeping for human time.
	_, raw, err := store.Create(ctx, personID, identityID, "ua",
		100*time.Millisecond, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	time.Sleep(150 * time.Millisecond)
	if _, err := store.Lookup(ctx, raw, 100*time.Millisecond); !errors.Is(err, auth.ErrSessionExpired) {
		t.Errorf("after absolute TTL: got %v, want ErrSessionExpired", err)
	}
}

// ---- OAuthStateStore ----

func TestOAuthStateStore_IssueConsumeOnce(t *testing.T) {
	app := openPool(t)
	store := &auth.OAuthStateStore{Pool: app}
	ctx := context.Background()

	rawState, rawNonce, err := store.Issue(ctx, "/dest", 5*time.Minute)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}

	got, err := store.Consume(ctx, rawState, rawNonce)
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	if got != "/dest" {
		t.Errorf("return_to: got %q, want /dest", got)
	}

	// Second consume must fail (one-time-use).
	if _, err := store.Consume(ctx, rawState, rawNonce); !errors.Is(err, auth.ErrOAuthStateInvalid) {
		t.Errorf("double consume: got %v, want ErrOAuthStateInvalid", err)
	}
}

func TestOAuthStateStore_WrongNonce(t *testing.T) {
	app := openPool(t)
	store := &auth.OAuthStateStore{Pool: app}
	ctx := context.Background()

	rawState, _, err := store.Issue(ctx, "/", 5*time.Minute)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if _, err := store.Consume(ctx, rawState, "wrong-nonce"); !errors.Is(err, auth.ErrOAuthStateInvalid) {
		t.Errorf("wrong nonce: got %v, want ErrOAuthStateInvalid", err)
	}
}

func TestOAuthStateStore_Expired(t *testing.T) {
	app := openPool(t)
	store := &auth.OAuthStateStore{Pool: app}
	ctx := context.Background()

	rawState, rawNonce, err := store.Issue(ctx, "/", 10*time.Millisecond)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if _, err := store.Consume(ctx, rawState, rawNonce); !errors.Is(err, auth.ErrOAuthStateInvalid) {
		t.Errorf("expired: got %v, want ErrOAuthStateInvalid", err)
	}
}

// ---- PersonIdentityStore ----

func TestPersonIdentityStore_LookupBySubject(t *testing.T) {
	mig := openMigPool(t)
	app := openPool(t)
	store := &auth.PersonIdentityStore{Pool: app}
	ctx := context.Background()

	personID := insertPersonWithEmail(t, mig, "lead", uniqEmail("lookup"))
	subject := uuid.NewString()
	insertIdentity(t, app, "google", subject, personID, "lookup@example.com")

	got, err := store.LookupBySubject(ctx, "google", subject)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if got.PersonID != personID {
		t.Errorf("person_id: got %s, want %s", got.PersonID, personID)
	}

	if _, err := store.LookupBySubject(ctx, "google", "no-such-subject"); !errors.Is(err, auth.ErrIdentityNotLinked) {
		t.Errorf("missing: got %v, want ErrIdentityNotLinked", err)
	}
}

func TestPersonIdentityStore_LinkByEmail_Succeeds(t *testing.T) {
	mig := openMigPool(t)
	app := openPool(t)
	store := &auth.PersonIdentityStore{Pool: app}
	ctx := context.Background()

	email := uniqEmail("link")
	personID := insertPersonWithEmail(t, mig, "lead", email)

	got, err := store.LinkByEmail(ctx, "google", email)
	if err != nil {
		t.Fatalf("link by email: %v", err)
	}
	if got != personID {
		t.Errorf("person_id: got %s, want %s", got, personID)
	}
}

func TestPersonIdentityStore_LinkByEmail_BlockedByExistingGoogleIdentity(t *testing.T) {
	mig := openMigPool(t)
	app := openPool(t)
	store := &auth.PersonIdentityStore{Pool: app}
	ctx := context.Background()

	email := uniqEmail("blocked")
	personID := insertPersonWithEmail(t, mig, "lead", email)
	// Attach an existing Google identity (with a different sub).
	insertIdentity(t, app, "google", uuid.NewString(), personID, email)

	if _, err := store.LinkByEmail(ctx, "google", email); !errors.Is(err, auth.ErrIdentityNotLinked) {
		t.Errorf("blocked: got %v, want ErrIdentityNotLinked", err)
	}
}

func TestPersonIdentityStore_LinkByEmail_NotFound(t *testing.T) {
	app := openPool(t)
	store := &auth.PersonIdentityStore{Pool: app}
	ctx := context.Background()

	if _, err := store.LinkByEmail(ctx, "google", uniqEmail("nobody")); !errors.Is(err, auth.ErrIdentityNotLinked) {
		t.Errorf("not found: got %v, want ErrIdentityNotLinked", err)
	}
}

// ---- RequireSession middleware ----

func TestRequireSession_NoCookieRejects(t *testing.T) {
	app := openPool(t)
	h := newHandlers(t, app)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/ping", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	srv := httptest.NewServer(h.RequireSession(false)(mux))
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/api/ping")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status: %d, want 401", resp.StatusCode)
	}
	var body struct {
		Code   string `json:"code"`
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if body.Code != "unauthenticated" {
		t.Errorf("code: got %q, want unauthenticated", body.Code)
	}
	if body.Reason != "no_session" {
		t.Errorf("reason: got %q, want no_session", body.Reason)
	}
}

func TestRequireSession_ValidSessionPasses(t *testing.T) {
	mig := openMigPool(t)
	app := openPool(t)
	h := newHandlers(t, app)

	personID := insertPersonWithEmail(t, mig, "lead", uniqEmail("require"))
	identityID := insertIdentity(t, app, "google", uuid.NewString(), personID, "require@example.com")

	_, raw, err := h.Sessions.Create(context.Background(), personID, identityID, "ua",
		1*time.Minute, 1*time.Minute)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/ping", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := auth.ActorFromContext(r.Context())
		if !ok || actor.PersonID != personID {
			http.Error(w, "wrong actor", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	srv := httptest.NewServer(h.RequireSession(false)(mux))
	t.Cleanup(srv.Close)

	req, _ := http.NewRequest("GET", srv.URL+"/api/ping", nil)
	req.AddCookie(&http.Cookie{Name: h.Cfg.SessionCookieName, Value: raw})
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Errorf("status: %d body=%s", resp.StatusCode, b)
	}
}

func TestRequireSession_DevAuthHeaderWinsLocal(t *testing.T) {
	mig := openMigPool(t)
	app := openPool(t)
	h := newHandlers(t, app)

	devActor := insertPersonWithEmail(t, mig, "lead", uniqEmail("devauth"))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/ping", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := auth.ActorFromContext(r.Context())
		if !ok || actor.PersonID != devActor {
			http.Error(w, "wrong actor", http.StatusInternalServerError)
			return
		}
		if actor.SessionID != uuid.Nil {
			http.Error(w, "dev path should leave SessionID zero", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})

	// devAuthEnabled=true → header is honoured.
	srv := httptest.NewServer(h.RequireSession(true)(mux))
	t.Cleanup(srv.Close)

	req, _ := http.NewRequest("GET", srv.URL+"/api/ping", nil)
	req.Header.Set("X-Dev-Actor-Id", devActor.String())
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Errorf("status: %d body=%s", resp.StatusCode, b)
	}
}

func TestRequireSession_DevAuthHeaderIgnoredWhenDisabled(t *testing.T) {
	mig := openMigPool(t)
	app := openPool(t)
	h := newHandlers(t, app)

	devActor := insertPersonWithEmail(t, mig, "lead", uniqEmail("devoff"))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/ping", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	srv := httptest.NewServer(h.RequireSession(false)(mux))
	t.Cleanup(srv.Close)

	req, _ := http.NewRequest("GET", srv.URL+"/api/ping", nil)
	req.Header.Set("X-Dev-Actor-Id", devActor.String())
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401 with dev-auth disabled, got %d", resp.StatusCode)
	}
}

// ---- HandleInfo ----

func TestHandleInfo_ReflectsConfiguration(t *testing.T) {
	app := openPool(t)
	h := newHandlers(t, app)
	h.DevAuthEnabled = true

	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/auth/info")
	if err != nil {
		t.Fatalf("get info: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: %d, want 200", resp.StatusCode)
	}
	var info struct {
		GoogleEnabled  bool `json:"googleEnabled"`
		DevAuthEnabled bool `json:"devAuthEnabled"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// newHandlers always populates Google OAuth fields, so
	// googleEnabled should be true here. devAuthEnabled is what we
	// set above.
	if !info.GoogleEnabled {
		t.Error("googleEnabled: got false, want true")
	}
	if !info.DevAuthEnabled {
		t.Error("devAuthEnabled: got false, want true")
	}
}

// ---- HandleLogin ----

func TestHandleLogin_RedirectsAndSetsStateCookie(t *testing.T) {
	app := openPool(t)
	h := newHandlers(t, app)

	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// Don't follow redirects — we want to inspect the 302 directly.
	client := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Get(srv.URL + "/auth/login?return_to=/dest")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Errorf("status: %d, want 302", resp.StatusCode)
	}
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if !strings.HasPrefix(loc.String(), "https://accounts.google.com/") {
		t.Errorf("redirect target: %q, want accounts.google.com", loc.String())
	}
	q := loc.Query()
	if q.Get("state") == "" || q.Get("nonce") == "" {
		t.Errorf("missing state/nonce in redirect URL: %v", loc)
	}

	// State cookie must be set with the same value as the URL state.
	var stateCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == h.Cfg.OAuthStateCookie {
			stateCookie = c
		}
	}
	if stateCookie == nil {
		t.Fatal("oauth state cookie not set")
	}
	if stateCookie.Value != q.Get("state") {
		t.Errorf("cookie state != url state")
	}
}

// ---- HandleCallback (with FakeVerifier + injected ExchangeFunc) ----

func TestHandleCallback_LinkByEmailThenCreatesSession(t *testing.T) {
	mig := openMigPool(t)
	app := openPool(t)
	h := newHandlers(t, app)

	// Seed a person with an email but no Google identity.
	email := uniqEmail("callback")
	personID := insertPersonWithEmail(t, mig, "lead", email)

	// Drive the callback. Inject a fake verifier so we can supply
	// chosen claims, and a fake ExchangeFunc so we don't talk to
	// Google's token endpoint.
	subject := uuid.NewString()
	h.Verifier = &auth.FakeVerifier{Claims: &auth.TokenClaims{
		Subject:       subject,
		Email:         email,
		EmailVerified: true,
	}}
	h.ExchangeFunc = func(ctx context.Context, code string) (string, error) {
		return "fake-id-token", nil
	}

	// First, prime the oauth_states table via the real /auth/login
	// path, then capture the state cookie + URL state.
	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	client := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	loginResp, err := client.Get(srv.URL + "/auth/login")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer loginResp.Body.Close()
	authURL, _ := url.Parse(loginResp.Header.Get("Location"))
	state := authURL.Query().Get("state")
	nonce := authURL.Query().Get("nonce")
	// The FakeVerifier's claims need to advertise this nonce —
	// OAuthStates.Consume checks the stored nonce_hash against the
	// nonce the verifier returns from the id_token.
	if fv, ok := h.Verifier.(*auth.FakeVerifier); ok && fv.Claims != nil {
		fv.Claims.Nonce = nonce
	}
	var stateCookie *http.Cookie
	for _, c := range loginResp.Cookies() {
		if c.Name == h.Cfg.OAuthStateCookie {
			stateCookie = c
		}
	}
	if stateCookie == nil {
		t.Fatal("login didn't set state cookie")
	}

	// Hit /auth/callback with that state + a fake code.
	cbURL := srv.URL + "/auth/callback?state=" + state + "&code=fakecode"
	req, _ := http.NewRequest("GET", cbURL, nil)
	req.AddCookie(stateCookie)
	cbResp, err := client.Do(req)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	defer cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusFound {
		b, _ := io.ReadAll(cbResp.Body)
		t.Fatalf("callback status: %d body=%s", cbResp.StatusCode, b)
	}

	// Session cookie must be set.
	var sessCookie *http.Cookie
	for _, c := range cbResp.Cookies() {
		if c.Name == h.Cfg.SessionCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil || sessCookie.Value == "" {
		t.Fatal("callback didn't set session cookie")
	}

	// A person_identities row must now exist for (google, subject) ->
	// the seeded person.
	got, err := h.Identities.LookupBySubject(context.Background(), "google", subject)
	if err != nil {
		t.Fatalf("lookup after callback: %v", err)
	}
	if got.PersonID != personID {
		t.Errorf("linked wrong person: got %s, want %s", got.PersonID, personID)
	}

	// And the session cookie should resolve to that person.
	actor, err := h.LookupSessionActor(context.Background(), sessCookie.Value)
	if err != nil {
		t.Fatalf("LookupSessionActor: %v", err)
	}
	if actor.PersonID != personID {
		t.Errorf("session actor: got %s, want %s", actor.PersonID, personID)
	}
}

func TestHandleCallback_DeniesUnverifiedEmail(t *testing.T) {
	mig := openMigPool(t)
	app := openPool(t)
	h := newHandlers(t, app)

	email := uniqEmail("unverified")
	insertPersonWithEmail(t, mig, "lead", email)

	h.Verifier = &auth.FakeVerifier{Claims: &auth.TokenClaims{
		Subject:       uuid.NewString(),
		Email:         email,
		EmailVerified: false, // the trigger
	}}
	h.ExchangeFunc = func(ctx context.Context, code string) (string, error) {
		return "fake", nil
	}

	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp := driveCallback(t, srv, h)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		b, _ := io.ReadAll(resp.Body)
		t.Errorf("status: %d body=%s, want 401 for unverified email", resp.StatusCode, b)
	}
}

func TestHandleCallback_NoLinkedPerson(t *testing.T) {
	app := openPool(t)
	h := newHandlers(t, app)

	// No matching people row → callback must deny.
	h.Verifier = &auth.FakeVerifier{Claims: &auth.TokenClaims{
		Subject:       uuid.NewString(),
		Email:         uniqEmail("orphan"),
		EmailVerified: true,
	}}
	h.ExchangeFunc = func(ctx context.Context, code string) (string, error) {
		return "fake", nil
	}

	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp := driveCallback(t, srv, h)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		b, _ := io.ReadAll(resp.Body)
		t.Errorf("status: %d body=%s, want 401 for unlinked identity", resp.StatusCode, b)
	}
}

func TestHandleCallback_StateMismatchRejects(t *testing.T) {
	app := openPool(t)
	h := newHandlers(t, app)

	h.Verifier = &auth.FakeVerifier{Claims: &auth.TokenClaims{Subject: "s", Email: "e@x", EmailVerified: true}}
	h.ExchangeFunc = func(ctx context.Context, code string) (string, error) {
		return "fake", nil
	}

	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	client := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	// Hit /auth/callback with a state cookie and URL state that don't match.
	req, _ := http.NewRequest("GET", srv.URL+"/auth/callback?state=urlstate&code=c", nil)
	req.AddCookie(&http.Cookie{Name: h.Cfg.OAuthStateCookie, Value: "cookiestate"})
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("state mismatch: status %d, want 401", resp.StatusCode)
	}
}

// ---- HandleLogout ----

func TestHandleLogout_RevokesSessionAndClearsCookie(t *testing.T) {
	mig := openMigPool(t)
	app := openPool(t)
	h := newHandlers(t, app)

	personID := insertPersonWithEmail(t, mig, "lead", uniqEmail("logout"))
	identityID := insertIdentity(t, app, "google", uuid.NewString(), personID, "logout@example.com")

	_, raw, err := h.Sessions.Create(context.Background(), personID, identityID, "ua",
		1*time.Minute, 1*time.Minute)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	req, _ := http.NewRequest("POST", srv.URL+"/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: h.Cfg.SessionCookieName, Value: raw})
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("logout: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("logout status: %d, want 204", resp.StatusCode)
	}

	// Session should now resolve to revoked.
	if _, err := h.Sessions.Lookup(context.Background(), raw, time.Minute); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Errorf("after logout: got %v, want ErrSessionRevoked", err)
	}

	// Cookie cleared.
	var cleared *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == h.Cfg.SessionCookieName {
			cleared = c
		}
	}
	if cleared == nil || cleared.MaxAge >= 0 {
		t.Errorf("logout didn't clear session cookie: %+v", cleared)
	}
}

// ---- helpers ----

// driveCallback completes the login→callback round-trip using a real
// state from /auth/login (so the state check passes), then returns the
// raw callback response for the test to inspect status/body.
func driveCallback(t *testing.T, srv *httptest.Server, h *auth.Handlers) *http.Response {
	t.Helper()
	client := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	loginResp, err := client.Get(srv.URL + "/auth/login")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer loginResp.Body.Close()
	authURL, _ := url.Parse(loginResp.Header.Get("Location"))
	state := authURL.Query().Get("state")
	nonce := authURL.Query().Get("nonce")
	if fv, ok := h.Verifier.(*auth.FakeVerifier); ok && fv.Claims != nil {
		fv.Claims.Nonce = nonce
	}
	var stateCookie *http.Cookie
	for _, c := range loginResp.Cookies() {
		if c.Name == h.Cfg.OAuthStateCookie {
			stateCookie = c
		}
	}
	req, _ := http.NewRequest("GET", srv.URL+"/auth/callback?state="+state+"&code=fake", nil)
	if stateCookie != nil {
		req.AddCookie(stateCookie)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	return resp
}

// insertIdentity creates a person_identities row via the app pool.
// person_identities has RLS with FORCE and only an app-role INSERT
// policy — the migration role can SELECT but not write, mirroring
// production. Tests use the app pool here.
func insertIdentity(t *testing.T, app *pgxpool.Pool, provider, subject string, personID uuid.UUID, email string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := app.QueryRow(context.Background(), `
		INSERT INTO person_identities
			(provider, provider_subject, person_id, email, email_verified)
		VALUES ($1, $2, $3, $4, true) RETURNING id`,
		provider, subject, personID, email,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert identity: %v", err)
	}
	return id
}

// Compile-time guard so go vet flags an unused-import surprise rather
// than a silent build failure if oauth2 ever stops being referenced.
var _ = oauth2.AccessTypeOnline
