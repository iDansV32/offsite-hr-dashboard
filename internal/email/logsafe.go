package email

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// LogSafeAddress renders an email address for log lines: the local
// part is replaced with the first 8 hex chars of its SHA-256, the
// domain stays verbatim ("madison@offsite.com" → "8c6f0a1b@offsite.com").
// Delivery logs must never carry the full recipient address (SEC-005);
// the canonical address lives only in the email_deliveries row, where
// reads are access-controlled. The digest is stable, so one recipient's
// deliveries still correlate across log lines, and the visible domain
// keeps provider-side triage (bounces, greylisting) workable.
//
// Input without an "@" is hashed whole; empty input stays empty.
func LogSafeAddress(addr string) string {
	if addr == "" {
		return ""
	}
	at := strings.LastIndex(addr, "@")
	if at < 0 {
		return hashPrefix(addr)
	}
	return hashPrefix(addr[:at]) + addr[at:]
}

func hashPrefix(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}
