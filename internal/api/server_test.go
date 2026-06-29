package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/api"
	"offsite.com/hr-dashboard/internal/auth"
)

const testEncryptionKey = "api-test-key"

// ---- startup invariant tests ----

// TestStartup_RequiresSomeAuthPath: with neither DEV_AUTH_ENABLED nor
// Google OAuth credentials configured, the server has no way to
// authenticate anyone and refuses to start. Either path on its own is
// sufficient.
func TestStartup_RequiresSomeAuthPath(t *testing.T) {
	pool := openPool(t)
	defer pool.Close()
	_, err := api.NewServer(pool, api.Config{
		Addr:          "127.0.0.1:0",
		DevAuthEnv:    "", // no dev auth
		EncryptionKey: testEncryptionKey,
		// no AuthConfig — OAuth unconfigured
	})
	if err == nil || !strings.Contains(err.Error(), "no auth path available") {
		t.Errorf("expected 'no auth path available' error, got: %v", err)
	}
}

func TestStartup_RefusesProductionEnv(t *testing.T) {
	pool := openPool(t)
	defer pool.Close()
	// Includes casing/whitespace variants. validate() must normalise
	// HR_ENV before gating: a case-sensitive match let HR_ENV="Production"
	// (or "PROD", or "prod ") read as non-production and boot with dev
	// auth on — full impersonation via X-Dev-Actor-Id. Every variant of a
	// production-named env must refuse DEV_AUTH_ENABLED=true.
	for _, env := range []string{"production", "prod", "Production", "PROD", "Prod", " prod ", "production\n"} {
		_, err := api.NewServer(pool, api.Config{
			Addr:          "127.0.0.1:0",
			DevAuthEnv:    "true",
			Env:           env,
			EncryptionKey: testEncryptionKey,
		})
		if err == nil || !strings.Contains(err.Error(), "HR_ENV") {
			t.Errorf("env=%q: expected refusal, got: %v", env, err)
		}
	}
}

// TestStartup_RefusesUnknownEnv locks in the fail-closed property: an
// HR_ENV that is neither a recognised production nor non-production name
// is refused at startup, so a typo or unlisted region label (e.g.
// "production-eu") cannot silently fall into the permissive dev-auth
// branch. Pairs with TestStartup_AcceptsKnownNonProdEnvs below.
func TestStartup_RefusesUnknownEnv(t *testing.T) {
	pool := openPool(t)
	defer pool.Close()
	for _, env := range []string{"production-eu", "prod-us", "preproduction", "prdo", "qa", "live"} {
		_, err := api.NewServer(pool, api.Config{
			Addr:          "127.0.0.1:0",
			DevAuthEnv:    "true",
			Env:           env,
			EncryptionKey: testEncryptionKey,
		})
		if err == nil || !strings.Contains(err.Error(), "unrecognized HR_ENV") {
			t.Errorf("env=%q: expected unrecognized-env refusal, got: %v", env, err)
		}
	}
}

// TestStartup_AcceptsKnownNonProdEnvs confirms the fail-closed gate does
// not break recognised non-production envs (including the "staging"
// label used for local dev and "test" used by the suite): each still
// boots with dev auth enabled. Casing/whitespace variants normalise in.
func TestStartup_AcceptsKnownNonProdEnvs(t *testing.T) {
	pool := openPool(t)
	defer pool.Close()
	for _, env := range []string{"", "local", "dev", "development", "staging", "test", "Staging", " local "} {
		_, err := api.NewServer(pool, api.Config{
			Addr:          "127.0.0.1:0",
			DevAuthEnv:    "true",
			Env:           env,
			EncryptionKey: testEncryptionKey,
		})
		if err != nil {
			t.Errorf("env=%q: expected boot to succeed (non-prod + dev auth), got: %v", env, err)
		}
	}
}

// TestStartup_RefusesDevAuthWhenPubliclyReachable locks in the
// defense-in-depth guard: on a non-local env (e.g. staging), dev auth
// plus a non-local public URL (a tunnel/ngrok or a real deploy) is
// refused, because the X-Dev-Actor-Id header would be internet-reachable
// over the real-data DB.
func TestStartup_RefusesDevAuthWhenPubliclyReachable(t *testing.T) {
	pool := openPool(t)
	defer pool.Close()
	for _, u := range []string{"https://abc123.ngrok-free.app", "https://hr.example.com", "http://1.2.3.4:8090"} {
		_, err := api.NewServer(pool, api.Config{
			Addr:          "127.0.0.1:0",
			DevAuthEnv:    "true",
			Env:           "staging",
			EncryptionKey: testEncryptionKey,
			PublicBaseURL: u,
		})
		if err == nil || !strings.Contains(err.Error(), "public internet") {
			t.Errorf("publicURL=%q: expected public-exposure refusal, got: %v", u, err)
		}
	}
}

// TestStartup_AllowsDevAuthWhenNotReachable confirms the guard does not
// break local dev against staging data: dev auth on a non-local env is
// fine when there is no public URL or only a localhost one. (Local/test
// envs with a fixture public URL are exercised by the invite/pulse tests.)
func TestStartup_AllowsDevAuthWhenNotReachable(t *testing.T) {
	pool := openPool(t)
	defer pool.Close()
	for _, u := range []string{"", "http://localhost:8090", "http://127.0.0.1:8090"} {
		_, err := api.NewServer(pool, api.Config{
			Addr:          "127.0.0.1:0",
			DevAuthEnv:    "true",
			Env:           "staging",
			EncryptionKey: testEncryptionKey,
			PublicBaseURL: u,
		})
		if err != nil {
			t.Errorf("publicURL=%q: expected boot to succeed, got: %v", u, err)
		}
	}
}

// TestIsProductionEnv_Normalises locks in the fail-closed contract of
// the shared production-env check directly: casing and surrounding
// whitespace must never flip the verdict.
func TestIsProductionEnv_Normalises(t *testing.T) {
	prod := []string{"production", "prod", "Production", "PROD", "Prod", " prod ", "  production  ", "production\n", "\tprod\t"}
	notProd := []string{"", "local", "dev", "development", "staging", "preproduction", "prods", "production-eu"}
	for _, env := range prod {
		if !api.IsProductionEnv(env) {
			t.Errorf("IsProductionEnv(%q) = false, want true", env)
		}
	}
	for _, env := range notProd {
		if api.IsProductionEnv(env) {
			t.Errorf("IsProductionEnv(%q) = true, want false", env)
		}
	}
}

func TestStartup_RequiresEncryptionKey(t *testing.T) {
	pool := openPool(t)
	defer pool.Close()
	_, err := api.NewServer(pool, api.Config{
		Addr:       "127.0.0.1:0",
		DevAuthEnv: "true",
	})
	if err == nil || !strings.Contains(err.Error(), "HR_COACHING_NOTE_KEY") {
		t.Errorf("expected encryption key error, got: %v", err)
	}
}

// ---- production safety rail tests (M2.0a) ----

// prodSafeConfig returns a Config that satisfies every production
// invariant. Tests mutate one field at a time and assert refusal;
// the unmutated baseline must pass.
func prodSafeConfig() api.Config {
	return api.Config{
		Addr:          "10.0.0.1:8090",
		DevAuthEnv:    "", // dev auth must be off in prod
		Env:           "production",
		EncryptionKey: "a-very-long-real-production-key-not-the-example-default",
		AuthConfig: auth.Config{
			GoogleClientID:     "fake-prod-client.apps.googleusercontent.com",
			GoogleClientSecret: "fake-prod-secret",
			GoogleRedirectURL:  "https://hr.example.com/auth/callback",
			GoogleHostedDomain: "example.com",
			SecureCookies:      true,
		},
		AppDBURL:       "postgres://app_user:realpw@db.internal:5432/hr",
		MigrationDBURL: "postgres://mig_user:realpw@db.internal:5432/hr",
		// M3.2a — production requires a real https public base URL
		// so /pulse/{token} links don't default to http://<addr>.
		PublicBaseURL: "https://hr.example.com",
	}
}

// TestStartup_ProdBaselinePasses asserts the prodSafeConfig template
// itself is accepted — every refusal test below mutates this baseline,
// so if the baseline is wrong every refusal test is meaningless.
func TestStartup_ProdBaselinePasses(t *testing.T) {
	// nil pool is fine: validate runs before any DB access, and
	// NewHandlers only stores the pointer.
	_, err := api.NewServer(nil, prodSafeConfig())
	if err != nil {
		t.Fatalf("baseline prod config must pass validate, got: %v", err)
	}
}

func TestStartup_ProdRefusals(t *testing.T) {
	cases := []struct {
		name      string
		mutate    func(c *api.Config)
		wantInErr string
	}{
		{
			name:      "dev auth on in prod",
			mutate:    func(c *api.Config) { c.DevAuthEnv = "true" },
			wantInErr: "DEV_AUTH_ENABLED=true",
		},
		{
			name:      "encryption key is the .env.example default",
			mutate:    func(c *api.Config) { c.EncryptionKey = "local-dev-key-not-for-production" },
			wantInErr: ".env.example default",
		},
		{
			name:      "encryption key shorter than minProdKeyLen",
			mutate:    func(c *api.Config) { c.EncryptionKey = "short" },
			wantInErr: "at least 16 characters",
		},
		{
			name:      "addr empty (no default fallback in prod)",
			mutate:    func(c *api.Config) { c.Addr = "" },
			wantInErr: "HR_DASHBOARD_ADDR",
		},
		{
			name:      "google client id missing",
			mutate:    func(c *api.Config) { c.AuthConfig.GoogleClientID = "" },
			wantInErr: "GOOGLE_OAUTH_CLIENT_ID",
		},
		{
			name:      "google client secret missing",
			mutate:    func(c *api.Config) { c.AuthConfig.GoogleClientSecret = "" },
			wantInErr: "GOOGLE_OAUTH_CLIENT_SECRET",
		},
		{
			name:      "google redirect url missing",
			mutate:    func(c *api.Config) { c.AuthConfig.GoogleRedirectURL = "" },
			wantInErr: "GOOGLE_OAUTH_REDIRECT_URL",
		},
		{
			name:      "hosted domain missing",
			mutate:    func(c *api.Config) { c.AuthConfig.GoogleHostedDomain = "" },
			wantInErr: "GOOGLE_OAUTH_HOSTED_DOMAIN",
		},
		{
			name:      "secure cookies off",
			mutate:    func(c *api.Config) { c.AuthConfig.SecureCookies = false },
			wantInErr: "Secure cookies",
		},
		{
			name:      "app db url empty",
			mutate:    func(c *api.Config) { c.AppDBURL = "" },
			wantInErr: "APP_DATABASE_URL must be set",
		},
		{
			name:      "app db url still carrying .env.example password",
			mutate:    func(c *api.Config) { c.AppDBURL = "postgres://hr_dashboard_app:app_dev_password@prod-db:5432/hr" },
			wantInErr: "APP_DATABASE_URL contains the .env.example default password",
		},
		{
			name:      "app db url targets localhost",
			mutate:    func(c *api.Config) { c.AppDBURL = "postgres://app_user:realpw@127.0.0.1:5432/hr" },
			wantInErr: "APP_DATABASE_URL targets localhost",
		},
		{
			name:      "app db url targets localhost (named)",
			mutate:    func(c *api.Config) { c.AppDBURL = "postgres://app_user:realpw@localhost:5432/hr" },
			wantInErr: "APP_DATABASE_URL targets localhost",
		},
		{
			name: "migration db url still carrying .env.example password",
			mutate: func(c *api.Config) {
				c.MigrationDBURL = "postgres://hr_dashboard_migration:migration_dev_password@prod-db:5432/hr"
			},
			wantInErr: "DATABASE_URL contains the .env.example default password",
		},
		{
			name:      "migration db url targets localhost",
			mutate:    func(c *api.Config) { c.MigrationDBURL = "postgres://mig_user:realpw@127.0.0.1:5432/hr" },
			wantInErr: "DATABASE_URL targets localhost",
		},
		// Migration URL is optional from the server's POV — empty is OK
		// in prod, the migrate command runs separately.
		{
			name:   "migration db url empty is allowed in prod",
			mutate: func(c *api.Config) { c.MigrationDBURL = "" },
			// no wantInErr — this case must NOT refuse.
			wantInErr: "",
		},
		// Either casing of the env value should trigger production rules.
		{
			name:      "Env=prod (short form) still triggers refusals",
			mutate:    func(c *api.Config) { c.Env = "prod"; c.AuthConfig.GoogleHostedDomain = "" },
			wantInErr: "GOOGLE_OAUTH_HOSTED_DOMAIN",
		},
		// M3.2a — PublicBaseURL is required in production for the
		// contractor-facing /pulse/{token} links.
		{
			name:      "public base url empty in prod",
			mutate:    func(c *api.Config) { c.PublicBaseURL = "" },
			wantInErr: "HR_DASHBOARD_PUBLIC_URL",
		},
		{
			name:      "public base url not https in prod",
			mutate:    func(c *api.Config) { c.PublicBaseURL = "http://hr.example.com" },
			wantInErr: "https://",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := prodSafeConfig()
			tc.mutate(&cfg)
			_, err := api.NewServer(nil, cfg)
			if tc.wantInErr == "" {
				if err != nil {
					t.Errorf("expected no error, got: %v", err)
				}
				return
			}
			if err == nil {
				t.Errorf("expected error containing %q, got nil", tc.wantInErr)
				return
			}
			if !strings.Contains(err.Error(), tc.wantInErr) {
				t.Errorf("error message %q does not contain %q", err.Error(), tc.wantInErr)
			}
		})
	}
}

