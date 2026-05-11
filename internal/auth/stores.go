package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// randomToken returns a base64url-encoded 256-bit random token. Used
// for the session cookie value, OAuth state, and OAuth nonce. The
// underlying bytes are sha256-hashed before storage; the raw form is
// what the cookie / URL carries.
func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// ============================================================
// SessionStore
// ============================================================

// Session is the in-DB representation of an active browser session.
// The raw cookie token never lives in this struct — it's derived once
// at creation, returned to the caller (to set as a cookie), and never
// reconstructed.
type Session struct {
	ID                uuid.UUID
	PersonID          uuid.UUID
	IdentityID        uuid.UUID
	CreatedAt         time.Time
	ExpiresAt         time.Time
	AbsoluteExpiresAt time.Time
	LastUsedAt        time.Time
	RevokedAt         *time.Time
	CSRFToken         string // synchronizer token; sent to the front-end via /api/me
}

type SessionStore struct {
	Pool *pgxpool.Pool
}

// Create issues a new session. Returns the session row and the RAW
// session token string. The caller is expected to put the raw token
// in the session cookie and forget it (the DB has only the hash).
// The CSRF token, by contrast, is stored in plaintext and surfaced
// via the Session struct so the front-end can read it through /api/me.
func (s *SessionStore) Create(
	ctx context.Context,
	personID, identityID uuid.UUID,
	userAgent string,
	idleTTL, absoluteTTL time.Duration,
) (sess Session, rawToken string, err error) {
	rawToken, err = randomToken()
	if err != nil {
		return Session{}, "", err
	}
	csrfToken, err := randomToken()
	if err != nil {
		return Session{}, "", err
	}
	now := time.Now().UTC()
	expires := now.Add(idleTTL)
	absoluteExpires := now.Add(absoluteTTL)
	if expires.After(absoluteExpires) {
		expires = absoluteExpires
	}

	id := uuid.New()
	_, err = s.Pool.Exec(ctx, `
		INSERT INTO sessions
			(id, token_hash, person_id, identity_id,
			 expires_at, absolute_expires_at, user_agent, csrf_token)
		VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), $8)`,
		id, hashToken(rawToken), personID, identityID,
		expires, absoluteExpires, userAgent, csrfToken,
	)
	if err != nil {
		return Session{}, "", fmt.Errorf("create session: %w", err)
	}
	return Session{
		ID:                id,
		PersonID:          personID,
		IdentityID:        identityID,
		CreatedAt:         now,
		ExpiresAt:         expires,
		AbsoluteExpiresAt: absoluteExpires,
		LastUsedAt:        now,
		CSRFToken:         csrfToken,
	}, rawToken, nil
}

// Lookup resolves a raw cookie token to its session row. Returns
// ErrNoSession when no active session matches; ErrSessionExpired when
// the row exists but is past its idle or absolute deadline;
// ErrSessionRevoked when explicitly revoked.
//
// On a successful active lookup, last_used_at is bumped and the
// sliding expires_at is extended (up to absolute_expires_at).
func (s *SessionStore) Lookup(
	ctx context.Context,
	rawToken string,
	idleTTL time.Duration,
) (Session, error) {
	if rawToken == "" {
		return Session{}, ErrNoSession
	}
	var sess Session
	err := s.Pool.QueryRow(ctx, `
		SELECT id, person_id, identity_id, created_at, expires_at,
		       absolute_expires_at, last_used_at, revoked_at, csrf_token
		FROM sessions
		WHERE token_hash = $1`, hashToken(rawToken),
	).Scan(&sess.ID, &sess.PersonID, &sess.IdentityID, &sess.CreatedAt,
		&sess.ExpiresAt, &sess.AbsoluteExpiresAt, &sess.LastUsedAt, &sess.RevokedAt,
		&sess.CSRFToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrNoSession
	}
	if err != nil {
		return Session{}, fmt.Errorf("lookup session: %w", err)
	}
	if sess.RevokedAt != nil {
		return Session{}, ErrSessionRevoked
	}
	now := time.Now().UTC()
	if !now.Before(sess.ExpiresAt) || !now.Before(sess.AbsoluteExpiresAt) {
		return Session{}, ErrSessionExpired
	}

	// Extend the sliding window, capped at the absolute ceiling.
	newExpires := now.Add(idleTTL)
	if newExpires.After(sess.AbsoluteExpiresAt) {
		newExpires = sess.AbsoluteExpiresAt
	}
	if _, err := s.Pool.Exec(ctx,
		`UPDATE sessions SET last_used_at = $1, expires_at = $2 WHERE id = $3`,
		now, newExpires, sess.ID,
	); err != nil {
		// Non-fatal: the session is still valid, we just couldn't bump
		// its activity timestamps. Return the session as-is.
		return sess, nil
	}
	sess.LastUsedAt = now
	sess.ExpiresAt = newExpires
	return sess, nil
}

