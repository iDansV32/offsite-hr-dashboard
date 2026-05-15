package api

import (
	"errors"
	"html"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/invites"
)

// invites.go — M5.1 slice D HTTP handlers.
//
// Endpoints registered in server.go:
//   * POST   /api/invites                       — create
//   * GET    /api/invites                       — list (filter by status)
//   * POST   /api/invites/{id}/revoke           — lifecycle move
//   * POST   /api/invites/{id}/email-retry      — A2-mandatory resend
//   * GET    /invite/{token}                    — UNAUTHENTICATED landing
//
// The CSRF + session + rate-limit chain is wired in server.go's
// Handler() — /api/invites/* sits inside the apiMux. The
// /invite/{token} landing is wired outside the apiMux (public).

// ----- POST /api/invites -----

type createInviteRequest struct {
	Email          string `json:"email"`
	DisplayName    string `json:"displayName"`
	Role           string `json:"role"`           // "contractor" | "lead" | "admin"
	LeadID         string `json:"leadId"`         // required for contractor
	InviterMessage string `json:"inviterMessage"` // optional
}

type createInviteResponse struct {
	ID             string             `json:"id"`
	Status         string             `json:"status"`
	InviteeEmail   string             `json:"inviteeEmail"`
	InviteeDisplay string             `json:"inviteeDisplay"`
	Role           string             `json:"role"`
	CreatedAt      string             `json:"createdAt"`
	ExpiresAt      string             `json:"expiresAt"`
	Delivery       deliveryStatusJSON `json:"delivery"`
	PreviewURL     string             `json:"previewUrl,omitempty"`
}

type deliveryStatusJSON struct {
	Status           string `json:"status"`
	MailerName       string `json:"mailerName,omitempty"`
	ProviderResponse string `json:"providerResponse,omitempty"`
}

func (s *Server) handleCreateInvite(w http.ResponseWriter, r *http.Request) {
	if s.inviteSvc == nil {
		writeServerError(w, errors.New("invites: service not configured"))
		return
	}
	actor, _ := actorFromContext(r.Context())

	var req createInviteRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}

	var leadID uuid.UUID
	if strings.TrimSpace(req.LeadID) != "" {
		id, err := uuid.Parse(strings.TrimSpace(req.LeadID))
		if err != nil {
			writeInvalidInput(w, "leadId must be a UUID.")
			return
		}
		leadID = id
	}

	in := invites.CreateInviteInput{
		ActorID:        actor.PersonID,
		RequestID:      uuid.New(),
		InviteeEmail:   strings.TrimSpace(req.Email),
		InviteeDisplay: strings.TrimSpace(req.DisplayName),
		InviteeRole:    invites.Role(strings.TrimSpace(req.Role)),
		LeadID:         leadID,
		InviterMessage: req.InviterMessage,
	}

	// Set the preview-URL flag from the same gate that pulse uses —
	// non-production AND a preview-capable mailer.
	s.inviteSvc.AllowPreviewURL = s.invitePreviewURLAllowed()

	res, err := s.inviteSvc.CreateInvite(r.Context(), in)
	if err != nil {
		switch {
		case errors.Is(err, invites.ErrInvalidInput):
			writeInvalidInput(w, strings.TrimPrefix(err.Error(), "invites: invalid input: "))
			return
		case errors.Is(err, invites.ErrInvitePending):
			writeConflict(w, "invite_pending", "A pending invite already exists for this email.")
			return
		case errors.Is(err, invites.ErrPersonActive):
			writeConflict(w, "already_exists", "An active account already exists for this email.")
			return
		case errors.Is(err, invites.ErrUniformNotFound):
			writeNotFound(w)
			return
		default:
			writeServerError(w, err)
			return
		}
	}

	out := createInviteResponse{
		ID:             res.Invite.ID.String(),
		Status:         string(res.Invite.Status),
		InviteeEmail:   res.Invite.InviteeEmail,
		InviteeDisplay: res.Invite.InviteeDisplay,
		Role:           string(res.Invite.InviteeRole),
		CreatedAt:      res.Invite.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		ExpiresAt:      res.Invite.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z"),
		Delivery: deliveryStatusJSON{
			Status:           res.DeliveryRow.Status,
			MailerName:       res.DeliveryRow.MailerName,
			ProviderResponse: res.DeliveryRow.ProviderResponse,
		},
	}
	if s.invitePreviewURLAllowed() && res.PreviewURL != "" {
		out.PreviewURL = res.PreviewURL
		slog.Info("account_invite_preview_url_returned",
			"actor_id", actor.PersonID.String(),
			"invite_id", res.Invite.ID.String(),
			"env", s.env,
		)
	}
	writeJSON(w, http.StatusCreated, out)
}

