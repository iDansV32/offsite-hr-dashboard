package invites

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/email"
)

// emailShape mirrors the ai_email_at_offsite CHECK in migration
// 034: anything@offsite.com (case-insensitive). The service
// rejects mismatches up front so we don't burn a tx on a row the
// DB will refuse.
var emailShape = regexp.MustCompile(`(?i)^[^@\s]+@offsite\.com$`)

// inviteTTL is the default lifetime applied to new invites when
// the caller doesn't override it. Matches the design doc default.
const inviteTTL = 14 * 24 * time.Hour

// inviteDisplayMax / inviteMessageMax are service-side caps. The
// DB also enforces the message cap (ai_inviter_message_len at
// 500 chars).
const (
	inviteDisplayMax = 120
	inviteMessageMax = 500
)

// Service is the lead/admin-side account-invite service. Wraps
// the per-tx create + revoke + retry + claim paths.
type Service struct {
	// AppPool is the hr_dashboard_app pool. All RLS-gated reads
	// and writes go through this pool with a bound actor + purpose.
	AppPool *pgxpool.Pool

	// Mailer is the outbound email transport. Production wires an
	// email.SMTPMailer (slice C); dev wires an email.ConsoleMailer.
	// CreateInvite + EmailRetry hand the rendered body off after
	// the create tx commits (A2 binding).
	Mailer email.Mailer

	// BaseURL is the externally-reachable origin used to build the
	// invitee-facing /invite/{token} URL. Defaults to "" — the
	// boot path supplies the correct value (HR_DASHBOARD_PUBLIC_URL
	// in production; "http://"+Addr otherwise).
	BaseURL string

	// AllowPreviewURL gates whether CreateInvite returns the raw
	// invite URL in CreateInviteResult.PreviewURL. The server
	// toggles this per-request from its pulsePreviewURLAllowed()
	// gate (same posture as M3.2a). The Mailer's own
	// AllowsPreviewURL() is an additional check at the handler
	// boundary.
	AllowPreviewURL bool

	// NowFunc is a seam for tests that need deterministic
	// timestamps. Production callers leave it nil; the service
	// uses time.Now().UTC().
	NowFunc func() time.Time
}

// NewService constructs a Service with defaults.
func NewService(appPool *pgxpool.Pool, mailer email.Mailer, baseURL string) *Service {
	return &Service{
		AppPool: appPool,
		Mailer:  mailer,
		BaseURL: strings.TrimRight(baseURL, "/"),
	}
}

func (s *Service) now() time.Time {
	if s.NowFunc != nil {
		return s.NowFunc().UTC()
	}
	return time.Now().UTC()
}

