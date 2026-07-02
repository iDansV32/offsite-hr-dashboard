package api

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/pulse"
)

//lint:file-ignore ST1005 The capitalized, punctuated error strings in this
// file are user-facing form-validation copy, rendered verbatim on the public
// pulse page. They are sentences by design; do not lowercase them.

// ----------------------------------------------------------------------------
// JSON request / response shapes
// ----------------------------------------------------------------------------
//
// Amendment 4 (descriptive metrics only): the metricsResponse field
// list below is exhaustive. Adding a HealthScore / SentimentLabel /
// RiskTag / PerformanceLabel field here violates the M3.2 design and
// is caught by TestPulseMetrics_DescriptiveOnly (the tripwire).

type createPulseRequest struct {
	ContractorID string `json:"contractorId"`
	TemplateID   string `json:"templateId"`
	EventLabel   string `json:"eventLabel,omitempty"`
	// Date the event occurred. ISO-8601 date (YYYY-MM-DD); required
	// when the template's cadence is event_based.
	EventDate string `json:"eventDate,omitempty"`
}

type createPulseResponse struct {
	ID        string `json:"id"`
	Cadence   string `json:"cadence"`
	ExpiresAt string `json:"expiresAt"`
	// PreviewURL is populated only when pulsePreviewURLAllowed()
	// returns true (non-production AND ConsoleMailer wired).
	// Production deploys NEVER receive it; production callers must
	// use the configured Mailer's delivery channel instead.
	PreviewURL string `json:"previewUrl,omitempty"`
}

type pulseInvitationJSON struct {
	ID           string                   `json:"id"`
	ContractorID string                   `json:"contractorId"`
	LeadID       string                   `json:"leadId"`
	TemplateID   string                   `json:"templateId"`
	Cadence      string                   `json:"cadence"`
	EventLabel   string                   `json:"eventLabel,omitempty"`
	EventDate    string                   `json:"eventDate,omitempty"`
	SentAt       string                   `json:"sentAt"`
	ExpiresAt    string                   `json:"expiresAt"`
	RespondedAt  *string                  `json:"respondedAt,omitempty"`
	Status       string                   `json:"status"`
	TemplateName string                   `json:"templateName"`
	Redacted     bool                     `json:"redacted"`
	Answers      []pulseAnswerSummaryJSON `json:"answers"`
}

type pulseAnswerSummaryJSON struct {
	ID             string `json:"id"`
	QuestionID     string `json:"questionId"`
	QuestionPrompt string `json:"questionPrompt"`
	QuestionKind   string `json:"questionKind"`
	IntValue       *int   `json:"intValue,omitempty"`
	BoolValue      *bool  `json:"boolValue,omitempty"`
	HasFreeText    bool   `json:"hasFreeText"`
	SubmittedAt    string `json:"submittedAt"`
	Redacted       bool   `json:"redacted"`
}

type listPulseInvitationsResponse struct {
	Invitations []pulseInvitationJSON `json:"invitations"`
}

type metricsResponse struct {
	// LatestAverageRating: descriptive — mean of the most recent
	// responded invitation's likert answers. Never labeled
	// "good"/"bad"/"healthy". Pointer so absent ≠ "0".
	LatestAverageRating *float64                 `json:"latestAverageRating,omitempty"`
	ResponseRate        responseRateJSON         `json:"responseRate"`
	TrendSeries         []trendPointJSON         `json:"trendSeries"`
	LatestFreeText      []freeTextEntryJSON      `json:"latestFreeText"`
	EventFeedback       []eventFeedbackEntryJSON `json:"eventFeedback"`
}

type responseRateJSON struct {
	Responded  int `json:"responded"`
	Sent       int `json:"sent"`
	WindowDays int `json:"windowDays"`
}

type trendPointJSON struct {
	InvitationID  string  `json:"invitationId"`
	SubmittedAt   string  `json:"submittedAt"`
	AverageRating float64 `json:"averageRating"`
}

type freeTextEntryJSON struct {
	AnswerID       string `json:"answerId"`
	QuestionPrompt string `json:"questionPrompt"`
	Body           string `json:"body"`
	SubmittedAt    string `json:"submittedAt"`
}

