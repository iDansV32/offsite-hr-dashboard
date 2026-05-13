package profiles

import (
	"fmt"
	"net/url"
	"strings"
)

// photoURLAllowedHosts is the M4.2 slice C v1 allowlist for
// profile_photo_url. Empty / NULL is the default; non-empty
// values must (a) parse as a URL, (b) use the HTTPS scheme,
// (c) have a host whose registrable suffix matches one of
// the entries below.
//
// Adding a host means editing this constant — no migration
// required (the DB CHECK only enforces the HTTPS shape).
// The list is intentionally small for v1; a future surface
// for a curated managed-upload pipeline (out of scope per
// the M4.2 design body §7) will replace the URL-paste path
// entirely.
//
// Matching is by host SUFFIX so subdomains under an
// allowlisted parent are accepted automatically — e.g.
// "lh3.googleusercontent.com" matches "googleusercontent.com".
// The match is anchored on a leading "." or the full host
// equality so "evilgoogleusercontent.com" does NOT match
// "googleusercontent.com".
var photoURLAllowedHosts = []string{
	"googleusercontent.com",
	"gravatar.com",
	"offsite.com",
}

// validateProfilePhotoURL enforces the A3 binding: empty
// values are accepted; non-empty values must be HTTPS and
// have a host on the allowlist. Returns the canonicalised
// URL string (currently identity; future canonicalisation
// could lowercase the host) and a wrapped ErrInvalidInput
// on rejection.
//
// The DB CHECK on profile_photo_url is the HTTPS-shape
// floor (`'https://%'` LIKE match); this validator is the
// product surface that rejects e.g. "https://evil.com/img"
// with a clean 400 before the DB ever sees it.
func validateProfilePhotoURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		// A3 binding: empty MUST NOT block save. Return ""
		// rather than NULL on the wire; the service stores
		// it as DB NULL via NULLIF.
		return "", nil
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: profile_photo_url is not a valid URL", ErrInvalidInput)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("%w: profile_photo_url must use https:// (A3 binding)", ErrInvalidInput)
	}
	host := strings.ToLower(u.Host)
	if host == "" {
		return "", fmt.Errorf("%w: profile_photo_url has no host", ErrInvalidInput)
	}
	if !hostAllowed(host) {
		return "", fmt.Errorf("%w: profile_photo_url host %q is not on the v1 allowlist", ErrInvalidInput, host)
	}
	return trimmed, nil
}

// hostAllowed is the suffix-match against photoURLAllowedHosts.
// Both `gravatar.com` (exact) and `secure.gravatar.com`
// (subdomain) match; `notgravatar.com` and
// `gravatar.com.evil.example` do NOT.
func hostAllowed(host string) bool {
	for _, allowed := range photoURLAllowedHosts {
		// Strip any port component the caller's URL may have
		// carried (`example.com:8443`).
		if i := strings.IndexByte(host, ':'); i >= 0 {
			host = host[:i]
		}
		if host == allowed {
			return true
		}
		if strings.HasSuffix(host, "."+allowed) {
			return true
		}
	}
	return false
}