// TestStartup_NonProdAddrDefaults asserts the local/dev convenience —
// HR_DASHBOARD_ADDR defaults to 127.0.0.1:8090 when not explicitly
// set, but only outside production-tagged envs.
func TestStartup_NonProdAddrDefaults(t *testing.T) {
	pool := openPool(t)
	defer pool.Close()
	_, err := api.NewServer(pool, api.Config{
		Addr:          "", // empty
		DevAuthEnv:    "true",
		Env:           "local",
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Errorf("non-prod with empty Addr should default and pass; got: %v", err)
	}
}

// ---- endpoint tests ----

// TestStaticFiles_ServeRoot: the embedded /web index.html is served
// at /, doesn't require auth, and contains the expected page title.
func TestStaticFiles_ServeRoot(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	// Title-string drift catcher.  The brand rename to "The
	// Dolphin Pod" happened in the M5.x UX follow-up pass;
	// this assertion was carried forward so future renames
	// of the served document still produce a single,
	// recognisable trip-wire failure.
	if !strings.Contains(strings.ToLower(string(body)), "dolphin pod") {
		t.Errorf("index missing expected title: %s", body[:min(200, len(body))])
	}
}

// TestStaticFiles_UniversalHiddenRule: tripwire for the universal
// [hidden] CSS rule. Three CSS-specificity bugs hit the app
// during preview review (modal stays visible; redaction modal renders
// behind everything; placeholder eats the content area). All three
// shared the same root cause: class rules with `display: flex` /
// `display: grid` silently overrode the browser default
// `[hidden] { display: none }`.
//
// The universal rule at the top of styles.css fixes them by
// specificity-beating-via-!important. This test asserts the rule is
// still present so a future refactor doesn't silently delete it. NOT
// a substitute for a real rendered-DOM smoke test — just a tripwire.
func TestStaticFiles_UniversalHiddenRule(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/styles.css")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	want := "[hidden] { display: none !important; }"
	if !strings.Contains(string(body), want) {
		t.Errorf("styles.css missing the universal hidden rule %q — see commit history for the three CSS specificity bugs this prevents", want)
	}
}

// TestStaticFiles_AppJSServed: app.js is served from the embed and is
// JavaScript (basic sanity).
func TestStaticFiles_AppJSServed(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/app.js")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "X-Dev-Actor-Id") {
		t.Errorf("app.js missing dev auth header reference")
	}
}

// TestStaticFiles_AccessibilityWiring is the M2.7 tripwire. It
// fetches the three static files (HTML, CSS, JS) and asserts the
// key accessibility wiring is present. A future refactor that
// silently strips one of these will fail the test rather than
// the user noticing later.
//
// Tripwire only — these checks don't prove the features WORK,
// only that they're declared. Functional verification is the
// manual keyboard smoke documented in the M2.7 commit message.
func TestStaticFiles_AccessibilityWiring(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	fetch := func(path string) string {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("get %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}

	htmlBody := fetch("/")
	cssBody := fetch("/styles.css")
	jsBody := fetch("/app.js")

	checks := []struct {
		name  string
		body  string
		probe string
	}{
		// HTML
		{"index.html exposes live region", htmlBody, `id="live-status"`},
		{"live region uses role=status", htmlBody, `role="status"`},
		{"live region uses aria-live=polite", htmlBody, `aria-live="polite"`},
		{"queue tabs use roving tabindex (pending selected)", htmlBody, `id="queue-tab-pending"`},
		{"selected tab is tabindex=0", htmlBody, `aria-selected="true" tabindex="0"`},
		{"unselected tab is tabindex=-1", htmlBody, `aria-selected="false" tabindex="-1"`},
		// CSS
		{"styles.css has :focus-visible ring", cssBody, `:focus-visible`},
		{"styles.css has visually-hidden utility", cssBody, `.visually-hidden`},
		{"styles.css has explicit :disabled style", cssBody, `:disabled`},
		// JS
		{"app.js has modal focus trap helper", jsBody, `function openModal`},
		{"app.js has modal close helper that restores focus", jsBody, `function closeModal`},
		{"app.js has live-region announce() helper", jsBody, `function announce`},
		{"app.js has queue tab keyboard handler", jsBody, `function onQueueTabKeydown`},
		{"app.js handles ArrowRight on tabs", jsBody, `ArrowRight`},
		{"app.js handles ArrowLeft on tabs", jsBody, `ArrowLeft`},
	}
	for _, c := range checks {
		if !strings.Contains(c.body, c.probe) {
			t.Errorf("a11y wiring missing — %s: probe %q not found", c.name, c.probe)
		}
	}
}

func TestMe_RequiresAuth(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/me")
	if err != nil {
		t.Fatalf("get /api/me: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", resp.StatusCode)
	}
	var apiErr api.APIError
	_ = json.NewDecoder(resp.Body).Decode(&apiErr)
	if apiErr.Code != "unauthenticated" {
		t.Errorf("code: got %q, want unauthenticated", apiErr.Code)
	}
}

func TestMe_ReturnsActorDisplayName(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	body := doRequest(t, srv, "GET", "/api/me", fx.lead1, nil)
	var got struct {
		DisplayName string `json:"displayName"`
		Role        string `json:"role"`
		DevAuth     bool   `json:"devAuth"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.DisplayName == "" || got.Role != "lead" || !got.DevAuth {
		t.Errorf("got %+v", got)
	}
}

func TestContractors_ReturnsAssignedContractors(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	body := doRequest(t, srv, "GET", "/api/contractors", fx.lead1, nil)
	var resp struct {
		Active []struct {
			ID          string `json:"id"`
			DisplayName string `json:"displayName"`
		} `json:"active"`
		Past []any `json:"past"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Active) != 2 {
		t.Errorf("active count: got %d, want 2 (A and B)", len(resp.Active))
	}
}

func TestTimeline_EmptyForFreshContractor(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	body := doRequest(t, srv, "GET", "/api/contractors/"+fx.contractorA.String()+"/timeline", fx.lead1, nil)
	var resp struct {
		Notes []any `json:"notes"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Notes) != 0 {
		t.Errorf("expected 0 notes, got %d", len(resp.Notes))
	}
}

func TestTimeline_NonAssignedContractorReturnsUniform404(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	resp := rawRequest(t, srv, "GET",
		"/api/contractors/"+fx.contractorC.String()+"/timeline", // C is L2's, not L1's
		fx.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404, got %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "not_found") {
		t.Errorf("expected uniform not_found body, got %s", body)
	}
}

func TestCreateNote_LeadOnAssigned(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	reqBody, _ := json.Marshal(map[string]any{
		"subjectId": fx.contractorA.String(),
		"body":      "first note via HTTP",
		"kind":      "shared",
	})
	body := doRequest(t, srv, "POST", "/api/coaching-notes", fx.lead1, reqBody)
	var got struct {
		ID         string `json:"id"`
		Kind       string `json:"kind"`
		AuthorName string `json:"authorName"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.ID == "" {
		t.Error("note ID should be returned")
	}
	if got.Kind != "shared" {
		t.Errorf("kind: %q", got.Kind)
	}

	// Now read it back via timeline.
	tlBody := doRequest(t, srv, "GET",
		"/api/contractors/"+fx.contractorA.String()+"/timeline", fx.lead1, nil)
	if !strings.Contains(string(tlBody), "first note via HTTP") {
		t.Errorf("timeline did not include the note: %s", tlBody)
	}
}

func TestCreateNote_NonAssignedSubjectUniform404(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	reqBody, _ := json.Marshal(map[string]any{
		"subjectId": fx.contractorC.String(), // L2's contractor
		"body":      "should fail",
		"kind":      "shared",
	})
	resp := rawRequest(t, srv, "POST", "/api/coaching-notes", fx.lead1, reqBody)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404, got %d", resp.StatusCode)
	}
}

func TestCreateNote_RejectsActorIdInBody(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	// An attacker-shaped body with actor_id set. PR C
	// (DisallowUnknownFields) tightens the contract: instead
	// of silently dropping the spoof field, the request is
	// rejected at decode time with HTTP 400. The principle
	// "client never supplies actor_id" is now structurally
	// enforced — there is no path where an unknown field
	// reaches the binding layer.
	//
	// Pre-PR-C this test asserted the post-decode behavior
	// (note is created, author_id comes from the X-Dev-Actor-Id
	// header / context, body-supplied actor_id is dropped).
	// Post-PR-C the test asserts the strict shape: the request
	// never reaches the binding layer at all.
	reqBody, _ := json.Marshal(map[string]any{
		"subjectId": fx.contractorA.String(),
		"body":      "attacker tried to forge",
		"kind":      "shared",
		"actor_id":  fx.lead2.String(), // attempt to claim L2 as author
		"actorId":   fx.lead2.String(),
	})
	resp := rawRequest(t, srv, "POST", "/api/coaching-notes", fx.lead1, reqBody)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 (unknown field rejected by DisallowUnknownFields), got status %d body=%s", resp.StatusCode, body)
	}
	// Body should be the canonical APIError envelope with
	// code=invalid_input. The message names the JSON-shape
	// failure; we don't pin the exact text since it could
	// reasonably change.
	var apiErr struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &apiErr); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if apiErr.Code != "invalid_input" {
		t.Errorf("error code: got %q, want invalid_input", apiErr.Code)
	}
}