type eventFeedbackEntryJSON struct {
	InvitationID string              `json:"invitationId"`
	EventLabel   string              `json:"eventLabel"`
	EventDate    string              `json:"eventDate"`
	SubmittedAt  string              `json:"submittedAt"`
	FreeText     []freeTextEntryJSON `json:"freeText"`
}

type pulseFreeTextResponse struct {
	ID             string `json:"id"`
	QuestionPrompt string `json:"questionPrompt"`
	Body           string `json:"body"`
	SubmittedAt    string `json:"submittedAt"`
}

// ----------------------------------------------------------------------------
// Lead-side handlers (authenticated)
// ----------------------------------------------------------------------------

// handleCreatePulse — POST /api/pulse/invitations
//
// Lead creates a single-use pulse invitation for an assigned
// contractor. The service hashes the token, persists the row, and
// hands the raw URL off to the configured Mailer. The response
// includes PreviewURL only when pulsePreviewURLAllowed() — i.e.,
// non-production AND ConsoleMailer wired. Production deploys never
// see PreviewURL even with a misconfigured Mailer.
func (s *Server) handleCreatePulse(w http.ResponseWriter, r *http.Request) {
	if s.pulseInvite == nil {
		writeServerError(w, errors.New("pulse: invite service not configured"))
		return
	}
	actor, _ := actorFromContext(r.Context())

	var req createPulseRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	contractorID, err := uuid.Parse(strings.TrimSpace(req.ContractorID))
	if err != nil {
		writeInvalidInput(w, "contractorId must be a UUID.")
		return
	}
	templateID, err := uuid.Parse(strings.TrimSpace(req.TemplateID))
	if err != nil {
		writeInvalidInput(w, "templateId must be a UUID.")
		return
	}

	in := pulse.CreateInvitationInput{
		ContractorID: contractorID,
		TemplateID:   templateID,
		EventLabel:   strings.TrimSpace(req.EventLabel),
	}
	if strings.TrimSpace(req.EventDate) != "" {
		parsed, err := time.Parse("2006-01-02", strings.TrimSpace(req.EventDate))
		if err != nil {
			writeInvalidInput(w, "eventDate must be YYYY-MM-DD.")
			return
		}
		in.EventDate = parsed
	}

	// Toggle the invite service's preview gate per the runtime
	// production check. The service field is mutated in place so we
	// don't need a per-call argument.
	s.pulseInvite.AllowPreviewURL = s.pulsePreviewURLAllowed()

	res, err := s.pulseInvite.CreateInvitation(r.Context(), actor.PersonID, in)
	if err != nil {
		switch {
		case errors.Is(err, pulse.ErrNotAssignedContractor):
			// Uniform 404 — never reveal that the contractor exists
			// in some OTHER lead's roster.
			writeNotFound(w)
			return
		case errors.Is(err, pulse.ErrInvalidInvitationInput):
			writeInvalidInput(w, strings.TrimPrefix(err.Error(), "pulse: invalid invitation input: "))
			return
		default:
			writeServerError(w, err)
			return
		}
	}

	out := createPulseResponse{
		ID:        res.Invitation.ID.String(),
		Cadence:   string(res.Invitation.Cadence),
		ExpiresAt: res.Invitation.ExpiresAt.UTC().Format(time.RFC3339),
	}
	// PreviewURL is set only when the runtime gate AND the service
	// gate (which mirrors the Mailer's AllowsPreviewURL) both
	// permit. Defensive double-check at the handler boundary too,
	// so any future regression in the service still fails closed
	// here.
	if s.pulsePreviewURLAllowed() && res.PreviewURL != "" {
		out.PreviewURL = res.PreviewURL
		// Audit-log the preview surfacing so an operator can spot a
		// misconfiguration (preview returned to a lead that was
		// supposed to see only "email sent").
		slog.Info("pulse_invitation_preview_url_returned",
			"actor_id", actor.PersonID.String(),
			"invitation_id", res.Invitation.ID.String(),
			"env", s.env,
		)
	}
	writeJSON(w, http.StatusCreated, out)
}

