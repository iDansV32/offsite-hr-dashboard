package auth

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/api/idtoken"
)

// TokenClaims is the subset of the ID-token payload the auth flow
// cares about. Other claims are intentionally not exposed — the
// callback handler should be able to make decisions from these five
// fields alone.
type TokenClaims struct {
	Subject       string // Google's `sub` — the stable identity
	Email         string
	EmailVerified bool
	HostedDomain  string // Google `hd` claim; empty for non-Workspace accounts
	Nonce         string // copied through from the auth request
}

// TokenVerifier verifies a Google ID token. The production
// implementation calls google.golang.org/api/idtoken.Validate, which
// handles JWKS fetching, signature verification, and standard
// iss/aud/exp claims. Tests inject a fake that returns chosen claims.
//
// The interface is small on purpose: the rest of the auth subsystem
// can be unit-tested without making any network calls.
type TokenVerifier interface {
	Verify(ctx context.Context, idToken string) (*TokenClaims, error)
}

// GoogleVerifier is the production TokenVerifier. Audience is set to
// the OAuth client ID — Google ID tokens issued via OAuth carry the
// client ID as their `aud` claim.
type GoogleVerifier struct {
	Audience string
}

func (g *GoogleVerifier) Verify(ctx context.Context, idToken string) (*TokenClaims, error) {
	if g.Audience == "" {
		return nil, errors.New("auth: GoogleVerifier.Audience is empty")
	}
	payload, err := idtoken.Validate(ctx, idToken, g.Audience)
	if err != nil {
		return nil, fmt.Errorf("auth: validate id token: %w", err)
	}
	claims := &TokenClaims{
		Subject: payload.Subject,
	}
	if v, ok := payload.Claims["email"].(string); ok {
		claims.Email = v
	}
	if v, ok := payload.Claims["email_verified"].(bool); ok {
		claims.EmailVerified = v
	}
	if v, ok := payload.Claims["hd"].(string); ok {
		claims.HostedDomain = v
	}
	if v, ok := payload.Claims["nonce"].(string); ok {
		claims.Nonce = v
	}
	return claims, nil
}

// FakeVerifier is the test-only TokenVerifier. The callback handler is
// fully exercisable with this — pass a chosen sub/email/nonce, get
// back the claims, run the rest of the flow against the real DB.
type FakeVerifier struct {
	Claims *TokenClaims
	Err    error
}

func (f *FakeVerifier) Verify(ctx context.Context, idToken string) (*TokenClaims, error) {
	if f.Err != nil {
		return nil, f.Err
	}
	if f.Claims == nil {
		return nil, errors.New("FakeVerifier: no claims configured")
	}
	// Shallow copy so callers can mutate the returned struct without
	// affecting subsequent calls.
	c := *f.Claims
	return &c, nil
}