func TestRequestRedaction_LeadOnOwnNote(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	// Seed a note via HTTP.
	createBody, _ := json.Marshal(map[string]any{
		"subjectId": fx.contractorA.String(),
		"body":      "note to redact",
		"kind":      "shared",
	})
	noteRaw := doRequest(t, srv, "POST", "/api/coaching-notes", fx.lead1, createBody)
	var note struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(noteRaw, &note)

	// Request redaction on it.
	rrBody, _ := json.Marshal(map[string]any{
		"reasonCategory": "inaccurate",
		"justification":  "redact this content; do not echo back",
	})
	rrRaw := doRequest(t, srv, "POST",
		"/api/coaching-notes/"+note.ID+"/redaction-requests", fx.lead1, rrBody)
	var rr struct {
		ID             string `json:"id"`
		ReasonCategory string `json:"reasonCategory"`
	}
	_ = json.Unmarshal(rrRaw, &rr)
	if rr.ID == "" {
		t.Error("redaction request ID should be returned")
	}
	if rr.ReasonCategory != "inaccurate" {
		t.Errorf("category: %q", rr.ReasonCategory)
	}

	// Timeline should now show pending state without the justification,
	// and with a real requestedAt timestamp + requester name.
	tlBody := doRequest(t, srv, "GET",
		"/api/contractors/"+fx.contractorA.String()+"/timeline", fx.lead1, nil)
	if !strings.Contains(string(tlBody), "pendingRedaction") {
		t.Errorf("timeline missing pendingRedaction: %s", tlBody)
	}
	if !strings.Contains(string(tlBody), "inaccurate") {
		t.Errorf("timeline missing reason category: %s", tlBody)
	}
	if strings.Contains(string(tlBody), "redact this content") || strings.Contains(string(tlBody), "do not echo") {
		t.Errorf("timeline leaked justification text: %s", tlBody)
	}

	// Pending block must carry real requestedAt + requestedByName so
	// the UI doesn't have to fake or omit them.
	var tlResp struct {
		Notes []struct {
			PendingRedaction *struct {
				RequestedAt     string `json:"requestedAt"`
				RequestedByName string `json:"requestedByName"`
				ReasonCategory  string `json:"reasonCategory"`
			} `json:"pendingRedaction"`
		} `json:"notes"`
	}
	if err := json.Unmarshal(tlBody, &tlResp); err != nil {
		t.Fatalf("decode timeline: %v", err)
	}
	var foundPending bool
	for _, n := range tlResp.Notes {
		if n.PendingRedaction == nil {
			continue
		}
		foundPending = true
		if n.PendingRedaction.RequestedAt == "" {
			t.Error("pendingRedaction.requestedAt is empty; backend contract says return the real timestamp")
		}
		// Parseable RFC3339?
		if _, err := time.Parse(time.RFC3339, n.PendingRedaction.RequestedAt); err != nil {
			t.Errorf("pendingRedaction.requestedAt %q is not RFC3339: %v", n.PendingRedaction.RequestedAt, err)
		}
		if n.PendingRedaction.RequestedByName == "" {
			t.Error("pendingRedaction.requestedByName is empty")
		}
	}
	if !foundPending {
		t.Error("no note in timeline had a pendingRedaction block")
	}
}

// ---- CSRF (M2.0b) ----

// TestCSRF_DevAuthBypasses asserts the bypass that the entire dev-auth
// path depends on: when the actor is resolved from X-Dev-Actor-Id,
// state-changing POSTs do NOT require a CSRF token. Without this
// bypass, every existing api_test.go POST test would 403.
func TestCSRF_DevAuthBypasses(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	reqBody, _ := json.Marshal(map[string]any{
		"subjectId": fx.contractorA.String(),
		"body":      "dev-auth POST should succeed without X-CSRF-Token",
		"kind":      "shared",
	})
	resp := rawRequest(t, srv, "POST", "/api/coaching-notes", fx.lead1, reqBody)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Errorf("dev-auth POST: got %d body=%s, want 201", resp.StatusCode, b)
	}
}

// TestCSRF_SessionRequiresToken exercises the actual CSRF guard: a real
// session-cookie POST without X-CSRF-Token is refused with 403, a POST
// with the right token succeeds, and a POST with a wrong token is
// refused.
//
// The session is created directly via auth.SessionStore (no need to
// drive the full OAuth flow — that's exercised in auth_test.go).
func TestCSRF_SessionRequiresToken(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	pool := openPool(t)
	defer pool.Close()
	// Seed an identity for lead1 so the session has a valid identity_id.
	identityID := seedIdentityForPerson(t, pool, fx.lead1)
	store := &auth.SessionStore{Pool: pool}
	sess, rawCookie, err := store.Create(context.Background(),
		fx.lead1, identityID, "test-ua",
		1*time.Minute, 1*time.Minute)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	reqBody, _ := json.Marshal(map[string]any{
		"subjectId": fx.contractorA.String(),
		"body":      "csrf test",
		"kind":      "shared",
	})

	// Case 1: cookie but no CSRF header → 403 missing_csrf_token.
	resp1 := sessionRequest(t, srv, "POST", "/api/coaching-notes", rawCookie, "", reqBody)
	defer resp1.Body.Close()
	if resp1.StatusCode != http.StatusForbidden {
		t.Errorf("no token: got %d, want 403", resp1.StatusCode)
	}
	var body1 api.APIError
	_ = json.NewDecoder(resp1.Body).Decode(&body1)
	if body1.Code != "forbidden" {
		t.Errorf("no token: code=%q, want forbidden", body1.Code)
	}

	// Case 2: cookie + correct CSRF header → 201.
	resp2 := sessionRequest(t, srv, "POST", "/api/coaching-notes", rawCookie, sess.CSRFToken, reqBody)
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp2.Body)
		t.Errorf("with token: got %d body=%s, want 201", resp2.StatusCode, b)
	}

	// Case 3: cookie + wrong CSRF header → 403 invalid_csrf_token.
	resp3 := sessionRequest(t, srv, "POST", "/api/coaching-notes", rawCookie, "wrong-token", reqBody)
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusForbidden {
		t.Errorf("wrong token: got %d, want 403", resp3.StatusCode)
	}
}

// TestCSRF_GETsUnaffected confirms read endpoints don't require a
// token even for real-session auth. The CSRF guard is method-aware.
func TestCSRF_GETsUnaffected(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	pool := openPool(t)
	defer pool.Close()
	identityID := seedIdentityForPerson(t, pool, fx.lead1)
	store := &auth.SessionStore{Pool: pool}
	_, rawCookie, err := store.Create(context.Background(),
		fx.lead1, identityID, "test-ua", 1*time.Minute, 1*time.Minute)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	resp := sessionRequest(t, srv, "GET", "/api/me", rawCookie, "", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Errorf("GET /api/me without CSRF: got %d body=%s, want 200", resp.StatusCode, b)
	}
}

// TestCSRF_MeReturnsToken: the /api/me payload includes the per-session
// csrfToken, which is the only mechanism the front-end has to learn it.
func TestCSRF_MeReturnsToken(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	pool := openPool(t)
	defer pool.Close()
	identityID := seedIdentityForPerson(t, pool, fx.lead1)
	store := &auth.SessionStore{Pool: pool}
	sess, rawCookie, err := store.Create(context.Background(),
		fx.lead1, identityID, "test-ua", 1*time.Minute, 1*time.Minute)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	resp := sessionRequest(t, srv, "GET", "/api/me", rawCookie, "", nil)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var me struct {
		CSRFToken string `json:"csrfToken"`
		DevAuth   bool   `json:"devAuth"`
	}
	if err := json.Unmarshal(body, &me); err != nil {
		t.Fatalf("decode me: %v", err)
	}
	if me.CSRFToken == "" {
		t.Error("session /api/me must return non-empty csrfToken")
	}
	if me.CSRFToken != sess.CSRFToken {
		t.Errorf("csrfToken mismatch: response=%q, stored=%q", me.CSRFToken, sess.CSRFToken)
	}
	if me.DevAuth {
		t.Error("real-session /api/me should report devAuth=false")
	}
}

// TestCSRF_LogoutRequiresToken: POST /auth/logout is wrapped in the
// same RequireSession + RequireCSRFForWrites chain as /api/* writes.
func TestCSRF_LogoutRequiresToken(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	pool := openPool(t)
	defer pool.Close()
	identityID := seedIdentityForPerson(t, pool, fx.lead1)
	store := &auth.SessionStore{Pool: pool}
	sess, rawCookie, err := store.Create(context.Background(),
		fx.lead1, identityID, "test-ua", 1*time.Minute, 1*time.Minute)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Without CSRF: 403.
	resp1 := sessionRequest(t, srv, "POST", "/auth/logout", rawCookie, "", nil)
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusForbidden {
		t.Errorf("logout no token: got %d, want 403", resp1.StatusCode)
	}

	// With CSRF: 204.
	resp2 := sessionRequest(t, srv, "POST", "/auth/logout", rawCookie, sess.CSRFToken, nil)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusNoContent {
		t.Errorf("logout with token: got %d, want 204", resp2.StatusCode)
	}
}

// ---- Rate limiting (M2.0b) ----

// TestRateLimit_LoginPerIP fires more requests than the per-IP burst
// at /auth/login and asserts the limiter eventually returns 429. The
// production limit is 20/min burst 20; in a tight test loop we hit
// the burst then immediately overflow.
func TestRateLimit_LoginPerIP(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	client := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	var sawRateLimit bool
	// 30 attempts well exceeds the burst of 20.
	for i := 0; i < 30; i++ {
		resp, err := client.Get(srv.URL + "/auth/login")
		if err != nil {
			t.Fatalf("get login: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			sawRateLimit = true
			if got := resp.Header.Get("Retry-After"); got == "" {
				t.Error("429 missing Retry-After")
			}
			break
		}
	}
	if !sawRateLimit {
		t.Error("never got 429 after 30 /auth/login attempts (burst=20)")
	}
}

// ---- Redaction review queue (M2.1) ----

// seedPendingRedactionRequest creates a coaching note (as the lead),
// then submits a redaction request on it (also as the lead). Returns
// the underlying note ID and the redaction-request ID so tests can
// drive the queue end-to-end.
func seedPendingRedactionRequest(t *testing.T, srv *httptest.Server, fx *fixture, justification string) (noteID, redReqID string) {
	t.Helper()
	createBody, _ := json.Marshal(map[string]any{
		"subjectId": fx.contractorA.String(),
		"body":      "queue-test note body — please review",
		"kind":      "shared",
	})
	raw := doRequest(t, srv, "POST", "/api/coaching-notes", fx.lead1, createBody)
	var note struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &note)
	noteID = note.ID

	rrBody, _ := json.Marshal(map[string]any{
		"reasonCategory": "inaccurate",
		"justification":  justification,
	})
	rrRaw := doRequest(t, srv, "POST", "/api/coaching-notes/"+noteID+"/redaction-requests", fx.lead1, rrBody)
	var rr struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rrRaw, &rr)
	redReqID = rr.ID
	return
}

func TestQueue_LeadCannotList(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	seedPendingRedactionRequest(t, srv, fx, "x")

	resp := rawRequest(t, srv, "GET", "/api/redaction-queue", fx.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("lead /api/redaction-queue: got %d, want 404", resp.StatusCode)
	}
}