// CreateInvite is the v1 invite-create entry point.
//
// Flow (A2 binding):
//  1. Validate input (email shape, role, display name, length caps).
//  2. Probe for pre-existing same-email rows:
//     * existing pending invite → ErrInvitePending.
//     * existing auth_active person → ErrPersonActive.
//  3. Open the create tx (purpose=account_invite_create):
//     * INSERT people row (auth_active=false).
//     * For contractor invites, INSERT relationships row.
//     * INSERT account_invites row with sha256(raw_token).
//     * INSERT audit.write_attempts (purpose=account_invite_create,
//     decision=allow, outcome=created, record_id=invite.id).
//  4. Commit.
//  5. Hand the rendered email to s.Mailer.Send. The mailer writes
//     its own email_deliveries row. Failure surfaces in
//     CreateInviteResult.DeliveryRow.Status='failed' without rolling
//     back the invite — the retry endpoint reissues a fresh token.
//
// The service stays inside its own slice-D boundary: it does NOT
// touch auth handlers, sessions, or the OAuth state. Slice D's
// auth-handler hook calls ClaimPendingInviteByEmail in a separate
// codepath.
func (s *Service) CreateInvite(ctx context.Context, in CreateInviteInput) (*CreateInviteResult, error) {
	if err := s.validateCreateInput(&in); err != nil {
		return nil, err
	}

	// Pre-flight conflict probes. Both run as the migration role
	// is unnecessary — we want the live RLS view, but the people
	// SELECT is open USING(true) for hr_dashboard_app. Using a
	// throwaway connection so we don't open a tx for the probe.
	if err := s.checkConflicts(ctx, in.InviteeEmail); err != nil {
		return nil, err
	}

	rawToken, digest, err := newRawToken()
	if err != nil {
		return nil, fmt.Errorf("invites: token: %w", err)
	}

	now := s.now()
	expiresAt := now.Add(inviteTTL)

	var (
		invite   Invite
		audWrite struct {
			actorID   uuid.UUID
			requestID uuid.UUID
			inviteID  uuid.UUID
			decision  string
			outcome   string
		}
	)

	txErr := runTx(ctx, s.AppPool, in.ActorID, "account_invite_create", in.RequestID, func(tx pgx.Tx) error {
		// 1. Pre-create the invitee `people` row. The RLS
		//    people_invite_insert policy requires auth_active=false
		//    and purpose=account_invite_create.
		var inviteeID uuid.UUID
		err := tx.QueryRow(ctx, `
			INSERT INTO people (role, display_name, identity_source, auth_active, email)
			VALUES ($1, $2, 'google_workspace', false, $3)
			RETURNING id`,
			string(in.InviteeRole), in.InviteeDisplay, in.InviteeEmail,
		).Scan(&inviteeID)
		if err != nil {
			if isRLSDenial(err) {
				return ErrUniformNotFound
			}
			return fmt.Errorf("invites: insert invitee: %w", err)
		}

		// 2. For contractor invites, insert the relationship. The
		//    RLS relationships_invite_insert policy gates the
		//    lead-vs-admin branch.
		var relationshipID *uuid.UUID
		if in.InviteeRole == RoleContractor {
			var rid uuid.UUID
			err := tx.QueryRow(ctx, `
				INSERT INTO relationships (contractor_id, lead_id)
				VALUES ($1, $2)
				RETURNING id`,
				inviteeID, in.LeadID,
			).Scan(&rid)
			if err != nil {
				if isRLSDenial(err) {
					return ErrUniformNotFound
				}
				return fmt.Errorf("invites: insert relationship: %w", err)
			}
			relationshipID = &rid
		}

		// 3. INSERT the account_invites row. The RLS
		//    account_invites_insert policy enforces the
		//    inviter-shape rules from migration 034.
		var insertedID uuid.UUID
		var msgArg any
		if msg := strings.TrimSpace(in.InviterMessage); msg != "" {
			msgArg = msg
		}
		var relArg any
		if relationshipID != nil {
			relArg = *relationshipID
		}
		err = tx.QueryRow(ctx, `
			INSERT INTO account_invites
				(invitee_person_id, invite_email, invitee_role,
				 relationship_id, inviter_id, token_hash,
				 expires_at, inviter_message)
			VALUES ($1, $2, $3::person_role, $4, $5, $6, $7, $8)
			RETURNING id`,
			inviteeID, in.InviteeEmail, string(in.InviteeRole),
			relArg, in.ActorID, digest, expiresAt, msgArg,
		).Scan(&insertedID)
		if err != nil {
			if isRLSDenial(err) {
				return ErrUniformNotFound
			}
			return fmt.Errorf("invites: insert account_invite: %w", err)
		}

		// 4. Audit row. write_attempts_insert (migration 005)
		//    binds actor_id, request_id, purpose_name from the tx
		//    settings; we just supply the columns.
		_, err = tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type,
				 record_id, subject_person_id, decision, outcome)
			VALUES
				($1, $2, 'account_invite_create', 'account_invite',
				 $3, $4, 'allow', 'created')`,
			in.RequestID, in.ActorID, insertedID, inviteeID,
		)
		if err != nil {
			return fmt.Errorf("invites: insert audit row: %w", err)
		}
		audWrite.actorID = in.ActorID
		audWrite.requestID = in.RequestID
		audWrite.inviteID = insertedID
		audWrite.decision = "allow"
		audWrite.outcome = "created"

		var inviterName string
		if err := tx.QueryRow(ctx, `SELECT display_name FROM people WHERE id=$1`, in.ActorID).Scan(&inviterName); err != nil {
			return fmt.Errorf("invites: load inviter name: %w", err)
		}

		// Stage the in-memory shape for the post-commit mailer
		// + return value. The invite row's redacted_url + token
		// digest don't appear in this struct — the URL is built
		// from BaseURL + raw token in the mailer call below.
		invite = Invite{
			ID:              insertedID,
			InviteePersonID: inviteeID,
			InviteeDisplay:  in.InviteeDisplay,
			InviteeEmail:    in.InviteeEmail,
			InviteeRole:     in.InviteeRole,
			RelationshipID:  relationshipID,
			InviterID:       in.ActorID,
			InviterName:     inviterName,
			Status:          StatusPending,
			CreatedAt:       now,
			ExpiresAt:       expiresAt,
			InviterMessage:  strings.TrimSpace(in.InviterMessage),
		}
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}

	// 5. Post-commit mailer send. A2 binding: if this fails, the
	//    invite row stays in place and the email_deliveries row
	//    records the failure. The caller surfaces both via
	//    DeliveryRow.Status.
	delivery, deliveryID, mailErr := s.sendInviteEmail(ctx, invite, rawToken)

	out := &CreateInviteResult{
		Invite:      invite,
		DeliveryRow: delivery,
		DeliveryID:  deliveryID,
	}
	if s.AllowPreviewURL && s.Mailer != nil && s.Mailer.AllowsPreviewURL() {
		out.PreviewURL = buildInviteURL(s.BaseURL, rawToken)
	}
	if mailErr != nil {
		// Surface the send failure to the handler so the
		// response can include delivery=failed. Not an
		// error-return — the invite is persisted.
		out.DeliveryRow.Status = "failed"
		if delivery.ProviderResponse == "" {
			out.DeliveryRow.ProviderResponse = mailErr.Error()
		}
	}
	return out, nil
}

// EmailRetry implements the A2-mandatory retry path. We CANNOT
// re-mail the original token (the raw form is never persisted),
// so retry is shaped as: revoke prior + create replacement, in
// the same tx, then send the new email.
//
// The replacement invite carries:
//   - a freshly minted token + digest,
//   - the same invitee + role + relationship,
//   - a fresh expires_at (NOW + inviteTTL).
//
// The prior invite is moved to status='revoked' with
// revoked_reason='superseded_by_resend' so the audit trail can
// distinguish a retry-revoke from an inviter-initiated revoke.
func (s *Service) EmailRetry(ctx context.Context, actorID, requestID, invitePriorID uuid.UUID) (*CreateInviteResult, error) {
	if actorID == uuid.Nil || requestID == uuid.Nil || invitePriorID == uuid.Nil {
		return nil, fmt.Errorf("%w: actor/request/invite required", ErrInvalidInput)
	}

	rawToken, digest, err := newRawToken()
	if err != nil {
		return nil, fmt.Errorf("invites: token: %w", err)
	}
	now := s.now()
	expiresAt := now.Add(inviteTTL)

	var invite Invite

	txErr := runTx(ctx, s.AppPool, actorID, "account_invite_create", requestID, func(tx pgx.Tx) error {
		// 1. Load the prior invite. The account_invites_select
		//    RLS gates this — the actor must be admin /
		//    invite_manager / inviter / claimed-invitee. If the
		//    actor isn't authorized, the SELECT returns no rows
		//    and we map to ErrUniformNotFound.
		var (
			priorInviteeID   uuid.UUID
			priorEmail       string
			priorRole        string
			priorRelID       *uuid.UUID
			priorInviterID   uuid.UUID
			priorStatus      string
			priorMessage     *string
			priorInviteeDisp string
		)
		err := tx.QueryRow(ctx, `
			SELECT ai.invitee_person_id, ai.invite_email,
			       ai.invitee_role::text, ai.relationship_id,
			       ai.inviter_id, ai.status::text,
			       ai.inviter_message, p.display_name
			  FROM account_invites ai
			  JOIN people p ON p.id = ai.invitee_person_id
			 WHERE ai.id = $1`, invitePriorID,
		).Scan(&priorInviteeID, &priorEmail, &priorRole, &priorRelID,
			&priorInviterID, &priorStatus, &priorMessage, &priorInviteeDisp)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUniformNotFound
		}
		if err != nil {
			return fmt.Errorf("invites: load prior invite: %w", err)
		}
		// Only a pending invite is retryable. claimed / revoked /
		// expired collapse to uniform 404 (the inviter shouldn't
		// be able to resurrect a claimed invite via retry).
		if priorStatus != string(StatusPending) {
			return ErrUniformNotFound
		}

		// 2. Move the prior to revoked. The
		//    account_invites_update policy gates this on actor
		//    identity (we're already past that — the SELECT
		//    succeeded). The schema's ai_revoke_consistency
		//    CHECK requires revoked_at + revoked_by together.
		_, err = tx.Exec(ctx, `
			UPDATE account_invites
			   SET status = 'revoked',
			       revoked_at = NOW(),
			       revoked_by = $2,
			       revoked_reason = 'superseded_by_resend'
			 WHERE id = $1 AND status = 'pending'`,
			invitePriorID, actorID,
		)
		if err != nil {
			return fmt.Errorf("invites: revoke prior: %w", err)
		}

		// 3. Insert the replacement invite. Same invitee,
		//    fresh token + expiry. The partial unique index
		//    one-pending-per-invitee now permits the insert
		//    because the prior moved to status='revoked'.
		var newID uuid.UUID
		var relArg any
		if priorRelID != nil {
			relArg = *priorRelID
		}
		var msgArg any
		if priorMessage != nil {
			msgArg = *priorMessage
		}
		err = tx.QueryRow(ctx, `
			INSERT INTO account_invites
				(invitee_person_id, invite_email, invitee_role,
				 relationship_id, inviter_id, token_hash,
				 expires_at, inviter_message)
			VALUES ($1, $2, $3::person_role, $4, $5, $6, $7, $8)
			RETURNING id`,
			priorInviteeID, priorEmail, priorRole, relArg,
			actorID, digest, expiresAt, msgArg,
		).Scan(&newID)
		if err != nil {
			if isRLSDenial(err) {
				return ErrUniformNotFound
			}
			return fmt.Errorf("invites: insert replacement: %w", err)
		}

		// 4. Audit row. record_id is the NEW invite id — the
		//    create event of record. The prior's revocation is
		//    captured by its own column updates (revoked_reason
		//    = 'superseded_by_resend') so an auditor can join
		//    the two records.
		_, err = tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type,
				 record_id, subject_person_id, decision, outcome,
				 detail)
			VALUES
				($1, $2, 'account_invite_create', 'account_invite',
				 $3, $4, 'allow', 'created',
				 'email_retry: replaces ' || $5::text)`,
			requestID, actorID, newID, priorInviteeID, invitePriorID,
		)
		if err != nil {
			return fmt.Errorf("invites: insert retry audit row: %w", err)
		}

		var inviterName string
		if err := tx.QueryRow(ctx, `SELECT display_name FROM people WHERE id=$1`, actorID).Scan(&inviterName); err != nil {
			return fmt.Errorf("invites: load retry inviter name: %w", err)
		}

		invite = Invite{
			ID:              newID,
			InviteePersonID: priorInviteeID,
			InviteeDisplay:  priorInviteeDisp,
			InviteeEmail:    priorEmail,
			InviteeRole:     Role(priorRole),
			RelationshipID:  priorRelID,
			InviterID:       actorID,
			InviterName:     inviterName,
			Status:          StatusPending,
			CreatedAt:       now,
			ExpiresAt:       expiresAt,
		}
		if priorMessage != nil {
			invite.InviterMessage = *priorMessage
		}
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}

	delivery, deliveryID, mailErr := s.sendInviteEmail(ctx, invite, rawToken)
	out := &CreateInviteResult{
		Invite:      invite,
		DeliveryRow: delivery,
		DeliveryID:  deliveryID,
	}
	if s.AllowPreviewURL && s.Mailer != nil && s.Mailer.AllowsPreviewURL() {
		out.PreviewURL = buildInviteURL(s.BaseURL, rawToken)
	}
	if mailErr != nil {
		out.DeliveryRow.Status = "failed"
		if delivery.ProviderResponse == "" {
			out.DeliveryRow.ProviderResponse = mailErr.Error()
		}
	}
	return out, nil
}

