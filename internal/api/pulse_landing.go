package api

import (
	"html"
	"net/http"
	"strings"

	"offsite.com/hr-dashboard/internal/pulse"
)

// pulse_landing.go — M5.1 slice E.
//
// The /pulse/{token} handler resolves the token via the responder
// pool (M3.2a contract, unchanged) and then decides whether the
// signed-in actor (if any) is the invitee, a different person, or
// absent. The token is the security boundary; the session cookie
// is purely a UI nicety here.
//
// Important invariants:
//   * The "wrong account" page must NOT leak the invitee's name.
//     We render the signed-in actor's name only.
//   * POST submit goes through the existing handlePulsePost path
//     and is gated only by token + responder pool — a different
//     signed-in actor cannot submit because the responder pool
//     never reads the session cookie.

// pulseLandingViewerKind enumerates the three render modes.
type pulseLandingViewerKind int

const (
	// pulseLandingAnonymous — no session cookie or unrecognized
	// session. Render the existing public form.
	pulseLandingAnonymous pulseLandingViewerKind = iota
	// pulseLandingInvitee — signed in as the invited contractor.
	// Render the form with a "Posting as <name>" banner.
	pulseLandingInvitee
	// pulseLandingWrongAccount — signed in as a different person.
	// Render the neutral "this link is for a different account"
	// page. The invitee's name is NOT shown.
	pulseLandingWrongAccount
)

// pulseLandingViewer carries the decision the handler made.
// displayName is the SIGNED-IN actor's name (never the invitee's
// when kind == wrongAccount).
type pulseLandingViewer struct {
	kind        pulseLandingViewerKind
	displayName string
}

// pulseLandingViewer inspects the request's session cookie + the
// resolved invitation's subject id and returns the render
// decision.
//
// Note: the session cookie lookup uses the standard
// auth.LookupSessionActor path (same one the apiMux's
// RequireSession middleware uses), but here it's OPTIONAL — a
// missing or invalid cookie falls through to anonymous, NOT to a
// 401. This handler stays public.
func (s *Server) pulseLandingViewer(r *http.Request, resolved pulse.ResolvedInvitation) pulseLandingViewer {
	cookie, err := r.Cookie(s.auth.Cfg.SessionCookieName)
	if err != nil || cookie.Value == "" {
		return pulseLandingViewer{kind: pulseLandingAnonymous}
	}
	actor, err := s.auth.LookupSessionActor(r.Context(), cookie.Value)
	if err != nil {
		// Expired / revoked / unknown — same as anonymous from
		// the contractor surface's perspective.
		return pulseLandingViewer{kind: pulseLandingAnonymous}
	}
	if actor.PersonID == resolved.SubjectPersonID {
		return pulseLandingViewer{kind: pulseLandingInvitee, displayName: actor.DisplayName}
	}
	return pulseLandingViewer{kind: pulseLandingWrongAccount, displayName: actor.DisplayName}
}

// writePulseFormPageWithActor renders the same responder form as
// writePulseFormPage, with a small banner above the form noting
// the signed-in actor. The banner is the ONLY thing that changes
// — every form input, the submit URL, and the question rendering
// are byte-for-byte identical to the unauthenticated render so a
// regression in this path can't accidentally diverge submission
// behaviour.
func writePulseFormPageWithActor(w http.ResponseWriter, rawToken string, r pulse.ResolvedInvitation, actorName string) {
	w.WriteHeader(http.StatusOK)
	var sb strings.Builder
	sb.WriteString(pulseFormHead)
	sb.WriteString(`<main><h1>Pulse check-in</h1>`)
	// Actor banner. Same visual register as the existing intro
	// section but in a smaller, lower-emphasis treatment. Inline
	// styles are allowed by the existing CSP (style-src
	// 'unsafe-inline'); we keep this consistent with the
	// existing pulse render to avoid widening the policy.
	sb.WriteString(`<p class="actor-banner" style="font-size:0.85em;color:#666;margin:8px 0 18px;">Posting as <strong>` +
		html.EscapeString(actorName) + `</strong>.</p>`)
	sb.WriteString(`<section class="intro">`)
	sb.WriteString(`<p class="copy">` + html.EscapeString(r.IntroCopy) + `</p>`)
	if r.EventLabel != "" && !r.EventDate.IsZero() {
		sb.WriteString(`<p class="event">Event: ` + html.EscapeString(r.EventLabel) +
			` · ` + html.EscapeString(r.EventDate.Format("2006-01-02")) + `</p>`)
	}
	sb.WriteString(`</section>`)
	sb.WriteString(`<form method="post" action="/pulse/` + html.EscapeString(rawToken) + `">`)
	for _, q := range r.Questions {
		writePulseQuestion(&sb, q)
	}
	sb.WriteString(`<button class="submit" type="submit">Submit</button>`)
	sb.WriteString(`</form>`)
	sb.WriteString(`</main>`)
	sb.WriteString(pulseFormFoot)
	_, _ = w.Write([]byte(sb.String()))
}

// writePulseWrongAccountPage renders the neutral "this link is
// for a different account" page. Deliberately does NOT include
// the invitee's name (we don't want to leak it to a random
// signed-in user).
//
// The body offers two actions: sign out + return to dashboard.
// Both link out of this surface; neither hits the responder pool.
func writePulseWrongAccountPage(w http.ResponseWriter, actorName string) {
	w.WriteHeader(http.StatusOK)
	body := `<!doctype html><html lang="en"><head>
<meta charset="utf-8">
<title>Pulse</title>
<style>
body{font-family:system-ui,-apple-system,sans-serif;max-width:520px;margin:80px auto;padding:0 24px;color:#333;line-height:1.5}
h1{font-size:1.4em;margin-bottom:0.5em}
p{margin:0.6em 0}
.actions{margin-top:24px;display:flex;gap:12px}
form{display:inline}
button,a.btn{font-size:14px;border:1px solid #cdd;background:#f7f8fa;padding:8px 14px;border-radius:8px;cursor:pointer;text-decoration:none;color:#333}
button:hover,a.btn:hover{background:#eef0f4}
</style>
</head><body>
<h1>This link is for a different account.</h1>
<p>You're signed in as <strong>` + html.EscapeString(actorName) + `</strong>. This pulse invitation was issued to someone else, so we can't submit it under your sign-in.</p>
<p>If you should be reading this pulse, sign out first and then open the link again.</p>
<div class="actions">
<form method="post" action="/auth/logout"><button type="submit">Sign out</button></form>
<a class="btn" href="/dashboard">Continue as ` + html.EscapeString(firstName(actorName)) + `</a>
</div>
</body></html>`
	_, _ = w.Write([]byte(body))
}

// firstName extracts the first whitespace-separated token of a
// display name for the "Continue as ..." affordance. Empty input
// yields "you" to avoid an ugly "Continue as".
func firstName(full string) string {
	full = strings.TrimSpace(full)
	if full == "" {
		return "you"
	}
	parts := strings.Fields(full)
	if len(parts) == 0 {
		return "you"
	}
	return parts[0]
}

