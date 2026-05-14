package invites

import (
	"fmt"
	"strings"
	"time"
)

// renderEmail builds the plain-text body for an account invite.
// The mailer (email.Mailer) is responsible for the wire form; the
// body it receives is exactly what the recipient sees.
//
// Deliberate choices:
//   * No HTML body. Plain text is enough for v1 and avoids the
//     usual list of multipart / link-preview / tracking-pixel
//     concerns.
//   * The raw invite URL appears once, at the end, on its own
//     line. The recipient gets the only copy; the row digest is
//     what the DB stores.
//   * Inviter's personal message (when supplied) is sandboxed by
//     surrounding "---" markers so an attacker can't shape the
//     email's structural copy with their message text.
//   * Expiry is rendered in UTC RFC 1123 to keep the dev preview
//     identical to the wire form.
//
// firstName extraction matches the pulse ConsoleMailer pattern so
// the two surfaces feel consistent.
func renderEmail(inviteeDisplay, inviterName, role, inviterMessage, inviteURL string, expiresAt time.Time) (subject, body string) {
	subject = fmt.Sprintf("You're invited to the Offsite HR Coaching Dashboard (%s)", role)
	greeting := firstName(inviteeDisplay)

	var b strings.Builder
	fmt.Fprintf(&b, "Hi %s,\n\n", greeting)
	fmt.Fprintf(&b, "%s has invited you to join the Offsite HR Coaching Dashboard as a %s.\n",
		inviterName, role)
	b.WriteString("\n")

	msg := strings.TrimSpace(inviterMessage)
	if msg != "" {
		b.WriteString("Note from your inviter:\n")
		b.WriteString("---\n")
		b.WriteString(msg)
		b.WriteString("\n---\n\n")
	}

	b.WriteString("Click the link below to sign in with your @offsite.com Google account. The link is single-use and will expire.\n\n")
	fmt.Fprintf(&b, "Accept your invitation: %s\n", inviteURL)
	fmt.Fprintf(&b, "This link expires on %s.\n", expiresAt.UTC().Format(time.RFC1123))
	b.WriteString("\nIf you didn't expect this email, you can ignore it.\n")

	return subject, b.String()
}

// firstName trims leading/trailing whitespace and returns the
// first word. Falls back to "there" when display name is empty —
// matches the pulse ConsoleMailer's renderer for visual parity.
func firstName(full string) string {
	full = strings.TrimSpace(full)
	if full == "" {
		return "there"
	}
	parts := strings.Fields(full)
	if len(parts) == 0 {
		return "there"
	}
	return parts[0]
}
