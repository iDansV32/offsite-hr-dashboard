package invites

import "crypto/sha256"

// sha256Sum is a tiny helper so call sites don't have to convert
// the [32]byte array result into a slice. Mirrors the same pattern
// used in internal/pulse and internal/email.
func sha256Sum(b []byte) []byte {
	s := sha256.Sum256(b)
	return s[:]
}