// handlePulseMetrics — GET /api/contractors/{id}/pulse
//
// Descriptive-only metrics view per Amendment 4. No per-row audit
// (this is a list/aggregate surface; per-content reads are audited
// via handleReadPulseFreeText). Body decryptions inside LoadMetrics
// DO go through audit.ReadRecord, one row pair per body.
func (s *Server) handlePulseMetrics(w http.ResponseWriter, r *http.Request) {
	if s.pulseRead == nil {
		writeServerError(w, errors.New("pulse: read service not configured"))
		return
	}
	actor, _ := actorFromContext(r.Context())
	contractorID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	m, err := s.pulseRead.LoadMetrics(r.Context(), actor.PersonID, contractorID)
	if err != nil {
		writeServerError(w, err)
		return
	}
	out := metricsResponse{
		LatestAverageRating: m.LatestAverageRating,
		ResponseRate: responseRateJSON{
			Responded:  m.ResponseRate.Responded,
			Sent:       m.ResponseRate.Sent,
			WindowDays: m.ResponseRate.WindowDays,
		},
		TrendSeries:    []trendPointJSON{},
		LatestFreeText: []freeTextEntryJSON{},
		EventFeedback:  []eventFeedbackEntryJSON{},
	}
	for _, p := range m.TrendSeries {
		out.TrendSeries = append(out.TrendSeries, trendPointJSON{
			InvitationID:  p.InvitationID.String(),
			SubmittedAt:   formatTime(p.SubmittedAt),
			AverageRating: p.AverageRating,
		})
	}
	for _, e := range m.LatestFreeText {
		out.LatestFreeText = append(out.LatestFreeText, freeTextEntryJSON{
			AnswerID:       e.AnswerID.String(),
			QuestionPrompt: e.QuestionPrompt,
			Body:           e.Body,
			SubmittedAt:    formatTime(e.SubmittedAt),
		})
	}
	for _, ev := range m.EventFeedback {
		entry := eventFeedbackEntryJSON{
			InvitationID: ev.InvitationID.String(),
			EventLabel:   ev.EventLabel,
			EventDate:    ev.EventDate.Format("2006-01-02"),
			SubmittedAt:  formatTime(ev.SubmittedAt),
			FreeText:     []freeTextEntryJSON{},
		}
		for _, f := range ev.FreeText {
			entry.FreeText = append(entry.FreeText, freeTextEntryJSON{
				AnswerID:       f.AnswerID.String(),
				QuestionPrompt: f.QuestionPrompt,
				Body:           f.Body,
				SubmittedAt:    formatTime(f.SubmittedAt),
			})
		}
		out.EventFeedback = append(out.EventFeedback, entry)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleListPulseInvitations — GET /api/contractors/{id}/pulse/invitations
//
// Lead-side list view, ordered most-recent first. No per-row audit
// (metric/list surface).
func (s *Server) handleListPulseInvitations(w http.ResponseWriter, r *http.Request) {
	if s.pulseRead == nil {
		writeServerError(w, errors.New("pulse: read service not configured"))
		return
	}
	actor, _ := actorFromContext(r.Context())
	contractorID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	invs, err := s.pulseRead.ListInvitationsForContractor(r.Context(), actor.PersonID, contractorID)
	if err != nil {
		writeServerError(w, err)
		return
	}

	out := listPulseInvitationsResponse{Invitations: []pulseInvitationJSON{}}
	for _, v := range invs {
		out.Invitations = append(out.Invitations, invitationViewToJSON(v))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleReadPulseFreeText — GET /api/pulse/responses/{id}
//
// Audited single-body decryption (purpose=pulse_view_content,
// record_type='pulse_response'). One audit row pair per call.
// Uniform 404 on any deny.
func (s *Server) handleReadPulseFreeText(w http.ResponseWriter, r *http.Request) {
	if s.pulseRead == nil {
		writeServerError(w, errors.New("pulse: read service not configured"))
		return
	}
	actor, _ := actorFromContext(r.Context())
	responseID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	body, _, err := s.pulseRead.ReadFreeText(r.Context(), actor.PersonID, responseID)
	if err != nil {
		if errors.Is(err, pulse.ErrNotFound) {
			writeNotFound(w)
			return
		}
		writeServerError(w, err)
		return
	}

	// Look up the prompt + submitted_at via a separate non-audited
	// metadata fetch. To keep this simple we just walk the
	// invitation list — but that requires another round-trip. For
	// M3.2a we surface only the body + minimal context; the UI
	// already has the prompt from the list view.
	writeJSON(w, http.StatusOK, pulseFreeTextResponse{
		ID:   responseID.String(),
		Body: body,
	})
}

// invitationViewToJSON projects the service view onto the wire shape.
func invitationViewToJSON(v pulse.InvitationView) pulseInvitationJSON {
	out := pulseInvitationJSON{
		ID:           v.ID.String(),
		ContractorID: v.ContractorID.String(),
		LeadID:       v.LeadID.String(),
		TemplateID:   v.TemplateID.String(),
		Cadence:      string(v.Cadence),
		EventLabel:   v.EventLabel,
		SentAt:       formatTime(v.SentAt),
		ExpiresAt:    formatTime(v.ExpiresAt),
		Status:       string(v.Status),
		TemplateName: v.TemplateName,
		Redacted:     v.Redacted,
		Answers:      []pulseAnswerSummaryJSON{},
	}
	if !v.EventDate.IsZero() {
		out.EventDate = v.EventDate.Format("2006-01-02")
	}
	if v.RespondedAt != nil {
		s := formatTime(*v.RespondedAt)
		out.RespondedAt = &s
	}
	for _, a := range v.Answers {
		out.Answers = append(out.Answers, pulseAnswerSummaryJSON{
			ID:             a.ID.String(),
			QuestionID:     a.QuestionID.String(),
			QuestionPrompt: a.QuestionPrompt,
			QuestionKind:   string(a.QuestionKind),
			IntValue:       a.IntValue,
			BoolValue:      a.BoolValue,
			HasFreeText:    a.HasFreeText,
			SubmittedAt:    formatTime(a.SubmittedAt),
			Redacted:       a.Redacted,
		})
	}
	return out
}

// ----------------------------------------------------------------------------
// Public unauthenticated handler (contractor)
// ----------------------------------------------------------------------------

// handlePulseTokenRoute is the single entrypoint for both GET and
// POST on /pulse/{token}. Method dispatching lives here rather than
// in the mux so the per-IP rate limiter applies to both verbs
// equally and the page-rendering helpers share state.
//
// Security headers (set on every response — allow or deny):
//   - Cache-Control: no-store       — pages with tokens never cached
//   - Referrer-Policy: no-referrer  — outbound links don't carry it
//   - X-Frame-Options: DENY         — no clickjacking the form
//   - Content-Security-Policy       — no inline JS, no external loads
//
// The token segment is r.PathValue("token"); r.URL.Path also contains
// it, but the request-log middleware redacts it via
// auth.RedactSensitivePath so structured logs never see the raw value.
func (s *Server) handlePulseTokenRoute(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy",
		"default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	if s.pulseRespond == nil {
		// Service-unavailable shape; same uniform copy as invalid
		// token so a misconfigured deploy doesn't surface internal
		// state to contractors.
		writePulseInvalidPage(w, http.StatusServiceUnavailable)
		return
	}
	rawToken := r.PathValue("token")
	if strings.TrimSpace(rawToken) == "" {
		writePulseInvalidPage(w, http.StatusNotFound)
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.handlePulseGet(w, r, rawToken)
	case http.MethodPost:
		s.handlePulsePost(w, r, rawToken)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handlePulseGet(w http.ResponseWriter, r *http.Request, rawToken string) {
	resolved, err := s.pulseRespond.ResolveToken(r.Context(), rawToken)
	if err != nil {
		// Every reason collapses to the same uniform copy; we don't
		// distinguish unknown / expired / consumed / redacted.
		writePulseInvalidPage(w, http.StatusOK)
		return
	}

	// M5.1 slice E — authenticated landing polish. The token is
	// still authoritative for what the responder pool will accept;
	// the session cookie only affects the rendered HTML. Three
	// branches, mirroring design §7.5:
	//
	//   * Signed in as the invitee: render the form with a small
	//     actor banner ("Posting as <name>"). Submit path is
	//     unchanged.
	//   * Signed in as a different person: render a neutral
	//     "this link is for a different account" page WITHOUT
	//     leaking the invitee's name. Provide sign-out + dashboard
	//     options.
	//   * Not signed in: existing public form. (No change.)
	switch viewer := s.pulseLandingViewer(r, resolved); viewer.kind {
	case pulseLandingInvitee:
		writePulseFormPageWithActor(w, rawToken, resolved, viewer.displayName)
	case pulseLandingWrongAccount:
		writePulseWrongAccountPage(w, viewer.displayName)
	default:
		writePulseFormPage(w, rawToken, resolved)
	}
}

func (s *Server) handlePulsePost(w http.ResponseWriter, r *http.Request, rawToken string) {
	// Resolve once to render answers / questions context (and
	// catch invalid-token before parsing). The actual single-use
	// consumption happens inside Submit; the GET-then-POST race
	// is OK because Submit uses SELECT FOR UPDATE NOWAIT and
	// validates against pre-submit state.
	resolved, err := s.pulseRespond.ResolveToken(r.Context(), rawToken)
	if err != nil {
		writePulseInvalidPage(w, http.StatusOK)
		return
	}

	if err := r.ParseForm(); err != nil {
		writePulseFormError(w, rawToken, resolved, "We couldn't read your submission. Please try again.")
		return
	}

	answers, parseErr := parsePulseAnswers(r, resolved.Questions)
	if parseErr != nil {
		writePulseFormError(w, rawToken, resolved, parseErr.Error())
		return
	}

	if _, err := s.pulseRespond.Submit(r.Context(), rawToken, answers); err != nil {
		if errors.Is(err, pulse.ErrInvalidToken) {
			writePulseInvalidPage(w, http.StatusOK)
			return
		}
		if errors.Is(err, pulse.ErrAnswerMismatch) {
			writePulseFormError(w, rawToken, resolved, "One of your answers didn't match the question. Please review and resubmit.")
			return
		}
		// Generic failure: render the form with a neutral error.
		// We do NOT call writeServerError here because that emits
		// JSON; this surface is HTML.
		slog.Error("pulse: submit failed", "err", err)
		writePulseFormError(w, rawToken, resolved, "Something went wrong. Please try again.")
		return
	}

	writePulseThanksPage(w)
}

// parsePulseAnswers reads the form-encoded body and produces the
// service-layer answer payload, validated against the resolved
// template's questions. Returns ErrAnswerMismatch-shaped errors
// for the contractor display.
func parsePulseAnswers(r *http.Request, qs []pulse.Question) ([]pulse.SubmittedAnswer, error) {
	out := make([]pulse.SubmittedAnswer, 0, len(qs))
	for _, q := range qs {
		key := "q_" + q.ID.String()
		switch q.Kind {
		case pulse.QuestionKindLikert1to5:
			raw := strings.TrimSpace(r.Form.Get(key))
			if raw == "" {
				if q.Required {
					return nil, fmt.Errorf("Please answer all questions before submitting.")
				}
				continue
			}
			n, err := atoiInRange(raw, 1, 5)
			if err != nil {
				return nil, fmt.Errorf("Rating answers must be between 1 and 5.")
			}
			val := n
			out = append(out, pulse.SubmittedAnswer{QuestionID: q.ID, IntValue: &val})
		case pulse.QuestionKindYesNo:
			raw := strings.TrimSpace(r.Form.Get(key))
			if raw == "" {
				if q.Required {
					return nil, fmt.Errorf("Please answer all questions before submitting.")
				}
				continue
			}
			var v bool
			switch strings.ToLower(raw) {
			case "yes", "true", "1":
				v = true
			case "no", "false", "0":
				v = false
			default:
				return nil, fmt.Errorf("Yes/No answers must be yes or no.")
			}
			out = append(out, pulse.SubmittedAnswer{QuestionID: q.ID, BoolValue: &v})
		case pulse.QuestionKindFreeText:
			raw := r.Form.Get(key)
			trim := strings.TrimSpace(raw)
			if trim == "" {
				if q.Required {
					return nil, fmt.Errorf("Please answer all questions before submitting.")
				}
				continue
			}
			val := trim
			out = append(out, pulse.SubmittedAnswer{QuestionID: q.ID, FreeText: &val})
		}
	}
	return out, nil
}

func atoiInRange(s string, lo, hi int) (int, error) {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("not numeric")
		}
		n = n*10 + int(c-'0')
		if n > hi {
			return 0, fmt.Errorf("out of range")
		}
	}
	if n < lo {
		return 0, fmt.Errorf("out of range")
	}
	return n, nil
}

// ----------------------------------------------------------------------------
// Public HTML page rendering
// ----------------------------------------------------------------------------

// writePulseInvalidPage renders the uniform "this link is no longer
// available" page. Same copy for unknown / expired / already-
// submitted / redacted, so there's no oracle. status lets the caller
// pick 200 (intended deny) or 503 (service-unavailable).
func writePulseInvalidPage(w http.ResponseWriter, status int) {
	w.WriteHeader(status)
	_, _ = w.Write([]byte(pulseInvalidPageHTML))
}

// writePulseThanksPage renders the confirmation page shown after a
// successful submit. No link back to anything (contractor has no
// session); copy reads as a quiet acknowledgement.
func writePulseThanksPage(w http.ResponseWriter) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(pulseThanksPageHTML))
}

// writePulseFormPage renders the question form. Token is embedded in
// the <form action="/pulse/{token}">; the contractor's browser
// preserves it across submit. Every value placed into the HTML is
// either html-escaped here or a constant in the template.
func writePulseFormPage(w http.ResponseWriter, rawToken string, r pulse.ResolvedInvitation) {
	w.WriteHeader(http.StatusOK)
	writePulseFormPageInternal(w, rawToken, r, "")
}

// writePulseFormError re-renders the form with a small error message.
func writePulseFormError(w http.ResponseWriter, rawToken string, r pulse.ResolvedInvitation, msg string) {
	w.WriteHeader(http.StatusOK)
	writePulseFormPageInternal(w, rawToken, r, msg)
}

func writePulseFormPageInternal(w http.ResponseWriter, rawToken string, r pulse.ResolvedInvitation, errMsg string) {
	var sb strings.Builder
	sb.WriteString(pulseFormHead)
	sb.WriteString(`<main><h1>Pulse check-in</h1>`)
	sb.WriteString(`<section class="intro">`)
	sb.WriteString(`<p class="copy">` + html.EscapeString(r.IntroCopy) + `</p>`)
	if r.EventLabel != "" && !r.EventDate.IsZero() {
		fmt.Fprintf(&sb, `<p class="event">Event: %s · %s</p>`,
			html.EscapeString(r.EventLabel), html.EscapeString(r.EventDate.Format("2006-01-02")))
	}
	sb.WriteString(`</section>`)
	if errMsg != "" {
		sb.WriteString(`<p class="err">` + html.EscapeString(errMsg) + `</p>`)
	}
	fmt.Fprintf(&sb, `<form method="post" action="/pulse/%s">`, html.EscapeString(rawToken))
	for _, q := range r.Questions {
		writePulseQuestion(&sb, q)
	}
	sb.WriteString(`<button class="submit" type="submit">Submit</button>`)
	sb.WriteString(`</form>`)
	sb.WriteString(`</main>`)
	sb.WriteString(pulseFormFoot)
	_, _ = w.Write([]byte(sb.String()))
}

func writePulseQuestion(sb *strings.Builder, q pulse.Question) {
	key := "q_" + q.ID.String()
	required := ""
	if q.Required {
		required = ` <span class="req">*</span>`
	}
	fmt.Fprintf(sb, `<fieldset><legend>%s%s</legend>`, html.EscapeString(q.Prompt), required)
	switch q.Kind {
	case pulse.QuestionKindLikert1to5:
		sb.WriteString(`<div class="likert">`)
		for n := 1; n <= 5; n++ {
			fmt.Fprintf(sb, `<label><input type="radio" name="%s" value="%d"`,
				html.EscapeString(key), n)
			if q.Required {
				sb.WriteString(` required`)
			}
			fmt.Fprintf(sb, `><span>%d</span></label>`, n)
		}
		sb.WriteString(`</div>`)
	case pulse.QuestionKindYesNo:
		sb.WriteString(`<div class="yesno">`)
		for _, v := range []string{"yes", "no"} {
			fmt.Fprintf(sb, `<label><input type="radio" name="%s" value="%s"`,
				html.EscapeString(key), v)
			if q.Required {
				sb.WriteString(` required`)
			}
			fmt.Fprintf(sb, `> %s</label>`, v)
		}
		sb.WriteString(`</div>`)
	case pulse.QuestionKindFreeText:
		fmt.Fprintf(sb, `<textarea name="%s" rows="4"`, html.EscapeString(key))
		if q.Required {
			sb.WriteString(` required`)
		}
		sb.WriteString(`></textarea>`)
	}
	sb.WriteString(`</fieldset>`)
}

// Page templates. Minimal — no JS, inline CSS only (the CSP allows
// 'unsafe-inline' for styles to keep the page self-contained but
// rejects script-src entirely).

const pulseFormHead = `<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Pulse check-in</title>
<style>
:root { --bg: #f6efe2; --ink: #1f1d18; --muted: #756e60; --coral: #cc5b46; --line: #c4b094; }
* { box-sizing: border-box; }
body { margin: 0; background: var(--bg); color: var(--ink);
       font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif;
       min-height: 100vh; display: flex; align-items: center; justify-content: center; padding: 32px 16px; }
main { background: #fbf6ec; border: 1px solid var(--line); border-radius: 8px; padding: 24px 28px; max-width: 560px; width: 100%; }
h1 { margin: 0 0 12px; font-family: "Iowan Old Style", Constantia, Georgia, serif; font-weight: 500; }
.intro .copy { margin: 0 0 8px; color: var(--muted); line-height: 1.5; font-size: 14px; }
.intro .event { margin: 0 0 18px; color: var(--ink); font-size: 13px; }
.err { color: var(--coral); margin: 0 0 14px; }
fieldset { border: 0; padding: 14px 0; margin: 0; border-top: 1px solid var(--line); }
fieldset:first-of-type { border-top: 0; }
legend { font-weight: 500; padding-bottom: 6px; }
.req { color: var(--coral); }
.likert { display: flex; gap: 10px; flex-wrap: wrap; }
.likert label { display: inline-flex; align-items: center; gap: 4px; }
.yesno { display: flex; gap: 18px; }
textarea { width: 100%; font-family: inherit; font-size: 14px; padding: 8px; border-radius: 4px; border: 1px solid var(--line); }
.submit { display: inline-block; margin-top: 14px; padding: 10px 18px; font-size: 15px; font-weight: 500;
          color: #fff; background: var(--coral); border: 1px solid var(--coral); border-radius: 6px; cursor: pointer; }
.submit:hover { background: #b94f3a; }
</style></head><body>`

const pulseFormFoot = `</body></html>`

const pulseInvalidPageHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Pulse link</title>
<style>
body { margin: 0; background: #f6efe2; color: #1f1d18;
       font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif;
       min-height: 100vh; display: flex; align-items: center; justify-content: center; padding: 32px 16px; }
main { background: #fbf6ec; border: 1px solid #c4b094; border-radius: 8px; padding: 24px 28px; max-width: 480px; }
h1 { margin: 0 0 12px; font-family: "Iowan Old Style", Constantia, Georgia, serif; font-weight: 500; }
p { color: #756e60; line-height: 1.5; margin: 0 0 8px; }
</style></head><body>
<main>
<h1>This pulse link is no longer available</h1>
<p>The link may have expired, already been used, or never been issued.</p>
<p>If you'd like to share thoughts, mention it to your lead directly.</p>
</main>
</body></html>`

const pulseThanksPageHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Submitted</title>
<style>
body { margin: 0; background: #f6efe2; color: #1f1d18;
       font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif;
       min-height: 100vh; display: flex; align-items: center; justify-content: center; padding: 32px 16px; }
main { background: #fbf6ec; border: 1px solid #c4b094; border-radius: 8px; padding: 24px 28px; max-width: 480px; }
h1 { margin: 0 0 12px; font-family: "Iowan Old Style", Constantia, Georgia, serif; font-weight: 500; }
p { color: #756e60; line-height: 1.5; margin: 0 0 8px; }
</style></head><body>
<main>
<h1>Thanks — your check-in was recorded.</h1>
<p>You can close this tab.</p>
</main>
</body></html>`

// Compile-time references so we don't accidentally leave unused
// imports / vars dangling.
var _ context.Context // keep the import live for handler signatures
