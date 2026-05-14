package team

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/pulse"
)

// bulk_pulse.go — M5.1 slice E.
//
// The team-page bulk pulse-send. Resolves recipients per the
// requested scope, then fans out one pulse.InviteService.CreateInvitation
// call per recipient. Per-recipient failure does NOT abort the
// others — the bulk shape is "best-effort across N independent
// sends" (design §7.4).
//
// What lives here:
//   * The recipient-resolution rules (one / selected / all) +
//     membership checks against the team identity.
//   * The fan-out loop with per-recipient result accumulation.
//
// What does NOT live here:
//   * HTTP handler glue (api/team_pulses.go).
//   * The pulse mailer wiring (already wired by cmd/hr_dashboard_server
//     for the existing M3.2a single-send path).
//   * Audit emit — the inner pulse.CreateInvitation writes the
//     pulse_invitations row; the request_id we pass is bound as
//     app.request_id on every per-recipient tx so all N sends
//     share a single batchId (design §7.3). No write_attempts row
//     is emitted for pulse_invite — the pulse_invitations row IS
//     the record.

// BulkPulseScope mirrors the API's `scope` field.
type BulkPulseScope string

const (
	BulkScopeOne      BulkPulseScope = "one"
	BulkScopeSelected BulkPulseScope = "selected"
	BulkScopeAll      BulkPulseScope = "all"
)

// BulkSendPulsesInput is the service-layer payload.
//
// TeamID is the lead's person id (M4.1 A1 binding). ActorID must
// equal TeamID — the handler refuses the call otherwise, and this
// service double-checks at the membership probe layer (any
// non-member RecipientID surfaces as a uniform deny without
// disclosing whose team it belongs to).
//
// RequestID is the audit-layer batch identifier; the bulk handler
// supplies the outer HTTP request's id so the response's
// `batchId` matches the audit context bound on each per-recipient
// tx.
type BulkSendPulsesInput struct {
	ActorID      uuid.UUID
	TeamID       uuid.UUID
	RequestID    uuid.UUID
	Scope        BulkPulseScope
	RecipientIDs []uuid.UUID
	TemplateID   uuid.UUID
	EventLabel   string
	EventDate    time.Time
}

// BulkSendPulsesResult is the per-recipient outcome. Either Sent
// is non-empty (successful invite ids) OR Failed is non-empty.
// Both can be partially populated for partial-success batches.
type BulkSendPulsesResult struct {
	BatchID uuid.UUID
	Sent    []BulkSendRecipientSent
	Failed  []BulkSendRecipientFailed
}

type BulkSendRecipientSent struct {
	PersonID     uuid.UUID
	InvitationID uuid.UUID
	// PreviewURL is non-empty only when the configured pulse
	// mailer is preview-capable AND the runtime gate permits.
	// In production this stays empty.
	PreviewURL string
}

type BulkSendRecipientFailed struct {
	PersonID uuid.UUID
	Reason   string // short machine-readable token: "mailer_error", "invalid_input", "not_assigned"
	Message  string // short human-readable detail; never includes raw tokens
}

// ErrBulkInvalidInput is the service-level shape error: scope
// mismatch, empty selection, non-member id under scope=selected,
// event-field mismatch. The handler maps to 400.
var ErrBulkInvalidInput = errors.New("team: bulk pulse invalid input")

// BulkSendPulses runs the fan-out. Membership probes use a single
// tx as the migration role-equivalent (we re-use the team-package's
// runTx with team_view purpose for the lookup phase, then loop
// CreateInvitation outside of any wrapping tx — each per-recipient
// call manages its own tx via the pulse package's runTx).
//
// Failure ordering: a scope-resolution failure (invalid input,
// no eligible recipients) returns an error from this function.
// Once fan-out begins, per-recipient errors land in Result.Failed
// and the function returns nil even when some recipients failed.
// The handler renders sent[] and failed[] from the result.
func BulkSendPulses(
	ctx context.Context,
	pool *pgxpool.Pool,
	inviteSvc *pulse.InviteService,
	in BulkSendPulsesInput,
) (*BulkSendPulsesResult, error) {
	if in.ActorID == uuid.Nil || in.TeamID == uuid.Nil || in.RequestID == uuid.Nil {
		return nil, fmt.Errorf("%w: ActorID + TeamID + RequestID required", ErrInvalidInput)
	}
	if in.ActorID != in.TeamID {
		// Handler should have already enforced this; defense in
		// depth here returns uniform deny.
		return nil, ErrUniformNotFound
	}
	if in.TemplateID == uuid.Nil {
		return nil, fmt.Errorf("%w: templateId required", ErrBulkInvalidInput)
	}
	if inviteSvc == nil {
		return nil, fmt.Errorf("team: BulkSendPulses requires non-nil pulse invite service")
	}

	// Resolve recipients up-front. Every scope ends with a
	// concrete slice of uuids the fan-out loops over. The
	// resolution runs as a single team_view-bound tx so the
	// membership probes share an actor context (mirrors how
	// kudos / pulse aggregate read membership).
	recipients, resolveErr := resolveBulkRecipients(ctx, pool, in)
	if resolveErr != nil {
		return nil, resolveErr
	}
	if len(recipients) == 0 {
		// scope=all on an empty team is the only path that lands
		// here legitimately; one/selected reject empty earlier in
		// resolveBulkRecipients. Return a non-error empty result.
		return &BulkSendPulsesResult{BatchID: in.RequestID}, nil
	}

	out := &BulkSendPulsesResult{BatchID: in.RequestID}

	for _, recipientID := range recipients {
		// Each per-recipient call is its own tx (pulse.runTx).
		// We pass in.RequestID so all N tx-local bindings share
		// the same audit id. Per-recipient failure is captured
		// into Failed without aborting the loop.
		res, sendErr := inviteSvc.CreateInvitation(ctx, in.ActorID, pulse.CreateInvitationInput{
			ContractorID: recipientID,
			TemplateID:   in.TemplateID,
			EventLabel:   in.EventLabel,
			EventDate:    in.EventDate,
			RequestID:    in.RequestID,
		})
		if sendErr != nil {
			out.Failed = append(out.Failed, classifyBulkFailure(recipientID, sendErr))
			continue
		}
		out.Sent = append(out.Sent, BulkSendRecipientSent{
			PersonID:     recipientID,
			InvitationID: res.Invitation.ID,
			PreviewURL:   res.PreviewURL,
		})
	}

	return out, nil
}