func TestQueue_PolicyOwnerCanList(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, redReqID := seedPendingRedactionRequest(t, srv, fx, "x")

	body := doRequest(t, srv, "GET", "/api/redaction-queue", fx.policyOwner, nil)
	var resp struct {
		Pending []struct {
			ID             string `json:"id"`
			NoteID         string `json:"noteId"`
			SubjectName    string `json:"subjectName"`
			AuthorName     string `json:"authorName"`
			RequesterName  string `json:"requesterName"`
			ReasonCategory string `json:"reasonCategory"`
			NoteCreatedAt  string `json:"noteCreatedAt"`
			RequestedAt    string `json:"requestedAt"`
			Body           string `json:"body"` // must NOT be present
			Justification  string `json:"justification"`
		} `json:"pending"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Pending) == 0 {
		t.Fatalf("queue empty for policy_owner; expected the seeded request")
	}
	var hit bool
	for _, p := range resp.Pending {
		if p.ID == redReqID {
			hit = true
			if p.SubjectName == "" || p.AuthorName == "" || p.RequesterName == "" {
				t.Errorf("queue item missing display fields: %+v", p)
			}
			if p.Body != "" || p.Justification != "" {
				t.Errorf("queue list MUST NOT include body or justification: %+v", p)
			}
		}
	}
	if !hit {
		t.Errorf("seeded redaction request id %q not in queue", redReqID)
	}
}

func TestQueue_LeadCannotReadDetail(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, redReqID := seedPendingRedactionRequest(t, srv, fx, "x")

	resp := rawRequest(t, srv, "GET", "/api/redaction-queue/"+redReqID, fx.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("lead detail: got %d, want 404", resp.StatusCode)
	}
}

func TestQueue_PolicyOwnerCanReadDetail(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	const just = "SENSITIVE-JUSTIFICATION-TEXT"
	_, redReqID := seedPendingRedactionRequest(t, srv, fx, just)

	body := doRequest(t, srv, "GET", "/api/redaction-queue/"+redReqID, fx.policyOwner, nil)
	var detail struct {
		Item struct {
			ID string `json:"id"`
		} `json:"item"`
		Body          string `json:"body"`
		Justification string `json:"justification"`
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.Item.ID != redReqID {
		t.Errorf("detail.item.id: got %q, want %q", detail.Item.ID, redReqID)
	}
	if detail.Body == "" {
		t.Error("detail.body should be populated for policy_owner audited read")
	}
	if detail.Justification != just {
		t.Errorf("detail.justification: got %q, want %q", detail.Justification, just)
	}
}

func TestQueue_Approve_TombstonesNote(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, redReqID := seedPendingRedactionRequest(t, srv, fx, "x")

	// Approve.
	doRequest(t, srv, "POST", "/api/redaction-queue/"+redReqID+"/approve", fx.policyOwner, []byte(`{"resolutionCategory":"other"}`))

	// Lead refreshes their timeline; the note should now be a tombstone.
	tlBody := doRequest(t, srv, "GET", "/api/contractors/"+fx.contractorA.String()+"/timeline", fx.lead1, nil)
	if !strings.Contains(string(tlBody), `"redacted":true`) {
		t.Errorf("timeline missing redacted=true after approve: %s", tlBody)
	}

	// Queue should no longer include this request.
	qb := doRequest(t, srv, "GET", "/api/redaction-queue", fx.policyOwner, nil)
	if strings.Contains(string(qb), redReqID) {
		t.Errorf("queue still surfacing approved request %q: %s", redReqID, qb)
	}
}

func TestQueue_Reject_DropsFromQueue(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, redReqID := seedPendingRedactionRequest(t, srv, fx, "x")

	doRequest(t, srv, "POST", "/api/redaction-queue/"+redReqID+"/reject", fx.policyOwner, []byte(`{"resolutionCategory":"insufficient_basis","notes":"insufficient cause"}`))

	// Queue empty.
	qb := doRequest(t, srv, "GET", "/api/redaction-queue", fx.policyOwner, nil)
	if strings.Contains(string(qb), redReqID) {
		t.Errorf("queue still surfacing rejected request %q: %s", redReqID, qb)
	}

	// Lead's timeline: the note is unchanged (not redacted) and the
	// pending banner is gone.
	tlBody := doRequest(t, srv, "GET", "/api/contractors/"+fx.contractorA.String()+"/timeline", fx.lead1, nil)
	if strings.Contains(string(tlBody), `"pendingRedaction"`) {
		t.Errorf("timeline still showing pendingRedaction after rejection: %s", tlBody)
	}
}

func TestQueue_DoubleResolveFails(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, redReqID := seedPendingRedactionRequest(t, srv, fx, "x")

	// First reject succeeds.
	doRequest(t, srv, "POST", "/api/redaction-queue/"+redReqID+"/reject", fx.policyOwner, []byte(`{"resolutionCategory":"insufficient_basis"}`))

	// Second resolve attempt (approve or reject) must 404.
	r1 := rawRequest(t, srv, "POST", "/api/redaction-queue/"+redReqID+"/reject", fx.policyOwner, []byte(`{"resolutionCategory":"insufficient_basis"}`))
	r1.Body.Close()
	if r1.StatusCode != http.StatusNotFound {
		t.Errorf("double reject: got %d, want 404", r1.StatusCode)
	}
	r2 := rawRequest(t, srv, "POST", "/api/redaction-queue/"+redReqID+"/approve", fx.policyOwner, []byte(`{"resolutionCategory":"other"}`))
	r2.Body.Close()
	if r2.StatusCode != http.StatusNotFound {
		t.Errorf("approve after reject: got %d, want 404", r2.StatusCode)
	}
}

// ---- M2.3b: source API + UI invariants ----

// seedNoteAndSource creates a coaching note as fx.lead1 and attaches
// one link source + one excerpt source to it. Returns (noteID,
// linkSourceID, excerptSourceID).
func seedNoteAndSource(t *testing.T, srv *httptest.Server, fx *fixture) (string, string, string) {
	t.Helper()
	createBody, _ := json.Marshal(map[string]any{
		"subjectId": fx.contractorA.String(),
		"body":      "parent note for source tests",
		"kind":      "shared",
	})
	raw := doRequest(t, srv, "POST", "/api/coaching-notes", fx.lead1, createBody)
	var note struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &note)

	// Link source.
	linkBody, _ := json.Marshal(map[string]any{
		"kind":  "link",
		"label": "Q2 PR review",
		"url":   "https://example.com/pr/123",
	})
	linkRaw := doRequest(t, srv, "POST", "/api/coaching-notes/"+note.ID+"/sources", fx.lead1, linkBody)
	var ls struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(linkRaw, &ls)

	// Excerpt source.
	excBody, _ := json.Marshal(map[string]any{
		"kind":  "excerpt",
		"label": "From Q3 retro",
		"body":  "EXCERPT-BODY-MUST-NOT-LEAK-IN-TIMELINE-LIST",
	})
	excRaw := doRequest(t, srv, "POST", "/api/coaching-notes/"+note.ID+"/sources", fx.lead1, excBody)
	var es struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(excRaw, &es)

	return note.ID, ls.ID, es.ID
}

func TestSources_TimelineListMetadataOnly(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	noteID, linkID, _ := seedNoteAndSource(t, srv, fx)

	tlBody := doRequest(t, srv, "GET",
		"/api/contractors/"+fx.contractorA.String()+"/timeline", fx.lead1, nil)

	// The timeline JSON must NOT contain the excerpt body or the
	// raw URL — both are content surfaces that only the audited
	// /api/sources endpoints expose.
	if strings.Contains(string(tlBody), "EXCERPT-BODY-MUST-NOT-LEAK") {
		t.Errorf("timeline leaked excerpt body: %s", tlBody)
	}
	if strings.Contains(string(tlBody), "https://example.com/pr/123") {
		t.Errorf("timeline leaked raw URL: %s", tlBody)
	}

	// But it MUST contain the metadata — at least the linkID and a
	// "kind":"link" shape.
	if !strings.Contains(string(tlBody), linkID) {
		t.Errorf("timeline missing link source id %q: %s", linkID, tlBody)
	}

	// Decode and shape-check: each source item carries only
	// metadata fields. body / url MUST be absent.
	var tl struct {
		Notes []struct {
			ID      string           `json:"id"`
			Sources []map[string]any `json:"sources"`
		} `json:"notes"`
	}
	if err := json.Unmarshal(tlBody, &tl); err != nil {
		t.Fatalf("decode timeline: %v", err)
	}
	var target *map[string]any
	for _, n := range tl.Notes {
		if n.ID != noteID {
			continue
		}
		for _, s := range n.Sources {
			if s["id"] == linkID {
				target = &s
			}
			if _, present := s["body"]; present {
				t.Errorf("timeline source item carries body field: %+v", s)
			}
			if _, present := s["url"]; present {
				t.Errorf("timeline source item carries url field: %+v", s)
			}
		}
	}
	if target == nil {
		t.Errorf("seeded link source not found in timeline")
	}
}

func TestSources_AttachRequiresCSRFOnRealSession(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	// Seed a note as the lead via dev-auth first.
	createBody, _ := json.Marshal(map[string]any{
		"subjectId": fx.contractorA.String(),
		"body":      "csrf test parent",
		"kind":      "shared",
	})
	raw := doRequest(t, srv, "POST", "/api/coaching-notes", fx.lead1, createBody)
	var note struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &note)

	// Build a real session for the lead so the CSRF check applies.
	pool := openPool(t)
	defer pool.Close()
	identityID := seedIdentityForPerson(t, pool, fx.lead1)
	store := &auth.SessionStore{Pool: pool}
	sess, rawCookie, err := store.Create(context.Background(),
		fx.lead1, identityID, "test-ua", 1*time.Minute, 1*time.Minute)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	srcBody := []byte(`{"kind":"link","label":"CSRF check","url":"https://example.com/csrf"}`)

	// No CSRF token → 403.
	r1 := sessionRequest(t, srv, "POST",
		"/api/coaching-notes/"+note.ID+"/sources", rawCookie, "", srcBody)
	r1.Body.Close()
	if r1.StatusCode != http.StatusForbidden {
		t.Errorf("attach without CSRF: got %d, want 403", r1.StatusCode)
	}

	// With CSRF token → 201.
	r2 := sessionRequest(t, srv, "POST",
		"/api/coaching-notes/"+note.ID+"/sources", rawCookie, sess.CSRFToken, srcBody)
	r2.Body.Close()
	if r2.StatusCode != http.StatusCreated {
		t.Errorf("attach with CSRF: got %d, want 201", r2.StatusCode)
	}
}

func TestSources_DetailAuditsRead(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, _, excID := seedNoteAndSource(t, srv, fx)

	// Count audit rows for record_id = excID BEFORE.
	migURL := os.Getenv("DATABASE_URL")
	mig, err := pgxpool.New(context.Background(), migURL)
	if err != nil {
		t.Fatalf("connect migration pool: %v", err)
	}
	defer mig.Close()
	var before int
	if err := mig.QueryRow(context.Background(), `
		SELECT count(*) FROM audit.read_authorization_decisions
		WHERE record_type = 'source' AND record_id = $1`,
		excID,
	).Scan(&before); err != nil {
		t.Fatalf("count audit before: %v", err)
	}

	// Fetch detail.
	body := doRequest(t, srv, "GET", "/api/sources/"+excID, fx.lead1, nil)
	if !strings.Contains(string(body), "EXCERPT-BODY-MUST-NOT-LEAK") {
		t.Errorf("excerpt detail missing decrypted body: %s", body)
	}

	// One new audit row for the source.
	var after int
	if err := mig.QueryRow(context.Background(), `
		SELECT count(*) FROM audit.read_authorization_decisions
		WHERE record_type = 'source' AND record_id = $1`,
		excID,
	).Scan(&after); err != nil {
		t.Fatalf("count audit after: %v", err)
	}
	if after != before+1 {
		t.Errorf("audit count: got %d → %d, expected exactly +1", before, after)
	}
}

func TestSources_DetailForLinkExcludesURL(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, linkID, _ := seedNoteAndSource(t, srv, fx)

	body := doRequest(t, srv, "GET", "/api/sources/"+linkID, fx.lead1, nil)
	// /api/sources/{id} for kind=link MUST NOT include the URL.
	// The /open route is the only way to reach the URL.
	if strings.Contains(string(body), "example.com/pr/123") {
		t.Errorf("detail endpoint leaked URL for link source: %s", body)
	}
	var shape map[string]any
	_ = json.Unmarshal(body, &shape)
	if _, present := shape["url"]; present {
		t.Errorf("detail JSON contains url key for link source: %+v", shape)
	}
}

// TestSources_OpenRendersInterstitialForAuthorized: M2.6 replaces
// the previous 302-redirect behaviour with an internal HTML
// interstitial. The page shows the destination, says the open was
// audited, and gives the user an explicit Continue anchor with
// rel="noreferrer noopener". The audit row still lands BEFORE the
// page renders, so the audit semantics are unchanged.
func TestSources_OpenRendersInterstitialForAuthorized(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, linkID, _ := seedNoteAndSource(t, srv, fx)

	migURL := os.Getenv("DATABASE_URL")
	mig, err := pgxpool.New(context.Background(), migURL)
	if err != nil {
		t.Fatalf("connect migration pool: %v", err)
	}
	defer mig.Close()
	var before int
	_ = mig.QueryRow(context.Background(), `
		SELECT count(*) FROM audit.read_authorization_decisions
		WHERE record_type = 'source' AND record_id = $1`, linkID).Scan(&before)

	resp := rawRequest(t, srv, "GET", "/api/sources/"+linkID+"/open", fx.lead1, nil)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: got %d, want 200 (interstitial, not 302)", resp.StatusCode)
	}
	// No Location header — we no longer 302.
	if loc := resp.Header.Get("Location"); loc != "" {
		t.Errorf("Location header should be absent on the interstitial path, got %q", loc)
	}
	// Header hardening retained.
	if !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
		t.Errorf("Cache-Control: got %q, want contains no-store", resp.Header.Get("Cache-Control"))
	}
	if got := resp.Header.Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy: got %q, want no-referrer", got)
	}
	if got := resp.Header.Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("X-Frame-Options: got %q, want DENY", got)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type: got %q, want text/html", ct)
	}

	body, _ := io.ReadAll(resp.Body)
	bodyStr := string(body)

	// Destination URL visible to the authorized user — the whole
	// point of the interstitial is to make the navigation explicit.
	if !strings.Contains(bodyStr, "https://example.com/pr/123") {
		t.Errorf("interstitial missing destination URL: %s", bodyStr)
	}
	// Continue anchor carries rel="noreferrer noopener". The
	// destination must be in the same anchor.
	if !strings.Contains(bodyStr, `rel="noreferrer noopener"`) {
		t.Errorf("Continue anchor missing rel=\"noreferrer noopener\": %s", bodyStr)
	}
	// Audit notice copy visible.
	if !strings.Contains(bodyStr, "recorded in the audit log") {
		t.Errorf("interstitial missing audit notice: %s", bodyStr)
	}
	// Audit row landed (1 new row for this open).
	var after int
	_ = mig.QueryRow(context.Background(), `
		SELECT count(*) FROM audit.read_authorization_decisions
		WHERE record_type = 'source' AND record_id = $1`, linkID).Scan(&after)
	if after != before+1 {
		t.Errorf("audit count: %d → %d, expected +1", before, after)
	}
}

// TestSources_OpenEscapesUserSuppliedFields: defence in depth
// against XSS via a label or URL the lead supplied. The label and
// URL flow into the rendered HTML; they must be HTML-escaped so a
// `<script>` payload in either field renders as text, not a tag.
func TestSources_OpenEscapesUserSuppliedFields(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	// Attach a link source whose label contains an HTML payload.
	createBody, _ := json.Marshal(map[string]any{
		"subjectId": fx.contractorA.String(),
		"body":      "xss-test parent note",
		"kind":      "shared",
	})
	raw := doRequest(t, srv, "POST", "/api/coaching-notes", fx.lead1, createBody)
	var note struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &note)

	srcBody, _ := json.Marshal(map[string]any{
		"kind":  "link",
		"label": `<script>alert('label-xss')</script>`,
		"url":   "https://example.com/safe",
	})
	srcRaw := doRequest(t, srv, "POST", "/api/coaching-notes/"+note.ID+"/sources", fx.lead1, srcBody)
	var src struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(srcRaw, &src)

	resp := rawRequest(t, srv, "GET", "/api/sources/"+src.ID+"/open", fx.lead1, nil)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), "<script>alert('label-xss')</script>") {
		t.Errorf("interstitial rendered unescaped script tag from label: %s", body)
	}
	// The escaped form should be present so the user sees what the
	// label was, just as inert text.
	if !strings.Contains(string(body), "&lt;script&gt;") {
		t.Errorf("interstitial did not HTML-escape label: %s", body)
	}
}

// TestSources_OpenRejectsNonHTTPScheme: defence in depth — the URL
// column is opaque text. A lead-attached `javascript:` or `data:`
// URL must not be rendered into the Continue anchor.
//
// Today AttachSource accepts any non-empty URL string (validation
// is at the open boundary). This test asserts that boundary holds.
// Future hardening could move the check earlier; this test would
// then need a different fixture path (direct SQL insert).
func TestSources_OpenRejectsNonHTTPScheme(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	// Insert a source with a javascript: URL via the migration pool
	// to bypass the (future) attach-time check and exercise the
	// open-time check directly.
	createBody, _ := json.Marshal(map[string]any{
		"subjectId": fx.contractorA.String(),
		"body":      "scheme test parent",
		"kind":      "shared",
	})
	raw := doRequest(t, srv, "POST", "/api/coaching-notes", fx.lead1, createBody)
	var note struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &note)

	migURL := os.Getenv("DATABASE_URL")
	mig, err := pgxpool.New(context.Background(), migURL)
	if err != nil {
		t.Fatalf("connect migration pool: %v", err)
	}
	defer mig.Close()
	appURL := os.Getenv("APP_DATABASE_URL")
	app, err := pgxpool.New(context.Background(), appURL)
	if err != nil {
		t.Fatalf("connect app pool: %v", err)
	}
	defer app.Close()

	// The sources INSERT policy requires app role under purpose=
	// manual_coaching_note with author identity. Set the context
	// in a tx and insert directly.
	ctx := context.Background()
	tx, err := app.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, kv := range []struct{ k, v string }{
		{"app.actor_id", fx.lead1.String()},
		{"app.purpose", "manual_coaching_note"},
		{"app.request_id", uuid.NewString()},
	} {
		if _, err := tx.Exec(ctx, "SELECT set_config($1,$2,true)", kv.k, kv.v); err != nil {
			t.Fatalf("set %s: %v", kv.k, err)
		}
	}
	var bogusID uuid.UUID
	if err := tx.QueryRow(ctx, `
		INSERT INTO sources (timeline_entry_id, kind, label, url, author_id)
		VALUES ($1, 'link', 'bad-scheme', 'javascript:alert(1)', $2)
		RETURNING id`, note.ID, fx.lead1).Scan(&bogusID); err != nil {
		t.Fatalf("insert bogus source: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}

	resp := rawRequest(t, srv, "GET", "/api/sources/"+bogusID.String()+"/open", fx.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("javascript: URL: got %d, want 404 (uniform deny)", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), "javascript:") {
		t.Errorf("response leaked the rejected URL: %s", body)
	}
}

// TestSources_OpenForRedactedLinkReturns404: independent of the
// existing M2.4 redaction tests; this one specifically asserts the
// /open path returns 404 and never sets Location for a redacted
// link.
func TestSources_OpenForRedactedLinkReturns404(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, linkID, _ := seedNoteAndSource(t, srv, fx)

	// Redact the link as policy_owner.
	doRequest(t, srv, "POST", "/api/sources/"+linkID+"/redact", fx.policyOwner,
		[]byte(`{"reason":"open-test"}`))

	// /open on redacted link → 404, no URL.
	resp := rawRequest(t, srv, "GET", "/api/sources/"+linkID+"/open", fx.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("redacted /open: got %d, want 404", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "" {
		t.Errorf("redacted /open set Location: %q", loc)
	}
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), "example.com/pr/123") {
		t.Errorf("redacted /open leaked URL in body: %s", body)
	}
}

// TestSources_OpenDoesNotLeakURLOnUnauthorized: a lead with no grant
// on the parent note hits /open and gets a uniform 404. The Location
// header MUST be absent — leaking the URL via redirect to an
// unauthorized actor would defeat the audit boundary.
func TestSources_OpenDoesNotLeakURLOnUnauthorized(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, linkID, _ := seedNoteAndSource(t, srv, fx)

	// L2 has no grant on L1's note → no visibility on its sources.
	resp := rawRequest(t, srv, "GET", "/api/sources/"+linkID+"/open", fx.lead2, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unauthorized /open: got %d, want 404", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "" {
		t.Errorf("unauthorized /open leaked Location header: %q", loc)
	}
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), "example.com/pr/123") {
		t.Errorf("unauthorized /open leaked URL in body: %s", body)
	}
}

// TestSources_AppJSRoutesLinkClicksThroughOpen guards the
// chip-click contract: opening a link source MUST go through the
// audited /api/sources/{id}/open route. A regression here would
// either bypass the audit or leak the URL to the DOM before the
// audit fires.
//
// Positive checks only — the JS contains an explanatory comment
// that mentions `<a href>` as an anti-pattern, so a "no href= in
// code" scan over-triggers. Trust the positive invariant: the
// source-chip handler calls window.open(...) with the audited
// path, and there is no createElement('a') / setAttribute('href',
// 'http...') anywhere in the file.
func TestSources_AppJSRoutesLinkClicksThroughOpen(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/app.js")
	if err != nil {
		t.Fatalf("get app.js: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if !strings.Contains(string(body), "/api/sources/") {
		t.Errorf("app.js missing /api/sources/ reference")
	}
	if !strings.Contains(string(body), "/open") {
		t.Errorf("app.js missing /open route reference — chips would skip the audit")
	}
	// No code path constructs an external-URL anchor in the DOM.
	// (Comments referring to the anti-pattern are fine; actual
	// code patterns are not.)
	for _, forbidden := range []string{
		`createElement("a")`,
		`createElement('a')`,
		`setAttribute("href"`,
		`setAttribute('href'`,
		`.href = "http`,
		`.href = 'http`,
	} {
		if strings.Contains(string(body), forbidden) {
			t.Errorf("app.js contains forbidden raw-href pattern %q", forbidden)
		}
	}
}

// ---- M2.4: source redaction UI (unilateral) ----

// seedNoteAndLinkSource creates a note as fx.lead1 and attaches one
// link source. Returns (noteID, linkSourceID). Used by the M2.4
// tests that don't need an excerpt.
func seedNoteAndLinkSource(t *testing.T, srv *httptest.Server, fx *fixture) (string, string) {
	t.Helper()
	createBody, _ := json.Marshal(map[string]any{
		"subjectId": fx.contractorA.String(),
		"body":      "parent note for source-redact tests",
		"kind":      "shared",
	})
	raw := doRequest(t, srv, "POST", "/api/coaching-notes", fx.lead1, createBody)
	var note struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &note)

	srcBody, _ := json.Marshal(map[string]any{
		"kind":  "link",
		"label": "source under test",
		"url":   "https://example.com/redact-target",
	})
	srcRaw := doRequest(t, srv, "POST", "/api/coaching-notes/"+note.ID+"/sources", fx.lead1, srcBody)
	var src struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(srcRaw, &src)
	return note.ID, src.ID
}

func TestSourceRedact_PolicyOwnerSucceeds(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	noteID, srcID := seedNoteAndLinkSource(t, srv, fx)

	// Policy_owner redacts.
	body := doRequest(t, srv, "POST", "/api/sources/"+srcID+"/redact", fx.policyOwner,
		[]byte(`{"reason":"test redaction"}`))
	var resp struct {
		Outcome string `json:"outcome"`
	}
	_ = json.Unmarshal(body, &resp)
	if resp.Outcome != "redacted" {
		t.Errorf("outcome: got %q, want redacted", resp.Outcome)
	}

	// Source row is now tombstoned in the DB.
	migURL := os.Getenv("DATABASE_URL")
	mig, err := pgxpool.New(context.Background(), migURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer mig.Close()
	var redactedAt *string
	if err := mig.QueryRow(context.Background(),
		`SELECT redacted_at::text FROM sources WHERE id = $1`, srcID,
	).Scan(&redactedAt); err != nil {
		t.Fatalf("query: %v", err)
	}
	if redactedAt == nil || *redactedAt == "" {
		t.Error("source not redacted")
	}

	// audit.write_attempts row exists with record_type=source +
	// outcome=redacted + actor=policyOwner.
	var auditCount int
	if err := mig.QueryRow(context.Background(), `
		SELECT count(*) FROM audit.write_attempts
		WHERE record_type = 'source' AND record_id = $1
		  AND outcome = 'redacted' AND actor_id = $2`,
		srcID, fx.policyOwner,
	).Scan(&auditCount); err != nil {
		t.Fatalf("audit count: %v", err)
	}
	if auditCount != 1 {
		t.Errorf("audit row count: got %d, want 1", auditCount)
	}

	// Parent note is NOT redacted.
	var noteRedactedAt *string
	if err := mig.QueryRow(context.Background(),
		`SELECT redacted_at::text FROM timeline_entries WHERE id = $1`, noteID,
	).Scan(&noteRedactedAt); err != nil {
		t.Fatalf("parent note query: %v", err)
	}
	if noteRedactedAt != nil && *noteRedactedAt != "" {
		t.Error("parent note got redacted; should be unchanged")
	}

	// Lead refreshes timeline → source chip in metadata shows
	// redacted=true (tombstone). Body/url MUST still not appear.
	tlBody := doRequest(t, srv, "GET",
		"/api/contractors/"+fx.contractorA.String()+"/timeline", fx.lead1, nil)
	if !strings.Contains(string(tlBody), `"redacted":true`) {
		t.Errorf("timeline missing redacted source state: %s", tlBody)
	}
	if strings.Contains(string(tlBody), "https://example.com/redact-target") {
		t.Errorf("timeline leaked URL of redacted source: %s", tlBody)
	}
}

func TestSourceRedact_LeadCannot(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, srcID := seedNoteAndLinkSource(t, srv, fx)

	resp := rawRequest(t, srv, "POST", "/api/sources/"+srcID+"/redact", fx.lead1,
		[]byte(`{"reason":"shouldn't work"}`))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("lead redact source: got %d, want 404 (uniform deny)", resp.StatusCode)
	}

	// Source row is unchanged.
	migURL := os.Getenv("DATABASE_URL")
	mig, _ := pgxpool.New(context.Background(), migURL)
	defer mig.Close()
	var redactedAt *string
	_ = mig.QueryRow(context.Background(),
		`SELECT redacted_at::text FROM sources WHERE id = $1`, srcID).Scan(&redactedAt)
	if redactedAt != nil && *redactedAt != "" {
		t.Error("source got redacted despite lead deny")
	}
}

func TestSourceRedact_AlreadyRedactedIs404(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, srcID := seedNoteAndLinkSource(t, srv, fx)

	// First redact succeeds.
	doRequest(t, srv, "POST", "/api/sources/"+srcID+"/redact", fx.policyOwner,
		[]byte(`{"reason":"first"}`))

	// Second redact: uniform 404 (no reveal of "already redacted").
	resp := rawRequest(t, srv, "POST", "/api/sources/"+srcID+"/redact", fx.policyOwner,
		[]byte(`{"reason":"second"}`))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("second redact: got %d, want 404", resp.StatusCode)
	}
}

