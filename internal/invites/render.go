package invites

import (
	"fmt"
	"strings"
	"time"

	"offsite.com/hr-dashboard/internal/email"
)

// renderEmail builds the plain-text fallback and branded HTML body
// for an account invite. The HTML card mirrors the prototype in
// Invitation Email.html; the plain body remains the accessibility
// and client-fallback surface.
//
// Deliberate choices:
//   - No images, external stylesheets, or tracking pixels.
//   - The raw invite URL appears only in the recipient-facing
//     bodies. The row digest is what the DB stores.
//   - Inviter's personal message (when supplied) is sandboxed by
//     surrounding "---" markers so an attacker can't shape the
//     email's structural copy with their message text.
//   - Expiry is rendered in UTC RFC 1123 to keep the dev preview
//     identical to the wire form.
//
// firstName extraction matches the pulse ConsoleMailer pattern so
// the two surfaces feel consistent.
func renderEmail(inviteeDisplay, inviterName, role, inviterMessage, inviteURL string, expiresAt time.Time) (subject, plainBody, htmlBody string) {
	subject = "You're invited to join Offsite HR"
	greeting := firstName(inviteeDisplay)
	inviterName = strings.TrimSpace(inviterName)
	if inviterName == "" {
		inviterName = "Offsite"
	}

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

	paragraphs := []string{
		fmt.Sprintf("Click the button below and sign in with your @offsite.com Google account. The link is single-use and expires on %s. Once you've signed in, future visits go through the normal sign-in page.", expiresAt.UTC().Format(time.RFC1123)),
	}
	if msg := optionalInviteMessage(inviterMessage); msg != "" {
		paragraphs = append(paragraphs, msg)
	}

	htmlBody = email.RenderBrandedActionHTML(email.BrandedActionEmail{
		Preheader:      fmt.Sprintf("%s invited you to join Offsite HR.", inviterName),
		BrandInitial:   "O",
		BrandName:      "Offsite HR",
		Kicker:         "An invitation",
		Title:          fmt.Sprintf("Hi %s — you've been invited to join Offsite HR.", greeting),
		Lede:           "This is a one-time link that connects your @offsite.com Google account to your new profile. You won't be asked to set a password.",
		SenderInitials: email.Initials(inviterName),
		SenderName:     fmt.Sprintf("%s invited you", inviterName),
		SenderRole:     "Offsite HR Dashboard",
		Paragraphs:     paragraphs,
		CTALabel:       "Accept your invitation",
		CTAURL:         inviteURL,
		ExpiresLabel:   expiresAt.UTC().Format("Mon, 02 Jan 2006 · 15:04 UTC"),
		FallbackLabel:  "If the button doesn't work, paste this URL",
		RowsTitle:      "Once you're in, you'll be able to —",
		Rows: []email.BrandedActionRow{
			{Number: "01", Title: "See your team page", Description: "Your roster, kudos, pulse history, and profile live together in one dashboard."},
			{Number: "02", Title: "Respond to weekly pulses", Description: "A short signed check-in — never anonymous, visible to your lead."},
			{Number: "03", Title: "Edit your bio", Description: "Tell your team what you're working on and how you prefer to be coached."},
		},
		SecurityTitle: "Didn't expect this?",
		SecurityBody:  "You can ignore the email. The link expires on its own, and we'll never ask you for a password or verification code by email.",
		Signoff:       "See you on the other side,",
		SignoffName:   firstName(inviterName),
		FooterBrand:   "Offsite HR",
		FooterBody:    "An internal coaching tool for Offsite teams.",
	})

	return subject, b.String(), htmlBody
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

func optionalInviteMessage(msg string) string {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return ""
	}
	return "Note from your inviter: " + msg
}