// RevokeInvite moves a pending invite to status='revoked'. The
// RLS account_invites_update policy enforces who can revoke (the
// inviter / admin / invite_manager). Reason is required by the
// service even though the DB column allows NULL — keeps the audit
// trail meaningful.
func (s *Service) RevokeInvite(ctx context.Context, actorID, requestID, inviteID uuid.UUID, reason string) error {
	if actorID == uuid.Nil || requestID == uuid.Nil || inviteID == uuid.Nil {
		return fmt.Errorf("%w: actor/request/invite required", ErrInvalidInput)
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return fmt.Errorf("%w: reason required", ErrInvalidInput)
	}
	if len(reason) > 200 {
		return fmt.Errorf("%w: reason too long", ErrInvalidInput)
	}

	return runTx(ctx, s.AppPool, actorID, "account_invite_revoke", requestID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE account_invites
			   SET status = 'revoked',
			       revoked_at = NOW(),
			       revoked_by = $2,
			       revoked_reason = $3
			 WHERE id = $1 AND status = 'pending'`,
			inviteID, actorID, reason,
		)
		if err != nil {
			return fmt.Errorf("invites: revoke: %w", err)
		}
		if tag.RowsAffected() == 0 {
			// Either the actor can't see the row (RLS), the row
			// doesn't exist, or it's already non-pending. All
			// three collapse to uniform 404.
			return ErrUniformNotFound
		}

		_, err = tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type,
				 record_id, decision, outcome, detail)
			VALUES
				($1, $2, 'account_invite_revoke', 'account_invite',
				 $3, 'allow', 'created', $4)`,
			requestID, actorID, inviteID, reason,
		)
		if err != nil {
			return fmt.Errorf("invites: revoke audit: %w", err)
		}
		return nil
	})
}

