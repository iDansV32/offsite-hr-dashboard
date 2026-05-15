package auth_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"offsite.com/hr-dashboard/internal/auth"
)

// TestHandleLogin_PercentEncodedSchemeRelativeIsSanitized is the
// handler-level companion to TestSanitizeReturnTo. The unit
// test pins the helper's behaviour on the literal decoded
// string "//evil.example". This test proves the chain
// (r.URL.Query().Get → sanitizeReturnTo → OAuthStates.Issue)
// actually wires the helper correctly: the wire form
// "%2f%2fevil.example" decodes to "//evil.example" inside the
// handler, and the value persisted into oauth_states must be "/"
// (the fallback), not the decoded scheme-relative form.
//
// Why this matters: a regression that fed the raw query value
// straight into http.Redirect would pass TestSanitizeReturnTo
// (the helper is fine) but fail this test (the handler doesn't
// call it). One end-to-end assertion seals the contract.
func TestHandleLogin_PercentEncodedSchemeRelativeIsSanitized(t *testing.T) {
	app := openPool(t)
	h := newHandlers(t, app)

	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	client := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}

	// %2f%2fevil.example decodes to //evil.example. Pre-PR-A the
	// handler accepted any string starting with "/" — the decoded
	// "//evil.example" would have been stored verbatim and used by
	// http.Redirect after the OAuth round-trip, sending the user
	// off-domain post-auth.
	resp, err := client.Get(srv.URL + "/auth/login?return_to=%2f%2fevil.example")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status: %d, want 302", resp.StatusCode)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	if !strings.HasPrefix(loc.String(), "https://accounts.google.com/") {
		t.Fatalf("redirect target: %q, want accounts.google.com", loc.String())
	}

	// The state cookie carries the raw oauth state; the nonce is
	// in the URL params. Use them to Consume the oauth_states row
	// and inspect the stored return_to value.
	var rawState string
	for _, c := range resp.Cookies() {
		if c.Name == h.Cfg.OAuthStateCookie {
			rawState = c.Value
			break
		}
	}
	if rawState == "" {
		t.Fatal("oauth state cookie not set")
	}
	rawNonce := loc.Query().Get("nonce")
	if rawNonce == "" {
		t.Fatal("nonce missing from redirect URL")
	}

	store := &auth.OAuthStateStore{Pool: app}
	ctx := context.Background()
	storedReturnTo, err := store.Consume(ctx, rawState, rawNonce)
	if err != nil {
		t.Fatalf("consume oauth state: %v", err)
	}
	if storedReturnTo != "/" {
		t.Errorf("stored return_to = %q, want \"/\" (sanitizer must reject the decoded scheme-relative form //evil.example)",
			storedReturnTo)
	}
}

// TestHandleLogin_ValidLocalPathRoundTrips: control case.
// A legitimate "/dashboard?tab=team" must round-trip
// unchanged through the handler → sanitizer → oauth_states
// store. Ensures the regression guard above isn't accidentally
// too aggressive.
func TestHandleLogin_ValidLocalPathRoundTrips(t *testing.T) {
	app := openPool(t)
	h := newHandlers(t, app)

	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	client := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       2 * time.Second,
	}

	wantReturnTo := "/dashboard?tab=team"
	resp, err := client.Get(srv.URL + "/auth/login?return_to=" + url.QueryEscape(wantReturnTo))
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status: %d, want 302", resp.StatusCode)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}

	var rawState string
	for _, c := range resp.Cookies() {
		if c.Name == h.Cfg.OAuthStateCookie {
			rawState = c.Value
			break
		}
	}
	if rawState == "" {
		t.Fatal("oauth state cookie not set")
	}
	rawNonce := loc.Query().Get("nonce")

	store := &auth.OAuthStateStore{Pool: app}
	ctx := context.Background()
	storedReturnTo, err := store.Consume(ctx, rawState, rawNonce)
	if err != nil {
		t.Fatalf("consume oauth state: %v", err)
	}
	if storedReturnTo != wantReturnTo {
		t.Errorf("stored return_to = %q, want %q", storedReturnTo, wantReturnTo)
	}
}
