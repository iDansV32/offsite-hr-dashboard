package invites

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

// rawTokenByteLen is the random payload size for an invite token.
// 32 bytes = 256 bits, encoded as URL-safe base64 = 43 chars
// without padding. Mirrors the pulse token shape exactly so the
// /invite/{token} path-redaction scrubber uses the same pattern
// (last-segment redaction matches both surfaces).
const rawTokenByteLen = 32

// errInvalidToken is the internal sentinel returned when a
// supplied token fails shape, hash, or state checks. Callers map
// every reason to the same neutral "invalid invite" surface.
var errInvalidToken = errors.New("invites: invalid or expired token")

// newRawToken generates a single-use 256-bit token. Returns the
// raw URL-safe string AND its sha256 digest. The raw string lives
// only in the outbound email body; the digest lands in
// account_invites.token_hash.
func newRawToken() (raw string, digest []byte, err error) {
	buf := make([]byte, rawTokenByteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", nil, err
	}
	raw = base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(raw))
	return raw, sum[:], nil
}

// hashSupplied digests an incoming token from the
// /invite/{token} URL. Refuses anything that isn't well-shaped
// URL-safe base64 of the expected length, returning the same
// errInvalidToken for every shape failure so the surface has no
// oracle.
func hashSupplied(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errInvalidToken
	}
	if len(raw) != base64.RawURLEncoding.EncodedLen(rawTokenByteLen) {
		return nil, errInvalidToken
	}
	if _, err := base64.RawURLEncoding.DecodeString(raw); err != nil {
		return nil, errInvalidToken
	}
	sum := sha256.Sum256([]byte(raw))
	return sum[:], nil
}
