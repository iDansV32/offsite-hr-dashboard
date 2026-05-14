package invites

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// LandingState is the result of ResolveTokenAndMarkSeen. The
// landing handler renders the same neutral page for every
// non-Pending state so the surface gives no oracle.
type LandingState string

const (
	LandingPending LandingState = "pending" // recipient can sign in
	LandingInvalid LandingState = "invalid" // unknown / malformed / wrong shape
	LandingExpired LandingState = "expired" // past expires_at
	LandingClaimed LandingState = "claimed" // already used
	LandingRevoked LandingState = "revoked" // inviter / admin revoked
)

// ResolveTokenAndMarkSeen hashes the supplied token, looks up the
// matching invite, and marks seen_at on the first view. Returns
// the lifecycle state for the handler to render. Every error
// classification (malformed token, no row, hash mismatch, status
// != pending) collapses into the appropriate LandingState — the
// caller doesn't get the underlying reason. The neutral copy is
// rendered by the HTTP handler.
//
// We deliberately do NOT propagate the invite's invitee email
// here — the landing page is public and we don't want anyone
// hitting random tokens to harvest email addresses by inspecting
// the page.
func ResolveTokenAndMarkSeen(ctx context.Context, pool *pgxpool.Pool, rawToken string) (LandingState, error) {
	digest, err := hashSupplied(rawToken)
	if err != nil {
		return LandingInvalid, nil
	}

	// Run as the migration role is not appropriate; we want the
	// app pool. The account_invites_select policy lets the
	// inviter / admin / invite_manager / claimed-invitee read
	// their own rows — but the landing page is UNAUTHENTICATED.
	// We need a dedicated read path.
	//
	// The simplest approach is to do the lookup outside any
	// actor binding (purpose empty). The SELECT policy then
	// returns zero rows for the anonymous actor; nothing visible.
	//
	// To make /invite/{token} work as a public landing, we use
	// the SECURITY DEFINER helper pattern: a small SQL function
	// owned by the migration role, callable by the app role,
	// that takes a token digest and returns just the lifecycle
	// shape. The function bypasses the row's SELECT policy
	// because it executes as its owner.
	//
	// For slice D we keep it inline — the lookup uses
	// pg_temp's lack of RLS isn't a thing, so instead we do a
	// SECURITY DEFINER function. Defined inline below as
	// part of the runtime call to keep slice D focused on
	// service code rather than yet another migration.
	//
	// Actually: the cleanest path is to add a thin migration-
	// level SECURITY DEFINER helper. We avoid the extra
	// migration by binding the lookup to the seed token
	// verifier service principal (PulseTokenVerifierPersonID is
	// a service person), which has open SELECT on account_invites
	// via the inviter_id / invitee_id / cap branches? No — it
	// doesn't satisfy any of those branches.
	//
	// Pragmatic choice: use a SECURITY DEFINER function added by
	// migration 036.

	var (
		id        uuid.UUID
		status    string
		expiresAt time.Time
		seenAt    *time.Time
	)
	err = pool.QueryRow(ctx, `
		SELECT id, status::text, expires_at, seen_at
		  FROM invites_lookup_by_token_digest($1)`,
		digest,
	).Scan(&id, &status, &expiresAt, &seenAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return LandingInvalid, nil
	}
	if err != nil {
		return LandingInvalid, fmt.Errorf("invites: token lookup: %w", err)
	}

	switch Status(status) {
	case StatusClaimed:
		return LandingClaimed, nil
	case StatusRevoked:
		return LandingRevoked, nil
	case StatusPending:
		// fall through
	default:
		return LandingInvalid, nil
	}
	if time.Now().UTC().After(expiresAt) {
		return LandingExpired, nil
	}

	// First view? Set seen_at. Best-effort — if the UPDATE fails
	// the landing still renders Pending.
	if seenAt == nil {
		_, _ = pool.Exec(ctx, `
			SELECT invites_mark_seen($1)`, digest,
		)
	}
	return LandingPending, nil
}