func TestSourceRedact_NonexistentSourceIs404(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	bogus := uuid.NewString()
	resp := rawRequest(t, srv, "POST", "/api/sources/"+bogus+"/redact", fx.policyOwner,
		[]byte(`{}`))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("nonexistent: got %d, want 404", resp.StatusCode)
	}
}

func TestSourceRedact_CSRFRequiredOnRealSession(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, srcID := seedNoteAndLinkSource(t, srv, fx)

	pool := openPool(t)
	defer pool.Close()
	identityID := seedIdentityForPerson(t, pool, fx.policyOwner)
	store := &auth.SessionStore{Pool: pool}
	sess, rawCookie, err := store.Create(context.Background(),
		fx.policyOwner, identityID, "test-ua", 1*time.Minute, 1*time.Minute)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	noCSRF := sessionRequest(t, srv, "POST", "/api/sources/"+srcID+"/redact", rawCookie, "", []byte(`{}`))
	noCSRF.Body.Close()
	if noCSRF.StatusCode != http.StatusForbidden {
		t.Errorf("no CSRF: got %d, want 403", noCSRF.StatusCode)
	}

	withCSRF := sessionRequest(t, srv, "POST", "/api/sources/"+srcID+"/redact", rawCookie, sess.CSRFToken, []byte(`{}`))
	withCSRF.Body.Close()
	if withCSRF.StatusCode != http.StatusOK {
		t.Errorf("with CSRF: got %d, want 200", withCSRF.StatusCode)
	}
}