// Revoke marks a session revoked. Used by /auth/logout.
func (s *SessionStore) Revoke(ctx context.Context, sessionID uuid.UUID) error {
	_, err := s.Pool.Exec(ctx,
		`UPDATE sessions SET revoked_at = NOW() WHERE id = $1 AND revoked_at IS NULL`,
		sessionID,
	)
	if err != nil {
		return fmt.Errorf("revoke session: %w", err)
	}
	return nil
}

// ============================================================
// PersonIdentityStore
// ============================================================

type PersonIdentity struct {
	ID              uuid.UUID
	Provider        string
	ProviderSubject string
	PersonID        uuid.UUID
	Email           string
	EmailVerified   bool
	LastSeenAt      *time.Time
}

type PersonIdentityStore struct {
	Pool *pgxpool.Pool
}

// LookupBySubject returns the identity matching (provider, subject),
// or ErrIdentityNotLinked if none exists. The lookup ignores
// redacted_at, which is treated as "this identity is permanently
// gone" — denied login.
func (p *PersonIdentityStore) LookupBySubject(
	ctx context.Context, provider, subject string,
) (PersonIdentity, error) {
	var pi PersonIdentity
	err := p.Pool.QueryRow(ctx, `
		SELECT id, provider, provider_subject, person_id, email, email_verified, last_seen_at
		FROM person_identities
		WHERE provider = $1 AND provider_subject = $2 AND redacted_at IS NULL`,
		provider, subject,
	).Scan(&pi.ID, &pi.Provider, &pi.ProviderSubject, &pi.PersonID,
		&pi.Email, &pi.EmailVerified, &pi.LastSeenAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return PersonIdentity{}, ErrIdentityNotLinked
	}
	if err != nil {
		return PersonIdentity{}, fmt.Errorf("lookup identity: %w", err)
	}
	return pi, nil
}

// LinkByEmail tries the one-time "first login" link. Returns the
// person_id if a single people row with this email exists AND that
// person has no existing identity for the provider; otherwise returns
// (uuid.Nil, ErrIdentityNotLinked).
//
// "Has no existing identity for the provider" is the key safety
// check: it prevents an attacker who has access to a victim's email
// claim from displacing the victim's existing Google identity.
func (p *PersonIdentityStore) LinkByEmail(
	ctx context.Context, provider, email string,
) (uuid.UUID, error) {
	var personID uuid.UUID
	err := p.Pool.QueryRow(ctx, `
		SELECT p.id
		FROM people p
		WHERE lower(p.email) = lower($1)
		  AND p.auth_active = true
		  AND p.redacted_at IS NULL
		  AND NOT EXISTS (
		      SELECT 1 FROM person_identities pi
		      WHERE pi.person_id = p.id
		        AND pi.provider = $2
		        AND pi.redacted_at IS NULL
		  )`,
		email, provider,
	).Scan(&personID)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ErrIdentityNotLinked
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("link by email: %w", err)
	}
	return personID, nil
}