// resolveBulkRecipients turns (scope, recipientIds, teamID) into
// a concrete uuid slice. Each scope has its own contract:
//
//   scope=one      — exactly one recipientId; must be active
//                    contractor on team. Non-member → uniform 404.
//   scope=selected — >=1 ids, dedup'd; every id must be active
//                    contractor on team. ANY non-member or empty
//                    after dedup → ErrBulkInvalidInput (the lead
//                    already knows the team boundary so this is
//                    NOT 404).
//   scope=all      — server-derived; ignores recipientIds.
//
// The membership probe runs in a single tx so the team_view
// purpose binding (matching M4.1's read pattern) is consistent.
func resolveBulkRecipients(ctx context.Context, pool *pgxpool.Pool, in BulkSendPulsesInput) ([]uuid.UUID, error) {
	var out []uuid.UUID
	err := runTx(ctx, pool, in.ActorID, "team_view", in.RequestID, func(tx pgx.Tx) error {
		switch in.Scope {
		case BulkScopeOne:
			if len(in.RecipientIDs) != 1 {
				return fmt.Errorf("%w: scope=one requires exactly one recipientId", ErrBulkInvalidInput)
			}
			ok, err := isActiveContractorOf(ctx, tx, in.RecipientIDs[0], in.TeamID)
			if err != nil {
				return err
			}
			if !ok {
				// Non-member under scope=one collapses to uniform
				// 404 (the lead probed a specific id; we don't
				// confirm whether it exists on another team).
				return ErrUniformNotFound
			}
			out = []uuid.UUID{in.RecipientIDs[0]}
			return nil

		case BulkScopeSelected:
			if len(in.RecipientIDs) == 0 {
				return fmt.Errorf("%w: scope=selected requires recipientIds", ErrBulkInvalidInput)
			}
			seen := make(map[uuid.UUID]struct{}, len(in.RecipientIDs))
			deduped := make([]uuid.UUID, 0, len(in.RecipientIDs))
			for _, id := range in.RecipientIDs {
				if id == uuid.Nil {
					return fmt.Errorf("%w: recipientId must not be empty", ErrBulkInvalidInput)
				}
				if _, ok := seen[id]; ok {
					continue
				}
				seen[id] = struct{}{}
				deduped = append(deduped, id)
			}
			// Membership probe for every id (after dedup).
			for _, id := range deduped {
				ok, err := isActiveContractorOf(ctx, tx, id, in.TeamID)
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("%w: recipient %s is not an active contractor on this team", ErrBulkInvalidInput, id)
				}
			}
			out = deduped
			return nil

		case BulkScopeAll:
			// Server-derived: every active contractor under the
			// lead. recipientIds (if any) are ignored.
			rows, err := tx.Query(ctx, `
				SELECT p.id
				  FROM relationships r
				  JOIN people p ON p.id = r.contractor_id
				 WHERE r.lead_id        = $1
				   AND r.ended_at  IS NULL
				   AND r.redacted_at IS NULL
				   AND p.auth_active = true
				   AND p.role = 'contractor'
				 ORDER BY lower(p.display_name)`,
				in.TeamID,
			)
			if err != nil {
				return fmt.Errorf("team: load all contractors: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var id uuid.UUID
				if err := rows.Scan(&id); err != nil {
					return fmt.Errorf("team: scan contractor id: %w", err)
				}
				out = append(out, id)
			}
			return rows.Err()

		default:
			return fmt.Errorf("%w: scope must be one|selected|all", ErrBulkInvalidInput)
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// classifyBulkFailure maps an InviteService.CreateInvitation
// error into a per-recipient failed-row entry. The Reason token
// is a coarse category the UI can switch on; Message is the
// short human detail.
func classifyBulkFailure(personID uuid.UUID, err error) BulkSendRecipientFailed {
	out := BulkSendRecipientFailed{PersonID: personID, Reason: "mailer_error", Message: err.Error()}
	if errors.Is(err, pulse.ErrNotAssignedContractor) {
		out.Reason = "not_assigned"
		out.Message = "Recipient is not an active contractor on this team."
		return out
	}
	if errors.Is(err, pulse.ErrInvalidInvitationInput) {
		out.Reason = "invalid_input"
		// Strip the wrapped prefix so the message is concise.
		out.Message = err.Error()
		return out
	}
	return out
}

// isActiveContractorOf is the membership probe used by
// scope=one / scope=selected. Returns (true, nil) when the id
// is an active contractor under the team's lead; (false, nil) on
// miss; (false, err) on DB error.
func isActiveContractorOf(ctx context.Context, tx pgx.Tx, personID, teamID uuid.UUID) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM relationships r
			  JOIN people p ON p.id = r.contractor_id
			 WHERE r.lead_id        = $1
			   AND r.contractor_id  = $2
			   AND r.ended_at  IS NULL
			   AND r.redacted_at IS NULL
			   AND p.auth_active  = true
			   AND p.role         = 'contractor'
		)`, teamID, personID,
	).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("team: bulk membership probe: %w", err)
	}
	return ok, nil
}