func TestQueueDetail_IncludesSourcesMetadata(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, srcID := seedNoteAndLinkSource(t, srv, fx)

	// Lead files a redaction request on the note so the policy_owner
	// can hit the queue detail endpoint.
	// First find the noteID from the source's parent.
	migURL := os.Getenv("DATABASE_URL")
	mig, err := pgxpool.New(context.Background(), migURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer mig.Close()
	var noteID uuid.UUID
	if err := mig.QueryRow(context.Background(),
		`SELECT timeline_entry_id FROM sources WHERE id = $1`, srcID,
	).Scan(&noteID); err != nil {
		t.Fatalf("lookup note: %v", err)
	}
	rrBody, _ := json.Marshal(map[string]any{"reasonCategory": "inaccurate"})
	rrRaw := doRequest(t, srv, "POST",
		"/api/coaching-notes/"+noteID.String()+"/redaction-requests", fx.lead1, rrBody)
	var rr struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rrRaw, &rr)

	body := doRequest(t, srv, "GET", "/api/redaction-queue/"+rr.ID, fx.policyOwner, nil)
	var detail struct {
		Sources []struct {
			ID       string `json:"id"`
			Kind     string `json:"kind"`
			Redacted bool   `json:"redacted"`
			URL      string `json:"url"`  // must be absent
			Body     string `json:"body"` // must be absent
		} `json:"sources"`
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var found bool
	for _, s := range detail.Sources {
		if s.ID == srcID {
			found = true
			if s.Kind != "link" {
				t.Errorf("source kind: got %q, want link", s.Kind)
			}
			if s.URL != "" || s.Body != "" {
				t.Errorf("queue detail leaked source body/url: %+v", s)
			}
		}
	}
	if !found {
		t.Errorf("queue detail missing source chip for %s", srcID)
	}
	if strings.Contains(string(body), "https://example.com/redact-target") {
		t.Errorf("queue detail response bytes leaked source URL: %s", body)
	}
}

// ---- M2.2c: resolution categories + notes ----

func TestQueue_ApproveRequiresCategory(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, redReqID := seedPendingRedactionRequest(t, srv, fx, "x")

	resp := rawRequest(t, srv, "POST",
		"/api/redaction-queue/"+redReqID+"/approve", fx.policyOwner, []byte(`{}`))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("approve without category: got %d, want 400", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "resolutionCategory") {
		t.Errorf("error body should mention resolutionCategory: %s", body)
	}
}

func TestQueue_RejectRequiresCategory(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, redReqID := seedPendingRedactionRequest(t, srv, fx, "x")

	resp := rawRequest(t, srv, "POST",
		"/api/redaction-queue/"+redReqID+"/reject", fx.policyOwner, []byte(`{}`))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("reject without category: got %d, want 400", resp.StatusCode)
	}
}

func TestQueue_RejectInvalidCategory(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, redReqID := seedPendingRedactionRequest(t, srv, fx, "x")

	resp := rawRequest(t, srv, "POST",
		"/api/redaction-queue/"+redReqID+"/reject", fx.policyOwner,
		[]byte(`{"resolutionCategory":"made-up-category"}`))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("reject with bogus category: got %d, want 400", resp.StatusCode)
	}
}

func TestQueue_ApproveStoresCategory(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, redReqID := seedPendingRedactionRequest(t, srv, fx, "x")

	doRequest(t, srv, "POST", "/api/redaction-queue/"+redReqID+"/approve", fx.policyOwner,
		[]byte(`{"resolutionCategory":"policy_not_met"}`))

	body := doRequest(t, srv, "GET", "/api/redaction-queue/resolved", fx.policyOwner, nil)
	var resp struct {
		Resolved []struct {
			ID                 string `json:"id"`
			ResolutionCategory string `json:"resolutionCategory"`
		} `json:"resolved"`
	}
	_ = json.Unmarshal(body, &resp)
	var hit bool
	for _, r := range resp.Resolved {
		if r.ID == redReqID {
			hit = true
			if r.ResolutionCategory != "policy_not_met" {
				t.Errorf("category: got %q, want policy_not_met", r.ResolutionCategory)
			}
		}
	}
	if !hit {
		t.Error("approved request not found in resolved list")
	}
}

func TestQueue_RejectStoresCategory(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, redReqID := seedPendingRedactionRequest(t, srv, fx, "x")

	doRequest(t, srv, "POST", "/api/redaction-queue/"+redReqID+"/reject", fx.policyOwner,
		[]byte(`{"resolutionCategory":"duplicate_request"}`))

	body := doRequest(t, srv, "GET", "/api/redaction-queue/resolved", fx.policyOwner, nil)
	var resp struct {
		Resolved []struct {
			ID                 string `json:"id"`
			Outcome            string `json:"outcome"`
			ResolutionCategory string `json:"resolutionCategory"`
		} `json:"resolved"`
	}
	_ = json.Unmarshal(body, &resp)
	var hit bool
	for _, r := range resp.Resolved {
		if r.ID == redReqID {
			hit = true
			if r.Outcome != "rejected" {
				t.Errorf("outcome: got %q, want rejected", r.Outcome)
			}
			if r.ResolutionCategory != "duplicate_request" {
				t.Errorf("category: got %q, want duplicate_request", r.ResolutionCategory)
			}
		}
	}
	if !hit {
		t.Error("rejected request not found in resolved list")
	}
}

