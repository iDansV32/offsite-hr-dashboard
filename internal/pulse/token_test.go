package pulse

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"testing"
)

// TestNewRawToken_LengthAndDigest: every generated token is 43 chars
// (URL-safe base64 of 32 bytes) and its digest is sha256 of the raw
// string. The digest is what lives in pulse_invitations.token_hash;
// equality is the resolution mechanism.
func TestNewRawToken_LengthAndDigest(t *testing.T) {
	raw, digest, err := newRawToken()
	if err != nil {
		t.Fatalf("newRawToken: %v", err)
	}
	if len(raw) != 43 {
		t.Errorf("len(raw): got %d, want 43", len(raw))
	}
	if len(digest) != sha256.Size {
		t.Errorf("len(digest): got %d, want %d", len(digest), sha256.Size)
	}
	expected := sha256.Sum256([]byte(raw))
	if !bytes.Equal(digest, expected[:]) {
		t.Error("digest is not sha256(raw)")
	}
}

// TestHashSupplied_HappyPath: feeding the same raw string back to
// hashSupplied yields the same digest as newRawToken returned.
// (Confirms the responder path can round-trip without re-deriving.)
func TestHashSupplied_HappyPath(t *testing.T) {
	raw, want, err := newRawToken()
	if err != nil {
		t.Fatalf("newRawToken: %v", err)
	}
	got, err := hashSupplied(raw)
	if err != nil {
		t.Fatalf("hashSupplied: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Error("hashSupplied returned a different digest than newRawToken")
	}
}

// TestHashSupplied_RejectsBadShape: every malformed input returns
// errInvalidToken WITHOUT distinguishing the reason — the uniform
// invalid-link behavior is at the service boundary; this helper is
// the floor.
func TestHashSupplied_RejectsBadShape(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"empty", ""},
		{"whitespace", "   "},
		{"too short", "abc"},
		{"too long", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
		// Right length, wrong alphabet (contains '+' which is not URL-safe):
		{"std b64 charset", "+AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="[:43]},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := hashSupplied(tc.in)
			if !errors.Is(err, errInvalidToken) {
				t.Errorf("got err=%v, want errInvalidToken", err)
			}
		})
	}
}

// TestConstantTimeEqualBytes: sanity check the wrapper.
func TestConstantTimeEqualBytes(t *testing.T) {
	a := []byte{1, 2, 3}
	b := []byte{1, 2, 3}
	c := []byte{1, 2, 4}
	if !constantTimeEqualBytes(a, b) {
		t.Error("identical slices should compare equal")
	}
	if constantTimeEqualBytes(a, c) {
		t.Error("different slices should not compare equal")
	}
	if constantTimeEqualBytes(a, []byte{1, 2}) {
		t.Error("different lengths should not compare equal")
	}
}