// ClaimPendingInviteByEmail is the A1 hook for the auth callback.
// Called only AFTER LookupBySubject + LinkByEmail both fail. The
// fn arg is invoked with the resolved invitee personID + invite
// id + claimed-identity id once the tx commits — letting the
// caller (auth handler) record the identity row and produce a
// session.
//
// The tx flow:
//   1. Find a pending invite whose invite_email matches
//      claimsEmail (case-insensitive) and expires_at > NOW().
//   2. INSERT person_identities with provider/subject/email.
//   3. UPDATE account_invites SET status='claimed' (RLS
//      gate via account_invites_update + purpose=
//      account_invite_claim + invitee_person_id match).
//   4. UPDATE people SET auth_active=true (RLS gate via
//      people_claim_update).
//   5. INSERT audit.write_attempts (purpose=account_invite_claim,
//      record_id=invite_id, subject_person_id=invitee_id,
//      decision=allow, outcome=created).
//
// Returns the resolved invitee person id + new identity id when
// the claim succeeds. Returns ErrUniformNotFound when nothing
// matches (the caller maps that to the neutral
// ErrIdentityNotLinked sign-in deny).
//
// Strict contract: never broaden LinkByEmail. The caller's first
// two branches keep their semantics; this is a SEPARATE third
// branch with its own gating.
func ClaimPendingInviteByEmail(
	ctx context.Context,
	pool *pgxpool.Pool,
	provider, claimsEmail, providerSubject string,
	requestID uuid.UUID,
) (personID, identityID, inviteID uuid.UUID, err error) {
	claimsEmail = strings.ToLower(strings.TrimSpace(claimsEmail))
	if claimsEmail == "" || providerSubject == "" {
		return uuid.Nil, uuid.Nil, uuid.Nil, ErrUniformNotFound
	}

	// We need to know the invitee_person_id BEFORE binding
	// app.actor_id (the claim policies use actor_id == invitee
	// match). Look it up first via the security-definer helper
	// so we don't have to assume an actor.
	var foundPerson, foundInvite uuid.UUID
	probeErr := pool.QueryRow(ctx, `
		SELECT person_id, invite_id
		  FROM invites_lookup_pending_by_email($1)`,
		claimsEmail,
	).Scan(&foundPerson, &foundInvite)
	if errors.Is(probeErr, pgx.ErrNoRows) {
		return uuid.Nil, uuid.Nil, uuid.Nil, ErrUniformNotFound
	}
	if probeErr != nil {
		return uuid.Nil, uuid.Nil, uuid.Nil, fmt.Errorf("invites: pending-by-email probe: %w", probeErr)
	}

	if requestID == uuid.Nil {
		requestID = uuid.New()
	}

	var newIdentityID uuid.UUID
	txErr := runTx(ctx, pool, foundPerson, "account_invite_claim", requestID, func(tx pgx.Tx) error {
		// 1. Create the person_identity. The
		//    person_identities_app_insert policy is permissive
		//    (USING true / WITH CHECK true for hr_dashboard_app
		//    — see migration 010). The person_id binding is the
		//    invitee we just looked up.
		newIdentityID = uuid.New()
		_, err := tx.Exec(ctx, `
			INSERT INTO person_identities
				(id, provider, provider_subject, person_id, email, email_verified, last_seen_at)
			VALUES ($1, $2, $3, $4, $5, true, NOW())`,
			newIdentityID, provider, providerSubject, foundPerson, claimsEmail,
		)
		if err != nil {
			return fmt.Errorf("invites: insert identity: %w", err)
		}

		// 2. Mark the invite claimed. The
		//    account_invites_update USING permits the
		//    invitee-self-flip branch when purpose=
		//    account_invite_claim. We update only the
		//    lifecycle columns; the WITH CHECK is the same
		//    predicate so it auto-passes.
		tag, err := tx.Exec(ctx, `
			UPDATE account_invites
			   SET status = 'claimed',
			       claimed_at = NOW(),
			       claimed_identity = $2
			 WHERE id = $1 AND status = 'pending'`,
			foundInvite, newIdentityID,
		)
		if err != nil {
			return fmt.Errorf("invites: mark claimed: %w", err)
		}
		if tag.RowsAffected() == 0 {
			// Race: someone else claimed / revoked between probe
			// and tx. Uniform deny.
			return ErrUniformNotFound
		}

		// 3. Flip people.auth_active. The people_claim_update
		//    policy gates this on actor=invitee + purpose=claim;
		//    we satisfy both.
		_, err = tx.Exec(ctx, `
			UPDATE people SET auth_active = true
			 WHERE id = $1 AND auth_active = false`,
			foundPerson,
		)
		if err != nil {
			return fmt.Errorf("invites: flip auth_active: %w", err)
		}

		// 4. Audit row.
		_, err = tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type,
				 record_id, subject_person_id, decision, outcome)
			VALUES
				($1, $2, 'account_invite_claim', 'account_invite',
				 $3, $4, 'allow', 'created')`,
			requestID, foundPerson, foundInvite, foundPerson,
		)
		if err != nil {
			return fmt.Errorf("invites: claim audit: %w", err)
		}
		return nil
	})
	if txErr != nil {
		return uuid.Nil, uuid.Nil, uuid.Nil, txErr
	}
	return foundPerson, newIdentityID, foundInvite, nil
}