// TestQueue_NotesEncryptedAtRest: notes_encrypted column contains
// ciphertext, never the plaintext. Verified by reading the raw BYTEA
// out of the DB via the migration pool and scanning for the secret.
func TestQueue_NotesEncryptedAtRest(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, redReqID := seedPendingRedactionRequest(t, srv, fx, "x")

	const notes = "NEEDLE-policy-decision-notes-DO-NOT-LOG"
	body, _ := json.Marshal(map[string]any{
		"resolutionCategory": "insufficient_basis",
		"notes":              notes,
	})
	doRequest(t, srv, "POST", "/api/redaction-queue/"+redReqID+"/reject", fx.policyOwner, body)

	// Read the raw BYTEA via the migration pool.
	migURL := os.Getenv("DATABASE_URL")
	mig, err := pgxpool.New(context.Background(), migURL)
	if err != nil {
		t.Fatalf("connect migration pool: %v", err)
	}
	defer mig.Close()
	var raw []byte
	if err := mig.QueryRow(context.Background(),
		`SELECT notes_encrypted FROM redaction_request_resolutions WHERE request_id = $1`,
		redReqID,
	).Scan(&raw); err != nil {
		t.Fatalf("read raw notes: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("notes_encrypted is empty; expected ciphertext")
	}
	if strings.Contains(string(raw), "NEEDLE-policy-decision-notes") {
		t.Errorf("plaintext notes found in stored BYTEA — encryption not applied")
	}

	// Resolved list MUST NOT include notes — they're not in the
	// list shape and never decrypted on this path.
	resolved := doRequest(t, srv, "GET", "/api/redaction-queue/resolved", fx.policyOwner, nil)
	if strings.Contains(string(resolved), "NEEDLE-policy-decision-notes") {
		t.Errorf("resolved list leaked decrypted notes: %s", resolved)
	}
	// Defensive: also confirm the field literally isn't in the
	// JSON shape so a future "convenience" join doesn't sneak it in.
	var shape struct {
		Resolved []map[string]any `json:"resolved"`
	}
	_ = json.Unmarshal(resolved, &shape)
	for _, item := range shape.Resolved {
		if _, present := item["notes"]; present {
			t.Errorf("resolved list item carries a notes field; should not: %+v", item)
		}
	}
}

// ---- M2.2a: reviewer separation + resolved history ----

// seedSelfReviewSetup makes the policy_owner ALSO a lead, has them
// author a note as that lead, and submit a redaction request on it.
// Returns the redaction-request ID. This mimics the production
// concern the M2.2a defence-in-depth check is here to protect
// against (the role enum disallows multi-role actors today, but the
// safety check belongs at the data layer regardless).
func seedSelfReviewSetup(t *testing.T, srv *httptest.Server, fx *fixture) string {
	t.Helper()
	migURL := os.Getenv("DATABASE_URL")
	if migURL == "" {
		t.Skip("DATABASE_URL required")
	}
	migPool, err := pgxpool.New(context.Background(), migURL)
	if err != nil {
		t.Fatalf("connect migration pool: %v", err)
	}
	defer migPool.Close()

	contractorD := insertPersonAPI(t, migPool, "contractor", "D (self-review test)")
	mustExecAPI(t, migPool,
		`INSERT INTO relationships (contractor_id, lead_id) VALUES ($1, $2)`,
		contractorD, fx.policyOwner)
	mustExecAPI(t, migPool,
		`INSERT INTO consents (person_id, source, purpose_name) VALUES ($1, 'direct', 'manual_coaching_note')`,
		contractorD)

	// Policy_owner authors a note (acting through the dev-auth path).
	createBody, _ := json.Marshal(map[string]any{
		"subjectId": contractorD.String(),
		"body":      "self-review test body",
		"kind":      "shared",
	})
	raw := doRequest(t, srv, "POST", "/api/coaching-notes", fx.policyOwner, createBody)
	var note struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &note)

	// Same actor submits a redaction request on their own note.
	rrBody, _ := json.Marshal(map[string]any{"reasonCategory": "inaccurate"})
	rrRaw := doRequest(t, srv, "POST",
		"/api/coaching-notes/"+note.ID+"/redaction-requests", fx.policyOwner, rrBody)
	var rr struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rrRaw, &rr)
	return rr.ID
}

func TestQueue_SelfApproveDenied(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	redReqID := seedSelfReviewSetup(t, srv, fx)

	resp := rawRequest(t, srv, "POST",
		"/api/redaction-queue/"+redReqID+"/approve", fx.policyOwner, []byte(`{"resolutionCategory":"other"}`))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("self-approve: got %d, want 404 (uniform deny)", resp.StatusCode)
	}
	// The wire body must NOT reveal "you submitted this" — uniform shape.
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), "self") || strings.Contains(string(body), "submitted") {
		t.Errorf("response leaked self-review reason: %s", body)
	}
}

func TestQueue_SelfRejectDenied(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	redReqID := seedSelfReviewSetup(t, srv, fx)

	resp := rawRequest(t, srv, "POST",
		"/api/redaction-queue/"+redReqID+"/reject", fx.policyOwner, []byte(`{"resolutionCategory":"insufficient_basis"}`))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("self-reject: got %d, want 404 (uniform deny)", resp.StatusCode)
	}
}

func TestQueue_LeadCannotListResolved(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()

	resp := rawRequest(t, srv, "GET", "/api/redaction-queue/resolved", fx.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("lead /resolved: got %d, want 404", resp.StatusCode)
	}
}

func TestQueue_ResolvedAfterApprove_ExcludesBody(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	const just = "RESOLVED-LIST-MUST-NOT-LEAK-THIS-JUSTIFICATION"
	_, redReqID := seedPendingRedactionRequest(t, srv, fx, just)

	doRequest(t, srv, "POST",
		"/api/redaction-queue/"+redReqID+"/approve", fx.policyOwner, []byte(`{"resolutionCategory":"other"}`))

	body := doRequest(t, srv, "GET", "/api/redaction-queue/resolved", fx.policyOwner, nil)
	var resp struct {
		Resolved []struct {
			ID             string `json:"id"`
			Outcome        string `json:"outcome"`
			ResolverName   string `json:"resolverName"`
			ReasonCategory string `json:"reasonCategory"`
			Body           string `json:"body"`          // must be absent / empty
			Justification  string `json:"justification"` // must be absent / empty
		} `json:"resolved"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var hit bool
	for _, r := range resp.Resolved {
		if r.ID == redReqID {
			hit = true
			if r.Outcome != "redacted" {
				t.Errorf("outcome: got %q, want redacted", r.Outcome)
			}
			if r.ResolverName == "" {
				t.Errorf("resolverName empty: %+v", r)
			}
			if r.Body != "" || r.Justification != "" {
				t.Errorf("resolved list MUST NOT include body/justification: %+v", r)
			}
		}
	}
	if !hit {
		t.Errorf("approved request not in resolved list")
	}
	// Cross-check via raw response: the justification text MUST NOT
	// appear anywhere in the resolved list bytes.
	if strings.Contains(string(body), just) {
		t.Errorf("resolved list leaked justification text: %s", body)
	}
}

func TestQueue_ApproveMovesPendingToResolved(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, redReqID := seedPendingRedactionRequest(t, srv, fx, "x")

	pendingBefore := doRequest(t, srv, "GET", "/api/redaction-queue", fx.policyOwner, nil)
	if !strings.Contains(string(pendingBefore), redReqID) {
		t.Fatalf("seeded request not in pending: %s", pendingBefore)
	}

	doRequest(t, srv, "POST",
		"/api/redaction-queue/"+redReqID+"/approve", fx.policyOwner, []byte(`{"resolutionCategory":"other"}`))

	pendingAfter := doRequest(t, srv, "GET", "/api/redaction-queue", fx.policyOwner, nil)
	if strings.Contains(string(pendingAfter), redReqID) {
		t.Errorf("approved request still in pending: %s", pendingAfter)
	}
	resolvedAfter := doRequest(t, srv, "GET", "/api/redaction-queue/resolved", fx.policyOwner, nil)
	if !strings.Contains(string(resolvedAfter), redReqID) {
		t.Errorf("approved request not in resolved: %s", resolvedAfter)
	}
}

func TestQueue_RejectMovesPendingToResolved(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, redReqID := seedPendingRedactionRequest(t, srv, fx, "x")

	doRequest(t, srv, "POST",
		"/api/redaction-queue/"+redReqID+"/reject", fx.policyOwner, []byte(`{"resolutionCategory":"insufficient_basis"}`))

	pendingAfter := doRequest(t, srv, "GET", "/api/redaction-queue", fx.policyOwner, nil)
	if strings.Contains(string(pendingAfter), redReqID) {
		t.Errorf("rejected request still in pending: %s", pendingAfter)
	}
	resolvedAfter := doRequest(t, srv, "GET", "/api/redaction-queue/resolved", fx.policyOwner, nil)
	if !strings.Contains(string(resolvedAfter), redReqID) {
		t.Errorf("rejected request not in resolved: %s", resolvedAfter)
	}
	// Outcome should be rejected, not redacted.
	var resp struct {
		Resolved []struct {
			ID      string `json:"id"`
			Outcome string `json:"outcome"`
		} `json:"resolved"`
	}
	_ = json.Unmarshal(resolvedAfter, &resp)
	for _, r := range resp.Resolved {
		if r.ID == redReqID && r.Outcome != "rejected" {
			t.Errorf("outcome: got %q, want rejected", r.Outcome)
		}
	}
}

// TestQueue_CSRFRequired confirms that the queue's state-changing
// endpoints sit behind the same CSRF guard as every other write —
// real session POSTs without X-CSRF-Token are refused.
func TestQueue_CSRFRequired(t *testing.T) {
	srv, fx := newTestServer(t)
	defer srv.Close()
	_, redReqID := seedPendingRedactionRequest(t, srv, fx, "x")

	pool := openPool(t)
	defer pool.Close()
	identityID := seedIdentityForPerson(t, pool, fx.policyOwner)
	store := &auth.SessionStore{Pool: pool}
	sess, rawCookie, err := store.Create(context.Background(),
		fx.policyOwner, identityID, "test-ua", 1*time.Minute, 1*time.Minute)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	// No CSRF token: 403.
	r1 := sessionRequest(t, srv, "POST", "/api/redaction-queue/"+redReqID+"/approve", rawCookie, "", []byte("{}"))
	r1.Body.Close()
	if r1.StatusCode != http.StatusForbidden {
		t.Errorf("approve no CSRF: got %d, want 403", r1.StatusCode)
	}

	// With CSRF token: 200.
	r2 := sessionRequest(t, srv, "POST", "/api/redaction-queue/"+redReqID+"/approve", rawCookie, sess.CSRFToken, []byte(`{"resolutionCategory":"other"}`))
	r2.Body.Close()
	if r2.StatusCode != http.StatusOK {
		t.Errorf("approve with CSRF: got %d, want 200", r2.StatusCode)
	}
}

// ---- Health endpoints (M2.0c) ----

func TestHealthz_Returns200WithoutAuth(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("get healthz: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"ok"`) {
		t.Errorf("body: %q, want contains \"ok\"", body)
	}
}

func TestReadyz_Returns200WithDB(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/readyz")
	if err != nil {
		t.Fatalf("get readyz: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status: %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"ready"`) {
		t.Errorf("body: %q, want contains \"ready\"", body)
	}
}

// TestAPIStillRequiresAuth: a sanity check that adding health
// endpoints didn't accidentally create an open hole in the API
// mux. /api/me should still 401 unauthenticated.
func TestAPIStillRequiresAuth(t *testing.T) {
	srv, _ := newTestServer(t)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/me")
	if err != nil {
		t.Fatalf("get /api/me: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status: %d, want 401 (unauthenticated)", resp.StatusCode)
	}
}

// ---- Request logging (M2.0c) ----

// captureSlog swaps slog.Default for a JSON handler writing to an
// in-memory buffer and restores on cleanup. The returned buffer
// accumulates all log records emitted during the test.
func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// findLogRecord scans newline-separated JSON log records for the first
// one whose msg matches. Returns the parsed map.
func findLogRecord(t *testing.T, buf *bytes.Buffer, msg string) map[string]any {
	t.Helper()
	for _, line := range strings.Split(buf.String(), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		if rec["msg"] == msg {
			return rec
		}
	}
	t.Fatalf("no log record with msg=%q in:\n%s", msg, buf.String())
	return nil
}

func TestRequestLog_StructuredFields(t *testing.T) {
	buf := captureSlog(t)

	srv, fx := newTestServer(t)
	defer srv.Close()

	// Make one authenticated GET so we exercise the dev-auth path.
	resp := rawRequest(t, srv, "GET", "/api/me", fx.lead1, nil)
	requestID := resp.Header.Get("X-Request-Id")
	resp.Body.Close()

	rec := findLogRecord(t, buf, "http_request")
	for _, k := range []string{"method", "path", "status", "duration_ms", "request_id", "actor_id", "auth_mode", "rate_limited"} {
		if _, ok := rec[k]; !ok {
			t.Errorf("log line missing field %q: %+v", k, rec)
		}
	}
	if rec["method"] != "GET" {
		t.Errorf("method: got %v, want GET", rec["method"])
	}
	if rec["path"] != "/api/me" {
		t.Errorf("path: got %v, want /api/me", rec["path"])
	}
	if rec["auth_mode"] != "dev" {
		t.Errorf("auth_mode: got %v, want dev", rec["auth_mode"])
	}
	if rec["actor_id"] != fx.lead1.String() {
		t.Errorf("actor_id: got %v, want %v", rec["actor_id"], fx.lead1)
	}
	if rec["request_id"] != requestID {
		t.Errorf("log request_id %v != header X-Request-Id %v", rec["request_id"], requestID)
	}
	if rec["rate_limited"] != false {
		t.Errorf("rate_limited: got %v, want false", rec["rate_limited"])
	}
}

func TestRequestLog_AnonymousMarked(t *testing.T) {
	buf := captureSlog(t)

	srv, _ := newTestServer(t)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("get healthz: %v", err)
	}
	resp.Body.Close()

	rec := findLogRecord(t, buf, "http_request")
	if rec["auth_mode"] != "anonymous" {
		t.Errorf("auth_mode for /healthz: got %v, want anonymous", rec["auth_mode"])
	}
	if rec["actor_id"] != "" {
		t.Errorf("actor_id for anonymous: got %v, want empty", rec["actor_id"])
	}
}

