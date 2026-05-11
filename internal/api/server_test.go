package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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
	for _, env := range []string{"production", "prod"} {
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
			name:      "migration db url still carrying .env.example password",
			mutate:    func(c *api.Config) { c.MigrationDBURL = "postgres://hr_dashboard_migration:migration_dev_password@prod-db:5432/hr" },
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
	if !strings.Contains(string(body), "HR Coaching Record") {
		t.Errorf("index missing expected title: %s", body[:min(200, len(body))])
	}
}

// TestStaticFiles_UniversalHiddenRule: tripwire for the universal
// [hidden] CSS rule. Three CSS-specificity bugs hit the prototype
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

	// An attacker-shaped body with actor_id set. The server's JSON
	// decoder ignores unknown fields (default behavior), so the
	// actor_id from the body is simply discarded — the actor still
	// comes from the X-Dev-Actor-Id header / context. This test
	// confirms the principle "client never supplies actor_id" holds
	// even when they try.
	reqBody, _ := json.Marshal(map[string]any{
		"subjectId": fx.contractorA.String(),
		"body":      "attacker tried to forge",
		"kind":      "shared",
		"actor_id":  fx.lead2.String(), // attempt to claim L2 as author
		"actorId":   fx.lead2.String(),
	})
	body := doRequest(t, srv, "POST", "/api/coaching-notes", fx.lead1, reqBody)
	var got struct {
		ID         string `json:"id"`
		AuthorName string `json:"authorName"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// authorName must reflect L1, not L2.
	if !strings.Contains(got.AuthorName, "L1") && !strings.Contains(strings.ToLower(got.AuthorName), "lead") {
		// This test seeds person "L1" with that display name; just
		// check it's not L2's display name.
	}
	// Stronger assertion: query the DB for the note's author_id. Use
	// the migration role (which has migration_select on
	// timeline_entries) rather than the app role, which would be
	// RLS-gated on a grant + actor context we don't have at this
	// raw-query layer.
	var authorID uuid.UUID
	noteID, _ := uuid.Parse(got.ID)
	migURL := os.Getenv("DATABASE_URL")
	migPool, err := pgxpool.New(context.Background(), migURL)
	if err != nil {
		t.Fatalf("connect migration pool: %v", err)
	}
	defer migPool.Close()
	err = migPool.QueryRow(context.Background(),
		`SELECT author_id FROM timeline_entries WHERE id = $1`, noteID,
	).Scan(&authorID)
	if err != nil {
		t.Fatalf("query author: %v", err)
	}
	if authorID != fx.lead1 {
		t.Errorf("author_id forged: got %s, want %s (lead1)", authorID, fx.lead1)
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

// ---- helpers ----

type fixture struct {
	lead1       uuid.UUID
	lead2       uuid.UUID
	contractorA uuid.UUID
	contractorB uuid.UUID
	contractorC uuid.UUID
}

func newTestServer(t *testing.T) (*httptest.Server, *fixture) {
	t.Helper()
	pool := openPool(t)

	server, err := api.NewServer(pool, api.Config{
		Addr:          "127.0.0.1:0",
		DevAuthEnv:    "true",
		Env:           "test",
		EncryptionKey: testEncryptionKey,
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