// ListInvites returns pending + recent invites visible to the
// actor under the RLS account_invites_select policy:
//   - admin / invite_manager — every invite.
//   - inviter — their own invites.
//   - invitee — own row once claimed.
//
// The handler chooses a single purpose (account_invite_create is
// the closest registered purpose for read-only listing; we don't
// have an account_invite_view purpose in v1, so we reuse this
// purpose for the audit binding on the read).
func (s *Service) ListInvites(ctx context.Context, actorID, requestID uuid.UUID, statusFilter Status) ([]Invite, error) {
	if actorID == uuid.Nil {
		return nil, fmt.Errorf("%w: actor required", ErrInvalidInput)
	}

	var out []Invite
	err := runTx(ctx, s.AppPool, actorID, "account_invite_create", requestID, func(tx pgx.Tx) error {
		query := `
			SELECT ai.id, ai.invitee_person_id, p.display_name,
			       ai.invite_email, ai.invitee_role::text,
			       ai.relationship_id, ai.inviter_id,
			       inviter.display_name,
			       ai.status::text, ai.created_at, ai.expires_at,
			       ai.seen_at, ai.claimed_at, ai.revoked_at,
			       COALESCE(ai.revoked_reason, ''),
			       COALESCE(ai.inviter_message, '')
			  FROM account_invites ai
			  JOIN people p ON p.id = ai.invitee_person_id
			  JOIN people inviter ON inviter.id = ai.inviter_id`
		var args []any
		if statusFilter != "" {
			query += ` WHERE ai.status = $1::account_invite_status`
			args = append(args, string(statusFilter))
		}
		query += ` ORDER BY ai.created_at DESC LIMIT 100`

		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("invites: list query: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var inv Invite
			var status string
			var role string
			if err := rows.Scan(&inv.ID, &inv.InviteePersonID, &inv.InviteeDisplay,
				&inv.InviteeEmail, &role, &inv.RelationshipID, &inv.InviterID,
				&inv.InviterName, &status, &inv.CreatedAt, &inv.ExpiresAt,
				&inv.SeenAt, &inv.ClaimedAt, &inv.RevokedAt,
				&inv.RevokedReason, &inv.InviterMessage); err != nil {
				return fmt.Errorf("invites: list scan: %w", err)
			}
			inv.InviteeRole = Role(role)
			inv.Status = Status(status)
			out = append(out, inv)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	// Latest delivery per invite. One query joining email_deliveries
	// on record_id for the rows we just loaded. Skipped when no
	// invites returned. The RLS email_deliveries_select policy
	// permits sender self-view, so the inviter sees rows tied to
	// their own invites.
	if len(out) > 0 {
		if err := s.attachLatestDelivery(ctx, actorID, requestID, out); err != nil {
			// Non-fatal — the list still renders, we just miss the
			// delivery banner. Log via the caller if needed.
		}
	}

	return out, nil
}

// LookupInviteByID returns one invite if visible to the actor,
// uniform 404 otherwise. Used by the revoke / retry handlers to
// confirm the actor can see the row before mutating.
func (s *Service) LookupInviteByID(ctx context.Context, actorID, requestID, id uuid.UUID) (*Invite, error) {
	var inv Invite
	err := runTx(ctx, s.AppPool, actorID, "account_invite_create", requestID, func(tx pgx.Tx) error {
		var role, status string
		err := tx.QueryRow(ctx, `
			SELECT ai.id, ai.invitee_person_id, p.display_name,
			       ai.invite_email, ai.invitee_role::text,
			       ai.relationship_id, ai.inviter_id,
			       inviter.display_name,
			       ai.status::text, ai.created_at, ai.expires_at,
			       ai.seen_at, ai.claimed_at, ai.revoked_at,
			       COALESCE(ai.revoked_reason, ''),
			       COALESCE(ai.inviter_message, '')
			  FROM account_invites ai
			  JOIN people p ON p.id = ai.invitee_person_id
			  JOIN people inviter ON inviter.id = ai.inviter_id
			 WHERE ai.id = $1`, id,
		).Scan(&inv.ID, &inv.InviteePersonID, &inv.InviteeDisplay,
			&inv.InviteeEmail, &role, &inv.RelationshipID, &inv.InviterID,
			&inv.InviterName, &status, &inv.CreatedAt, &inv.ExpiresAt,
			&inv.SeenAt, &inv.ClaimedAt, &inv.RevokedAt,
			&inv.RevokedReason, &inv.InviterMessage)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUniformNotFound
		}
		if err != nil {
			return err
		}
		inv.InviteeRole = Role(role)
		inv.Status = Status(status)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &inv, nil
}

// ----- helpers -----

// validateCreateInput trims fields in place and enforces v1
// shape constraints. Caller-supplied LeadID for contractor
// invites is required and must equal the actor for the lead-
// invites-own-contractor branch (admin / invite_manager can
// override by passing any lead; that's gated at the RLS layer,
// not here).
func (s *Service) validateCreateInput(in *CreateInviteInput) error {
	if in.ActorID == uuid.Nil || in.RequestID == uuid.Nil {
		return fmt.Errorf("%w: ActorID + RequestID required", ErrInvalidInput)
	}
	in.InviteeEmail = strings.ToLower(strings.TrimSpace(in.InviteeEmail))
	if !emailShape.MatchString(in.InviteeEmail) {
		return fmt.Errorf("%w: invitee email must be @offsite.com", ErrInvalidInput)
	}
	in.InviteeDisplay = strings.TrimSpace(in.InviteeDisplay)
	if in.InviteeDisplay == "" || len(in.InviteeDisplay) > inviteDisplayMax {
		return fmt.Errorf("%w: display name 1..%d chars", ErrInvalidInput, inviteDisplayMax)
	}
	if hasControlChar(in.InviteeDisplay) {
		return fmt.Errorf("%w: display name must not contain control characters", ErrInvalidInput)
	}
	if !validRole(in.InviteeRole) {
		return fmt.Errorf("%w: invitee role must be contractor/lead/admin", ErrInvalidInput)
	}
	if in.InviteeRole == RoleContractor && in.LeadID == uuid.Nil {
		return fmt.Errorf("%w: leadId required for contractor invites", ErrInvalidInput)
	}
	if in.InviteeRole != RoleContractor && in.LeadID != uuid.Nil {
		return fmt.Errorf("%w: leadId only for contractor invites", ErrInvalidInput)
	}
	in.InviterMessage = strings.TrimSpace(in.InviterMessage)
	if len(in.InviterMessage) > inviteMessageMax {
		return fmt.Errorf("%w: inviter message max %d chars", ErrInvalidInput, inviteMessageMax)
	}
	return nil
}

// hasControlChar reports whether s contains any Unicode control
// character (C0/C1, including CR and LF). A display name flows into
// the invite email body, the UI, and — once an invited lead starts
// sending pulses — the SMTP Subject header. Rejecting control
// characters at intake keeps a crafted name from reshaping any of
// those surfaces; the SMTP mailer enforces the same CR/LF bar at
// send time as defense in depth.
func hasControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// checkConflicts probes the existing people / account_invites
// surfaces for the same email. Both lookups read through the app
// pool (no actor context bound — the SELECT policies on people
// + account_invites are open-via-actor or open-via-RLS, but the
// people SELECT is USING(true), and we only need an existence
// signal). Returns ErrPersonActive / ErrInvitePending / nil.
//
// Race note: this is a probe, not a guard. Two concurrent
// CreateInvite calls for the same email could both pass the probe
// and the second's INSERT would then fail on the partial unique
// index (account_invites_one_pending_per_invitee). The handler
// reports either as 409. The probe just provides the fast path
// for the common single-thread case.
func (s *Service) checkConflicts(ctx context.Context, email string) error {
	var hasActive bool
	err := s.AppPool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM people
			 WHERE lower(email) = lower($1)
			   AND auth_active = true
			   AND redacted_at IS NULL
		)`, email,
	).Scan(&hasActive)
	if err != nil {
		return fmt.Errorf("invites: probe active person: %w", err)
	}
	if hasActive {
		return ErrPersonActive
	}

	// Pending-invite probe via the SECURITY DEFINER helper —
	// account_invites SELECT is gated by RLS, and the probe runs
	// with no actor context bound. The helper bypasses the
	// per-actor policy and exposes only (person_id, invite_id),
	// which is exactly what we need for the conflict signal.
	var probePersonID, probeInviteID uuid.UUID
	err = s.AppPool.QueryRow(ctx, `
		SELECT person_id, invite_id FROM invites_lookup_pending_by_email($1)`,
		email,
	).Scan(&probePersonID, &probeInviteID)
	if err == nil {
		return ErrInvitePending
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("invites: probe pending invite: %w", err)
	}
	return nil
}

// sendInviteEmail renders the body, computes the invite URL, and
// hands the message to the configured email.Mailer. Returns the
// delivery row's status snapshot for the API response.
func (s *Service) sendInviteEmail(ctx context.Context, inv Invite, rawToken string) (DeliveryStatus, uuid.UUID, error) {
	if s.Mailer == nil {
		return DeliveryStatus{Status: "failed", ProviderResponse: "mailer not configured"}, uuid.Nil,
			errors.New("invites: Mailer not configured")
	}
	inviteURL := buildInviteURL(s.BaseURL, rawToken)
	subject, body, htmlBody := renderEmail(inv.InviteeDisplay, inv.InviterName, string(inv.InviteeRole),
		inv.InviterMessage, inviteURL, inv.ExpiresAt)

	digest := sha256Sum([]byte(rawToken))

	msg := email.Message{
		Kind:                 email.KindAccountInvite,
		ToEmail:              inv.InviteeEmail,
		ToPersonID:           inv.InviteePersonID,
		Subject:              subject,
		PlainBody:            body,
		HTMLBody:             htmlBody,
		CorrelatedRecordID:   inv.ID,
		CorrelatedRecordType: "account_invites",
		TokenDigest:          digest,
		RedactedURL:          redactInviteURL(inviteURL),
		SentBy:               inv.InviterID,
	}
	deliveryID, sendErr := s.Mailer.Send(ctx, msg)
	if sendErr != nil {
		return DeliveryStatus{
			Status:           "failed",
			MailerName:       s.Mailer.Name(),
			ProviderResponse: sendErr.Error(),
			QueuedAt:         s.now(),
		}, deliveryID, sendErr
	}
	now := s.now()
	return DeliveryStatus{
		Status:     "sent",
		MailerName: s.Mailer.Name(),
		QueuedAt:   now,
		SentAt:     &now,
	}, deliveryID, nil
}

// attachLatestDelivery pulls the most recent email_deliveries row
// for each invite and attaches it to LatestDelivery. Best-effort:
// failures don't propagate (the list view still renders).
func (s *Service) attachLatestDelivery(ctx context.Context, actorID, requestID uuid.UUID, invites []Invite) error {
	ids := make([]uuid.UUID, 0, len(invites))
	for _, inv := range invites {
		ids = append(ids, inv.ID)
	}

	rows := make(map[uuid.UUID]DeliveryStatus)
	err := runTx(ctx, s.AppPool, actorID, "account_invite_create", requestID, func(tx pgx.Tx) error {
		q, err := tx.Query(ctx, `
			SELECT DISTINCT ON (record_id)
			       record_id, status::text, mailer_name,
			       COALESCE(provider_response, ''),
			       queued_at, sent_at, failed_at
			  FROM email_deliveries
			 WHERE record_type = 'account_invites'
			   AND record_id = ANY($1::uuid[])
			 ORDER BY record_id, queued_at DESC`, ids,
		)
		if err != nil {
			return err
		}
		defer q.Close()
		for q.Next() {
			var id uuid.UUID
			var ds DeliveryStatus
			if err := q.Scan(&id, &ds.Status, &ds.MailerName, &ds.ProviderResponse,
				&ds.QueuedAt, &ds.SentAt, &ds.FailedAt); err != nil {
				return err
			}
			rows[id] = ds
		}
		return q.Err()
	})
	if err != nil {
		return err
	}
	for i := range invites {
		if ds, ok := rows[invites[i].ID]; ok {
			d := ds
			invites[i].LatestDelivery = &d
		}
	}
	return nil
}

func buildInviteURL(baseURL, rawToken string) string {
	return strings.TrimRight(baseURL, "/") + "/invite/" + url.PathEscape(rawToken)
}

// redactInviteURL produces "/invite/[redacted]" by stripping the
// last path segment. Matches the path-redaction tripwire pattern
// extended in internal/auth/logging.go.
func redactInviteURL(raw string) string {
	cut := raw
	if i := strings.IndexAny(cut, "?#"); i >= 0 {
		cut = cut[:i]
	}
	idx := strings.LastIndex(cut, "/")
	if idx < 0 {
		return raw
	}
	return cut[:idx+1] + "[redacted]"
}

// isRLSDenial reports whether an error is a PG RLS WITH CHECK
// violation. Mirrors the team / pulse helpers.
func isRLSDenial(err error) bool {
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return pgErr.SQLState() == "42501"
	}
	return false
}