// Create inserts a person_identity row. Used after a successful
// link-by-email at first login.
func (p *PersonIdentityStore) Create(
	ctx context.Context, provider, subject string,
	personID uuid.UUID, email string, emailVerified bool,
) (PersonIdentity, error) {
	id := uuid.New()
	now := time.Now().UTC()
	_, err := p.Pool.Exec(ctx, `
		INSERT INTO person_identities
			(id, provider, provider_subject, person_id, email, email_verified, last_seen_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		id, provider, subject, personID, email, emailVerified, now,
	)
	if err != nil {
		return PersonIdentity{}, fmt.Errorf("create identity: %w", err)
	}
	return PersonIdentity{
		ID: id, Provider: provider, ProviderSubject: subject,
		PersonID: personID, Email: email, EmailVerified: emailVerified,
		LastSeenAt: &now,
	}, nil
}

// MarkSeen bumps the last_seen_at and refreshes the email snapshot
// (in case it changed in the provider; we record the latest but
// continue to look up by sub).
func (p *PersonIdentityStore) MarkSeen(
	ctx context.Context, id uuid.UUID, email string, emailVerified bool,
) error {
	_, err := p.Pool.Exec(ctx, `
		UPDATE person_identities
		SET last_seen_at = NOW(), email = $2, email_verified = $3
		WHERE id = $1`,
		id, email, emailVerified,
	)
	if err != nil {
		return fmt.Errorf("mark identity seen: %w", err)
	}
	return nil
}

// ============================================================
// OAuthStateStore
// ============================================================

type OAuthStateStore struct {
	Pool *pgxpool.Pool
}

// Issue stores a new (state, nonce) pair and returns both raw values.
// The state goes in the auth URL + a short-TTL cookie; the nonce goes
// in the auth URL and is later verified against the ID token's nonce
// claim. The DB stores only sha256 of each.
func (o *OAuthStateStore) Issue(
	ctx context.Context, returnTo string, ttl time.Duration,
) (rawState, rawNonce string, err error) {
	rawState, err = randomToken()
	if err != nil {
		return "", "", err
	}
	rawNonce, err = randomToken()
	if err != nil {
		return "", "", err
	}
	_, err = o.Pool.Exec(ctx, `
		INSERT INTO oauth_states (state_hash, nonce_hash, return_to, expires_at)
		VALUES ($1, $2, $3, NOW() + $4::interval)`,
		hashToken(rawState), hashToken(rawNonce), returnTo,
		fmt.Sprintf("%d seconds", int(ttl.Seconds())),
	)
	if err != nil {
		return "", "", fmt.Errorf("issue oauth state: %w", err)
	}
	return rawState, rawNonce, nil
}

// Consume validates the raw state, checks the nonce against the
// stored hash, marks the row used, and returns the return_to value.
// Single-use: re-consuming the same state returns ErrOAuthStateInvalid.
func (o *OAuthStateStore) Consume(
	ctx context.Context, rawState, rawNonce string,
) (returnTo string, err error) {
	if rawState == "" || rawNonce == "" {
		return "", ErrOAuthStateInvalid
	}
	stateHash := hashToken(rawState)
	nonceHash := hashToken(rawNonce)

	// One transaction: SELECT FOR UPDATE the row, validate, mark used.
	tx, err := o.Pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var storedNonce []byte
	var usedAt *time.Time
	var expires time.Time
	err = tx.QueryRow(ctx, `
		SELECT nonce_hash, used_at, expires_at FROM oauth_states
		WHERE state_hash = $1
		FOR UPDATE`,
		stateHash,
	).Scan(&storedNonce, &usedAt, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrOAuthStateInvalid
	}
	if err != nil {
		return "", fmt.Errorf("consume oauth state: %w", err)
	}
	if usedAt != nil {
		return "", ErrOAuthStateInvalid
	}
	if time.Now().UTC().After(expires) {
		return "", ErrOAuthStateInvalid
	}
	if !bytesEqual(storedNonce, nonceHash) {
		return "", ErrOAuthStateInvalid
	}

	if _, err := tx.Exec(ctx,
		`UPDATE oauth_states SET used_at = NOW() WHERE state_hash = $1`,
		stateHash,
	); err != nil {
		return "", fmt.Errorf("mark oauth state used: %w", err)
	}
	if err := tx.QueryRow(ctx,
		`SELECT return_to FROM oauth_states WHERE state_hash = $1`,
		stateHash,
	).Scan(&returnTo); err != nil {
		return "", fmt.Errorf("read return_to: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit oauth state consume: %w", err)
	}
	return returnTo, nil
}

func bytesEqual(a, b []byte) bool {
	return subtle.ConstantTimeCompare(a, b) == 1
}
