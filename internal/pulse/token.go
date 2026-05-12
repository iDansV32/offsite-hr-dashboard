package pulse

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strings"
)

// rawTokenByteLen is the random payload size for an invitation token.
// 32 bytes = 256 bits, encoded as URL-safe base64 = 43 chars without
// padding. URL-safe base64 (RFC 4648 §5) avoids '+' / '/' / '=' so the
// token is path-safe and never accidentally URL-encoded.
const rawTokenByteLen = 32

// errInvalidToken is the internal sentinel returned when a supplied
// token fails shape, hash, or state checks. Callers (the responder
// service) map every reason to the same uniform "invalid or expired"
// outcome so the contractor surface has no oracle for which token
// shape failed.
var errInvalidToken = errors.New("pulse: invalid or expired token")

// newRawToken generates a single-use 256-bit token. Returns the raw
// URL-safe string AND its sha256 digest. The raw string is dispatched
// once to the contractor (via Mailer); the digest is what lives in
// pulse_invitations.token_hash. The raw string never re-enters the
// system after dispatch.
//
// Errors propagate from crypto/rand only — a non-nil error here means
// the underlying entropy source failed, which is a deploy-environment
// problem and not a recoverable application state.
func newRawToken() (raw string, digest []byte, err error) {
	buf := make([]byte, rawTokenByteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", nil, err
	}
	raw = base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(raw))
	return raw, sum[:], nil
}

// hashSupplied digests an incoming token from the contractor URL so
// the service can compare against the stored token_hash. We do NOT
// strip query strings or attempt to parse leading slashes here —
// callers pass the raw URL path segment, which IS the token. Any
// invalid shape (empty, non-base64, wrong length) maps to the same
// errInvalidToken so timing + response shape are stable across reasons.
func hashSupplied(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errInvalidToken
	}
	// Validate the shape: URL-safe base64, 43 chars (32 bytes raw).
	// We don't depend on the decoded bytes for anything (we hash the
	// string verbatim), but we want to reject pathologically long /
	// short / wrong-alphabet inputs before doing the hash. This keeps
	// the hash + compare path constant-time over well-shaped inputs;
	// it does NOT defend against timing attacks across shape vs
	// content (Postgres is the comparison surface, and that lookup
	// is bytea-equal — constant-time in pg internals).
	if len(raw) != base64.RawURLEncoding.EncodedLen(rawTokenByteLen) {
		return nil, errInvalidToken
	}
	if _, err := base64.RawURLEncoding.DecodeString(raw); err != nil {
		return nil, errInvalidToken
	}
	sum := sha256.Sum256([]byte(raw))
	return sum[:], nil
}

// constantTimeEqualBytes wraps subtle.ConstantTimeCompare with the
// length check folded in (the wrapped function returns 0 if lengths
// differ — same result, but documenting intent at the call site).
// Used by tests; the live token-resolve path does the bytea = bytea
// comparison in Postgres directly, which is itself constant-time at
// the storage layer.
func constantTimeEqualBytes(a, b []byte) bool {
	return subtle.ConstantTimeCompare(a, b) == 1
}
