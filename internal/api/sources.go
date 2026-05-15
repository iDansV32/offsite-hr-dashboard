package api

import (
	"errors"
	"html"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/coaching"
)

// handleAttachSource attaches a source to a coaching note. Author-only;
// non-authors get a uniform 404 from the service layer (RLS guards it
// at the DB layer too). Same CSRF + rate-limit chain as every other
// /api/* write.
//
// Body shape (validated server-side):
//
//	{ kind: "link"|"excerpt"|"observation",
//	  label?: string,
//	  url?:   string,    // required for kind=link
//	  body?:  string }   // required for excerpt/observation
func (s *Server) handleAttachSource(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	entryID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	var req attachSourceRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	kind := coaching.SourceKind(req.Kind)
	if kind != coaching.SourceKindLink &&
		kind != coaching.SourceKindExcerpt &&
		kind != coaching.SourceKindObservation {
		writeInvalidInput(w, "kind must be link, excerpt, or observation.")
		return
	}

	res, err := coaching.AttachSource(r.Context(), s.pool, coaching.AttachSourceParams{
		ActorID:         actor.PersonID,
		TimelineEntryID: entryID,
		RequestID:       uuid.New(),
		Kind:            kind,
		Label:           req.Label,
		URL:             req.URL,
		Body:            req.Body,
		EncryptionKey:   s.encryptionKey,
	})
	if err != nil {
		if errors.Is(err, coaching.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		if errors.Is(err, coaching.ErrSourceInvalidKind) {
			writeInvalidInput(w, err.Error())
			return
		}
		writeServerError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, attachSourceResponse{
		ID:   res.SourceID.String(),
		Kind: req.Kind,
	})
}

// handleReadSource serves the source detail panel. Always audited
// via coaching.ReadSource (source_view). Response shape:
//   - kind=link, not redacted: metadata only, NO url (use /open).
//   - excerpt/observation, not redacted: metadata + decrypted body.
//   - redacted: tombstone shape (no body, no url).
//
// Uniform 404 for any deny — including a lead reading a source on
// a note they don't have a grant on. The audit row lands either way
// (allow or deny) inside ReadSource.
func (s *Server) handleReadSource(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	sourceID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	res, err := coaching.ReadSource(r.Context(), s.pool, coaching.ReadSourceRequest{
		ActorID:       actor.PersonID,
		SourceID:      sourceID,
		RequestID:     uuid.New(),
		EncryptionKey: s.encryptionKey,
	})
	if err != nil {
		if errors.Is(err, coaching.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}

	out := sourceDetailResponse{
		ID:         res.ID.String(),
		Kind:       string(res.Kind),
		Label:      res.Label,
		AuthorName: res.AuthorName,
		CreatedAt:  formatTime(res.CreatedAt),
		Redacted:   res.Redacted,
	}
	if res.Redacted {
		if !res.RedactedAt.IsZero() {
			out.RedactedAt = formatTime(res.RedactedAt)
		}
		out.RedactedByName = res.RedactedByName
		out.RedactedReason = res.RedactedReason
	} else if res.Kind == coaching.SourceKindExcerpt || res.Kind == coaching.SourceKindObservation {
		out.Body = res.Body
	}
	// For link kind we deliberately do NOT include res.URL on this
	// endpoint. The /open path is the only way to reach the URL,
	// and it audits + 302s in one motion so the URL never lands in
	// a cached JSON response.
	writeJSON(w, http.StatusOK, out)
}

// handleRedactSource is the unilateral policy_owner redaction
// surface. CSRF + rate-limit inherit from the /api/* chain;
// role check + auth-active + already-redacted guard live inside
// coaching.RedactSource. Audit row lands as record_type='source'
// with outcome='redacted'.
//
// Lead, contractor, and "source already redacted" all collapse to
// a uniform 404 from the service layer — no oracle for the deny
// reason.
func (s *Server) handleRedactSource(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	sourceID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	var req redactSourceRequest
	// PR C: body is optional (empty body means "no reason
	// supplied"). A body that IS present must be valid JSON
	// matching the schema — no silent over-bind.
	if err := decodeJSONOptional(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}

	res, err := coaching.RedactSource(r.Context(), s.pool, coaching.RedactSourceParams{
		ActorID:   actor.PersonID,
		SourceID:  sourceID,
		RequestID: uuid.New(),
		Reason:    req.Reason,
	})
	if err != nil {
		if errors.Is(err, coaching.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	_ = res
	writeJSON(w, http.StatusOK, redactSourceResponse{Outcome: "redacted"})
}

// handleOpenSource is the audited link-open path. Renders an
// internal interstitial HTML page rather than redirecting. The
// page shows the destination, says the open was audited, and
// gives the user an explicit "Continue" anchor with
// rel="noreferrer noopener".
//
// Why an interstitial instead of a 302:
//   - Makes the external navigation explicit. The user sees what
//     they're about to open before the browser follows the link.
//   - The Continue anchor's rel="noreferrer noopener" is enforced
//     server-side rather than relying on Referrer-Policy header
//     interpretation across browser quirks.
//   - On the 302 path some browsers cache the redirect even with
//     Cache-Control: no-store; the interstitial replaces the
//     cached-redirect surface entirely.
//
// Auth + audit fire BEFORE the page renders. Unauthorized actors,
// redacted links, non-link sources, and unsupported URL schemes
// all collapse to a uniform 404 — the URL never appears in any
// response that isn't an authorized allow.
func (s *Server) handleOpenSource(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	sourceID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	res, err := coaching.ReadSource(r.Context(), s.pool, coaching.ReadSourceRequest{
		ActorID:       actor.PersonID,
		SourceID:      sourceID,
		RequestID:     uuid.New(),
		EncryptionKey: s.encryptionKey,
	})
	if err != nil {
		if errors.Is(err, coaching.ErrUniformNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}
	if res.Kind != coaching.SourceKindLink {
		// /open is link-only. Don't reveal that the source exists in
		// a different kind — uniform 404.
		writeNotFound(w)
		return
	}
	if res.Redacted {
		// Redacted link tombstone — never expose the (still-stored)
		// URL. Uniform 404 matches every other deny shape.
		writeNotFound(w)
		return
	}
	if res.URL == "" {
		// Shouldn't happen for allow + link + not-redacted, but
		// fail closed.
		writeNotFound(w)
		return
	}
	// Validate the URL scheme. The DB column is opaque text; defence-
	// in-depth against an attached source whose URL was set to
	// something like javascript: or data:. http(s) only at the open
	// boundary. Future hardening: enforce the same check at attach
	// time.
	parsed, perr := url.Parse(res.URL)
	if perr != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		writeNotFound(w)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	// X-Frame-Options to stop a malicious embedding page from wrapping
	// the interstitial in an iframe and harvesting clicks (clickjacking
	// the Continue button into navigation under attacker chrome).
	w.Header().Set("X-Frame-Options", "DENY")

	writeOpenInterstitial(w, res.Label, parsed)
}

// writeOpenInterstitial renders the audited-open page. All inserted
// values are HTML-escaped; the URL is also URL-encoded by net/url
// when we built `parsed.String()`. The Continue anchor carries
// rel="noreferrer noopener" — the strongest combination short of
// the user disabling JavaScript: the destination won't receive a
// Referer header, and it won't have window.opener access back to
// this tab.
func writeOpenInterstitial(w http.ResponseWriter, label string, parsed *url.URL) {
	dest := parsed.String()
	displayLabel := label
	if displayLabel == "" {
		displayLabel = "(no label)"
	}
	// strings.NewReplacer rather than fmt.Sprintf because the
	// template contains CSS with `%` characters that fmt would
	// misinterpret as format verbs. Every replacement value is
	// HTML-escaped at construction; the template's `{{...}}`
	// placeholders carry no user input themselves.
	r := strings.NewReplacer(
		"{{LABEL}}", html.EscapeString(displayLabel),
		"{{HOST}}", html.EscapeString(parsed.Host),
		"{{URL}}", html.EscapeString(dest),
		"{{HREF}}", html.EscapeString(dest),
	)
	_, _ = w.Write([]byte(r.Replace(openInterstitialHTML)))
}

// openInterstitialHTML is intentionally inlined rather than embedded
// from a file. It is small enough to read inline, has no client-side
// JS, and pulls only the inline styles it needs. Anything fancier
// (CSS file inclusion, JS bundle) would create new audit surfaces.
const openInterstitialHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>External source · HR Coaching Record</title>
<style>
:root {
  --cream: #f6efe2; --cream-soft: #fbf6ec;
  --ink: #1f1d18; --ink-soft: #4a463d; --ink-muted: #756e60;
  --clay: #b89a76; --clay-line: #c4b094;
  --coral: #cc5b46;
  --serif: "Iowan Old Style", "Constantia", "Georgia", serif;
  --sans: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif;
  --mono: ui-monospace, "SF Mono", Menlo, Consolas, monospace;
}
* { box-sizing: border-box; }
html, body { margin: 0; padding: 0; background: var(--cream); color: var(--ink); font-family: var(--sans); }
body { min-height: 100vh; display: flex; align-items: center; justify-content: center; padding: 32px 16px; }
main { width: 100%; max-width: 520px; background: var(--cream-soft);
       border: 1px solid var(--clay-line); border-radius: 8px;
       padding: 28px 32px; box-shadow: 0 1px 0 rgba(31, 29, 24, 0.08); }
h1 { margin: 0 0 8px; font-family: var(--serif); font-weight: 500; font-size: 22px; }
p.copy { margin: 0 0 18px; color: var(--ink-soft); line-height: 1.5; }
dl { display: grid; grid-template-columns: max-content 1fr; gap: 6px 14px;
     margin: 0 0 18px; font-size: 14px; }
dt { color: var(--ink-muted); }
dd { margin: 0; color: var(--ink); word-break: break-all; }
dd.url { font-family: var(--mono); font-size: 13px; }
.audited { font-size: 13px; color: var(--ink-muted);
           padding: 10px 12px; border-radius: 4px;
           background: var(--cream); border: 1px solid var(--clay-line);
           margin: 0 0 18px; }
.actions { display: flex; justify-content: flex-end; gap: 10px; }
a.continue { display: inline-block; padding: 10px 18px;
             font-family: var(--sans); font-size: 15px; font-weight: 500;
             text-decoration: none; color: #fff;
             background: var(--coral); border: 1px solid var(--coral);
             border-radius: 6px; }
a.continue:hover { background: #b94f3a; }
.hint { font-size: 12px; color: var(--ink-muted); margin: 14px 0 0; }
</style>
</head>
<body>
<main>
<h1>External source</h1>
<p class="copy">You're about to open an external link attached to a coaching note. The open has been recorded.</p>
<dl>
<dt>Label</dt><dd>{{LABEL}}</dd>
<dt>Host</dt><dd>{{HOST}}</dd>
<dt>URL</dt><dd class="url">{{URL}}</dd>
</dl>
<p class="audited">This open has been recorded in the audit log.</p>
<div class="actions">
<a class="continue" href="{{HREF}}" rel="noreferrer noopener">Continue to external source</a>
</div>
<p class="hint">Close this tab to cancel.</p>
</main>
</body>
</html>`