// ----- GET /api/invites -----

type listInvitesResponse struct {
	Invites []inviteSummaryJSON `json:"invites"`
}

type inviteSummaryJSON struct {
	ID             string              `json:"id"`
	InviteeEmail   string              `json:"inviteeEmail"`
	InviteeDisplay string              `json:"inviteeDisplay"`
	Role           string              `json:"role"`
	InviterName    string              `json:"inviterName"`
	Status         string              `json:"status"`
	CreatedAt      string              `json:"createdAt"`
	ExpiresAt      string              `json:"expiresAt"`
	Claimed        bool                `json:"claimed"`
	Delivery       *deliveryStatusJSON `json:"delivery,omitempty"`
}

func (s *Server) handleListInvites(w http.ResponseWriter, r *http.Request) {
	if s.inviteSvc == nil {
		writeServerError(w, errors.New("invites: service not configured"))
		return
	}
	actor, _ := actorFromContext(r.Context())
	statusFilter := invites.Status(strings.TrimSpace(r.URL.Query().Get("status")))

	rows, err := s.inviteSvc.ListInvites(r.Context(), actor.PersonID, uuid.New(), statusFilter)
	if err != nil {
		writeServerError(w, err)
		return
	}

	out := listInvitesResponse{Invites: make([]inviteSummaryJSON, 0, len(rows))}
	for _, inv := range rows {
		row := inviteSummaryJSON{
			ID:             inv.ID.String(),
			InviteeEmail:   inv.InviteeEmail,
			InviteeDisplay: inv.InviteeDisplay,
			Role:           string(inv.InviteeRole),
			InviterName:    inv.InviterName,
			Status:         string(inv.Status),
			CreatedAt:      inv.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
			ExpiresAt:      inv.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z"),
			Claimed:        inv.Status == invites.StatusClaimed,
		}
		if inv.LatestDelivery != nil {
			row.Delivery = &deliveryStatusJSON{
				Status:           inv.LatestDelivery.Status,
				MailerName:       inv.LatestDelivery.MailerName,
				ProviderResponse: inv.LatestDelivery.ProviderResponse,
			}
		}
		out.Invites = append(out.Invites, row)
	}
	writeJSON(w, http.StatusOK, out)
}

// ----- POST /api/invites/{id}/revoke -----

type revokeInviteRequest struct {
	Reason string `json:"reason"`
}

func (s *Server) handleRevokeInvite(w http.ResponseWriter, r *http.Request) {
	if s.inviteSvc == nil {
		writeServerError(w, errors.New("invites: service not configured"))
		return
	}
	actor, _ := actorFromContext(r.Context())
	inviteID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	var req revokeInviteRequest
	// PR C: body is optional (empty body falls back to the
	// default revoke reason below). A body that IS present
	// must be valid JSON matching the schema — no silent
	// over-bind.
	if err := decodeJSONOptional(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "inviter_revoked"
	}

	err = s.inviteSvc.RevokeInvite(r.Context(), actor.PersonID, uuid.New(), inviteID, reason)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, invites.ErrInvalidInput):
		writeInvalidInput(w, strings.TrimPrefix(err.Error(), "invites: invalid input: "))
	case errors.Is(err, invites.ErrUniformNotFound):
		writeNotFound(w)
	default:
		writeServerError(w, err)
	}
}

// ----- POST /api/invites/{id}/email-retry -----
//
// A2-mandatory v1 endpoint. Implements the design's "retry" path:
// revoke prior pending invite + create replacement with a fresh
// token, send new email. Returns the same shape as create.