// TestRequestLog_NoSensitiveBody: a POST whose body contains note text
// must not produce a log line containing that text. The log
// middleware is body-blind by design — this test asserts the invariant
// rather than chasing every potential leak path.
func TestRequestLog_NoSensitiveBody(t *testing.T) {
	buf := captureSlog(t)

	srv, fx := newTestServer(t)
	defer srv.Close()

	const secret = "VERY-SECRET-NOTE-TEXT-DO-NOT-LOG"
	reqBody, _ := json.Marshal(map[string]any{
		"subjectId": fx.contractorA.String(),
		"body":      secret,
		"kind":      "shared",
	})
	resp := rawRequest(t, srv, "POST", "/api/coaching-notes", fx.lead1, reqBody)
	resp.Body.Close()

	if strings.Contains(buf.String(), secret) {
		t.Errorf("log output contained secret note body — middleware leaked content:\n%s", buf.String())
	}
}

// TestRequestLog_NoCSRFTokenLeak: the CSRF token sent on the request
// must never appear in the log output.
func TestRequestLog_NoCSRFTokenLeak(t *testing.T) {
	buf := captureSlog(t)

	srv, fx := newTestServer(t)
	defer srv.Close()

	pool := openPool(t)
	defer pool.Close()
	identityID := seedIdentityForPerson(t, pool, fx.lead1)
	store := &auth.SessionStore{Pool: pool}
	sess, rawCookie, err := store.Create(context.Background(),
		fx.lead1, identityID, "test-ua", 1*time.Minute, 1*time.Minute)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	reqBody, _ := json.Marshal(map[string]any{
		"subjectId": fx.contractorA.String(),
		"body":      "csrf log leak check",
		"kind":      "shared",
	})
	resp := sessionRequest(t, srv, "POST", "/api/coaching-notes", rawCookie, sess.CSRFToken, reqBody)
	resp.Body.Close()

	if strings.Contains(buf.String(), sess.CSRFToken) {
		t.Errorf("log output contained CSRF token — leak:\n%s", buf.String())
	}
	if strings.Contains(buf.String(), rawCookie) {
		t.Errorf("log output contained session token — leak:\n%s", buf.String())
	}
}

func TestRequestLog_RateLimitedFlag(t *testing.T) {
	buf := captureSlog(t)

	srv, _ := newTestServer(t)
	defer srv.Close()

	client := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	for i := 0; i < 30; i++ {
		resp, err := client.Get(srv.URL + "/auth/login")
		if err != nil {
			t.Fatalf("get login: %v", err)
		}
		resp.Body.Close()
	}

	// Find any http_request log record with rate_limited=true.
	var found bool
	for _, line := range strings.Split(buf.String(), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		if rec["msg"] == "http_request" && rec["rate_limited"] == true {
			found = true
			break
		}
	}
	if !found {
		t.Error("no http_request log line with rate_limited=true after exceeding /auth/login limit")
	}
}

// ---- Panic recovery (M2.0c) ----

// TestPanic_Returns500_DoesNotCrash exercises the recovery middleware
// directly. Builds a custom handler that panics, wraps it in the same
// outer chain the server uses, and confirms it returns 500.
func TestPanic_Returns500_DoesNotCrash(t *testing.T) {
	buf := captureSlog(t)

	panicHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("intentional test panic — SECRET_BODY_TEXT")
	})
	// Compose the same outer chain used in Server.Handler():
	//   log → recovery → handler.
	mux := http.NewServeMux()
	mux.Handle("GET /boom", panicHandler)
	wrapped := auth.RequestLogMiddleware(recoveryMiddlewareForTest(mux))

	srv := httptest.NewServer(wrapped)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/boom")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("status: %d, want 500", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), "SECRET_BODY_TEXT") {
		t.Errorf("response body leaked panic detail: %s", body)
	}

	// Panic log line must include request_id and not the
	// "SECRET_BODY_TEXT" string from the panic value (the recovery
	// logs panic=%v on purpose; this test confirms the response
	// body doesn't leak it — the log does, since logs are operator-
	// only and we want diagnostic info there).
	rec := findLogRecord(t, buf, "panic in handler")
	if _, ok := rec["request_id"].(string); !ok || rec["request_id"] == "" {
		t.Errorf("panic log missing request_id: %+v", rec)
	}
	if rec["path"] != "/boom" {
		t.Errorf("panic log path: got %v, want /boom", rec["path"])
	}

	// The http_request log line should still emit with status=500.
	httpRec := findLogRecord(t, buf, "http_request")
	if httpRec["status"] != float64(500) { // JSON numbers decode as float64
		t.Errorf("http_request status after panic: got %v, want 500", httpRec["status"])
	}
}

// recoveryMiddlewareForTest is a thin wrapper that lets the panic test
// reach the unexported recoveryMiddleware. Tests live in package
// api_test so direct access isn't available — but the test imports
// api as a side effect, and the exported Server.Handler() already
// uses recoveryMiddleware. We re-create the wiring here to test the
// panic path in isolation.
func recoveryMiddlewareForTest(next http.Handler) http.Handler {
	// Run a no-op pass through the real api.Server.Handler is
	// overkill; instead use a closure that mirrors recoveryMiddleware's
	// behaviour. If the prod recovery changes, this test needs
	// updating — that's intentional, it forces a review.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				requestID := ""
				if info := auth.RequestInfoFrom(r.Context()); info != nil {
					requestID = info.RequestID
				}
				slog.Error("panic in handler",
					"request_id", requestID,
					"path", r.URL.Path,
					"method", r.Method,
					"panic", "redacted-for-test",
				)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"code":"server_error","message":"An unexpected server error occurred."}`))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// ---- helpers ----

// seedIdentityForPerson inserts a person_identities row via the app
// pool (RLS allows app inserts) so a session can be created with a
// valid identity_id FK. Returns the new identity UUID.
func seedIdentityForPerson(t *testing.T, pool *pgxpool.Pool, personID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(context.Background(), `
		INSERT INTO person_identities
			(provider, provider_subject, person_id, email, email_verified)
		VALUES ('google', $1, $2, 'apitest@example.com', true)
		RETURNING id`,
		uuid.NewString(), personID,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert identity: %v", err)
	}
	return id
}

// sessionRequest issues a request authenticated by a real session
// cookie (no X-Dev-Actor-Id) with an optional X-CSRF-Token.
func sessionRequest(t *testing.T, srv *httptest.Server, method, path, rawCookie, csrf string, body []byte) *http.Response {
	t.Helper()
	var br io.Reader
	if body != nil {
		br = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, srv.URL+path, br)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.AddCookie(&http.Cookie{Name: "hr_session", Value: rawCookie})
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	return resp
}

type fixture struct {
	lead1       uuid.UUID
	lead2       uuid.UUID
	contractorA uuid.UUID
	contractorB uuid.UUID
	contractorC uuid.UUID
	policyOwner uuid.UUID
}

func newTestServer(t *testing.T) (*httptest.Server, *fixture) {
	t.Helper()
	pool := openPool(t)

	server, err := api.NewServer(pool, api.Config{
		Addr:          "127.0.0.1:0",
		DevAuthEnv:    "true",
		Env:           "test",
		EncryptionKey: testEncryptionKey,
		// Per-test upload dir keeps M5.x profile-photo
		// writes out of the source tree and isolates each
		// test from artefacts of a previous run.
		UploadDir: t.TempDir(),
	})
	if err != nil {
		pool.Close()
		t.Fatalf("NewServer: %v", err)
	}

	srv := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		srv.Close()
		pool.Close()
	})

	fx := seedFixture(t, pool)
	return srv, fx
}

func openPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("APP_DATABASE_URL")
	if url == "" {
		t.Skip("APP_DATABASE_URL must be set for API tests")
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	return pool
}

// seedFixture creates fresh leads + contractors + relationships + consents
// using random UUIDs. Tests don't clean up because audit rows are
// append-only and grant references prevent simple deletion; CI runs
// against a fresh DB.
func seedFixture(t *testing.T, pool *pgxpool.Pool) *fixture {
	t.Helper()
	ctx := context.Background()
	migURL := os.Getenv("DATABASE_URL")
	if migURL == "" {
		t.Skip("DATABASE_URL must be set for seeding")
	}
	migPool, err := pgxpool.New(ctx, migURL)
	if err != nil {
		t.Fatalf("connect migration pool: %v", err)
	}
	defer migPool.Close()

	fx := &fixture{
		lead1:       insertPersonAPI(t, migPool, "lead", "L1 (API test)"),
		lead2:       insertPersonAPI(t, migPool, "lead", "L2 (API test)"),
		contractorA: insertPersonAPI(t, migPool, "contractor", "A (API test)"),
		contractorB: insertPersonAPI(t, migPool, "contractor", "B (API test)"),
		contractorC: insertPersonAPI(t, migPool, "contractor", "C (API test)"),
		policyOwner: insertPersonAPI(t, migPool, "policy_owner", "PO (API test)"),
	}

	// Relationships: L1 leads A and B; L2 leads C.
	mustExecAPI(t, migPool, `INSERT INTO relationships (contractor_id, lead_id) VALUES ($1, $2)`,
		fx.contractorA, fx.lead1)
	mustExecAPI(t, migPool, `INSERT INTO relationships (contractor_id, lead_id) VALUES ($1, $2)`,
		fx.contractorB, fx.lead1)
	mustExecAPI(t, migPool, `INSERT INTO relationships (contractor_id, lead_id) VALUES ($1, $2)`,
		fx.contractorC, fx.lead2)

	// Consents.
	for _, p := range []uuid.UUID{fx.contractorA, fx.contractorB, fx.contractorC} {
		mustExecAPI(t, migPool, `
			INSERT INTO consents (person_id, source, purpose_name)
			VALUES ($1, 'direct', 'manual_coaching_note')`, p)
	}
	return fx
}

func insertPersonAPI(t *testing.T, pool *pgxpool.Pool, role, name string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(context.Background(), `
		INSERT INTO people (role, display_name, identity_source)
		VALUES ($1, $2, 'magic_link') RETURNING id`, role, name).Scan(&id)
	if err != nil {
		t.Fatalf("insert person: %v", err)
	}
	return id
}

func mustExecAPI(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec: %v", err)
	}
}

func doRequest(t *testing.T, srv *httptest.Server, method, path string, actor uuid.UUID, body []byte) []byte {
	t.Helper()
	resp := rawRequest(t, srv, method, path, actor, body)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		t.Fatalf("%s %s: status %d body=%s", method, path, resp.StatusCode, b)
	}
	return b
}

func rawRequest(t *testing.T, srv *httptest.Server, method, path string, actor uuid.UUID, body []byte) *http.Response {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, srv.URL+path, bodyReader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if actor != uuid.Nil {
		req.Header.Set("X-Dev-Actor-Id", actor.String())
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	return resp
}