func (s *Server) handleEmailRetryInvite(w http.ResponseWriter, r *http.Request) {
	if s.inviteSvc == nil {
		writeServerError(w, errors.New("invites: service not configured"))
		return
	}
	actor, _ := actorFromContext(r.Context())
	inviteID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeNotFound(w)
		return
	}

	s.inviteSvc.AllowPreviewURL = s.invitePreviewURLAllowed()

	res, err := s.inviteSvc.EmailRetry(r.Context(), actor.PersonID, uuid.New(), inviteID)
	switch {
	case err == nil:
		out := createInviteResponse{
			ID:             res.Invite.ID.String(),
			Status:         string(res.Invite.Status),
			InviteeEmail:   res.Invite.InviteeEmail,
			InviteeDisplay: res.Invite.InviteeDisplay,
			Role:           string(res.Invite.InviteeRole),
			CreatedAt:      res.Invite.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
			ExpiresAt:      res.Invite.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z"),
			Delivery: deliveryStatusJSON{
				Status:           res.DeliveryRow.Status,
				MailerName:       res.DeliveryRow.MailerName,
				ProviderResponse: res.DeliveryRow.ProviderResponse,
			},
		}
		if s.invitePreviewURLAllowed() && res.PreviewURL != "" {
			out.PreviewURL = res.PreviewURL
			slog.Info("account_invite_retry_preview_url_returned",
				"actor_id", actor.PersonID.String(),
				"invite_id", res.Invite.ID.String(),
				"env", s.env,
			)
		}
		writeJSON(w, http.StatusCreated, out)
	case errors.Is(err, invites.ErrInvalidInput):
		writeInvalidInput(w, strings.TrimPrefix(err.Error(), "invites: invalid input: "))
	case errors.Is(err, invites.ErrUniformNotFound):
		writeNotFound(w)
	default:
		writeServerError(w, err)
	}
}

// ----- GET /invite/{token} -----
//
// Public landing. Hashes the token via the invites service, marks
// seen_at on first view, redirects to /auth/login?return_to=/dashboard/profile
// when the invite is pending. All other states (expired / claimed /
// revoked / unknown / malformed token) render the SAME neutral
// HTML page — the surface gives no oracle about which state we hit.
//
// IMPORTANT — request-log redaction:
//   * The path passed to the request log middleware is r.URL.Path,
//     which contains the raw token. auth.RedactSensitivePath (with
//     /invite registered in slice D) scrubs the trailing segment to
//     /invite/[redacted] before the log line emits.
//   * The handler MUST NOT log the raw token via slog directly.

func (s *Server) handleInviteLanding(w http.ResponseWriter, r *http.Request) {
	if s.inviteSvc == nil {
		// 503 — misconfigured deploy.
		http.Error(w, "Invite service is not configured.", http.StatusServiceUnavailable)
		return
	}
	token := r.PathValue("token")

	state, err := invites.ResolveTokenAndMarkSeen(r.Context(), s.inviteSvc.AppPool, token)
	if err != nil {
		slog.Warn("invite_landing_lookup_error", "err", err.Error())
		state = invites.LandingInvalid
	}

	switch state {
	case invites.LandingPending:
		// Redirect to login with return_to=/dashboard/profile.
		// The OAuth callback's A1 branch then claims the invite
		// during identity resolution.
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, "/auth/login?return_to=/dashboard/profile", http.StatusFound)
	default:
		// Neutral copy — same for every non-Pending state.
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		// 200 (not 4xx) so we don't give an oracle through the
		// status code either.
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(inviteLandingNeutralHTML()))
	}
}

// inviteLandingNeutralHTML returns the static body rendered for
// any non-Pending invite state. Deliberately simple + identical
// across states so the surface has no oracle.
func inviteLandingNeutralHTML() string {
	const body = `<!doctype html>
<html lang="en"><head>
<meta charset="utf-8">
<title>Invite</title>
<style>body{font-family:system-ui,-apple-system,sans-serif;max-width:520px;margin:80px auto;padding:0 24px;color:#333;line-height:1.5}h1{font-size:1.4em;margin-bottom:0.5em}p{margin:0.6em 0}a{color:#5a5af0}</style>
</head><body>
<h1>This invite link can no longer be used.</h1>
<p>Invites are single-use and expire after their configured window. If you expected to land on a sign-in page, please ask your inviter to send a new invitation.</p>
<p>Already signed up? <a href="/auth/login">Sign in</a>.</p>
</body></html>`
	// html.EscapeString isn't applied to the body — there's no
	// caller-supplied content here, just the static template.
	_ = html.EscapeString // kept for the future when we surface inviter / display copy
	return body
}

// invitePreviewURLAllowed mirrors pulsePreviewURLAllowed but for
// the account-invite mailer. Returns true only when:
//
//   - HR_ENV is NOT production/prod, AND
//   - The configured email.Mailer reports AllowsPreviewURL()=true.
//
// The handler short-circuits to false if the service or mailer
// isn't wired.
func (s *Server) invitePreviewURLAllowed() bool {
	if s.env == "production" || s.env == "prod" {
		return false
	}
	if s.inviteSvc == nil || s.inviteSvc.Mailer == nil {
		return false
	}
	return s.inviteSvc.Mailer.AllowsPreviewURL()
}
