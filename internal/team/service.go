package team

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
)

// ReadOwnPodAudited is the entry point for GET /api/team —
// the self-scoped variant. The actor's role + active
// relationships drive resolution:
//
//   - role=lead         → actor is the team's lead; teamId =
//                         actor.id; members include the lead
//                         + every active contractor of theirs.
//   - role=contractor   → actor's most-recently-started active
//                         lead defines the team; teamId =
//                         lead.id; members include the lead +
//                         all active sibling contractors.
//                         No active lead → NoActiveTeam Pod.
//
// Self-scoped reads NEVER 404 on "no team" — the lead-without-
// contractors case returns a Pod with just the lead in
// Members; the contractor-without-lead case returns a Pod with
// NoActiveTeam=true and the actor as the only Member.
//
// Audit shape (A3): one team_view auth + delivery pair per
// fetch, record_type='team', record_id=teamId. NoActiveTeam
// returns a pod with TeamID=uuid.Nil; in that case the audit
// row uses the actor's own id as the record_id (a sentinel that
// keeps the audit row valid without claiming a real teamId).
func ReadOwnPodAudited(ctx context.Context, pool *pgxpool.Pool, in PodInput) (*Pod, error) {
	if in.ActorID == uuid.Nil || in.RequestID == uuid.Nil {
		return nil, fmt.Errorf("%w: ActorID + RequestID required", ErrInvalidInput)
	}
	return readPodAudited(ctx, pool, in, false)
}

// ReadExplicitPodAudited is the entry point for
// GET /api/teams/{teamId}. PodInput.TeamID MUST be non-Nil
// (the handler decodes it from the path). The service
// resolves the actor's own team and refuses any mismatch with
// uniform 404. The audit row pair carries the supplied teamId
// (not the actor's resolved teamId) so denied explicit reads
// audit under the id the caller probed — mirrors M4.3's
// `client_view` deny-shape (the audit row pinpoints which
// teamId was probed).
//
// Denied paths emit a single team_view auth row with
// decision=deny_no_grant and NO delivery row, per the §11.6
// contract.
func ReadExplicitPodAudited(ctx context.Context, pool *pgxpool.Pool, in PodInput) (*Pod, error) {
	if in.ActorID == uuid.Nil || in.RequestID == uuid.Nil {
		return nil, fmt.Errorf("%w: ActorID + RequestID required", ErrInvalidInput)
	}
	if in.TeamID == uuid.Nil {
		return nil, fmt.Errorf("%w: TeamID required", ErrInvalidInput)
	}
	return readPodAudited(ctx, pool, in, true)
}

// readPodAudited is the common audited-fetch routine. The
// explicit flag controls the deny posture: when explicit is
// true and the actor's resolved teamId doesn't match
// in.TeamID, the result is a uniform 404 deny. When explicit
// is false, the resolver returns whatever the actor's own
// team is (including the NoActiveTeam shape).
//
// The audit boundary is the audit.ReadRecord wrapper: one
// auth row + (on allow) one delivery row per call. The fetch
// closure does the actual DB work, all under purpose
// team_view.
func readPodAudited(ctx context.Context, pool *pgxpool.Pool, in PodInput, explicit bool) (*Pod, error) {
	var loaded *Pod
	var loadErr error

	// recordID for the audit row: the supplied teamId on
	// explicit reads (so deny rows pin the probed id), or
	// actor.id on self-reads (sentinel for "this actor's
	// own page"). NoActiveTeam self-reads keep actor.id as
	// the record_id — there's no real teamId, and the audit
	// table column is NOT NULL.
	auditRecordID := in.ActorID
	if explicit {
		auditRecordID = in.TeamID
	}

	decide := func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) {
		pod, err := resolvePodForActor(ctx, pool, in, explicit)
		if err != nil {
			if errors.Is(err, ErrUniformNotFound) {
				return audit.DenyNoGrant, audit.DeciderExtras{}, nil
			}
			loadErr = err
			return "", audit.DeciderExtras{}, err
		}
		loaded = pod
		return audit.Allow, audit.DeciderExtras{}, nil
	}
	fetch := func(_ context.Context) (audit.Outcome, []byte, error) {
		return audit.Delivered, nil, nil
	}

	req := audit.ReadRequest{
		ActorID:     in.ActorID,
		PurposeName: "team_view",
		RequestID:   in.RequestID,
		RecordType:  "team",
		RecordID:    auditRecordID,
	}
	res, err := audit.ReadRecord(ctx, pool, req, decide, fetch)
	if loadErr != nil {
		return nil, loadErr
	}
	if err != nil {
		return nil, fmt.Errorf("team: audited team read: %w", err)
	}
	if res == nil || !res.Decision.IsAllow() {
		return nil, ErrUniformNotFound
	}
	if loaded == nil {
		return nil, fmt.Errorf("team: audited read: allow without payload")
	}
	return loaded, nil
}

// resolvePodForActor does the full membership + roster build,
// all inside a single tx under purpose=team_view. The flow:
//
//  1. Look up the actor's role from `people`. This is a cheap
//     existence check that also confirms the actor is auth-
//     active; an unknown actor falls through to uniform 404.
//  2. Resolve the team:
//       * lead → team = actor itself
//       * contractor → team = active lead (most-recently
//         started); no lead → NoActiveTeam pod
//       * other role → uniform 404 (only leads and
//         contractors have a team surface in v1)
//  3. For explicit reads, refuse any mismatch with the resolved
//     teamId.
//  4. Load the roster: lead + active contractors (lead view) or
//     lead + active siblings (contractor view), joined to
//     person_profiles for the card fields.
//  5. Resolve team_name from the lead's person_profiles row,
//     falling back to "{lead first name}'s Pod".
func resolvePodForActor(ctx context.Context, pool *pgxpool.Pool, in PodInput, explicit bool) (*Pod, error) {
	var pod *Pod
	err := runTx(ctx, pool, in.ActorID, "team_view", in.RequestID, func(tx pgx.Tx) error {
		actorRow, err := loadActor(ctx, tx, in.ActorID)
		if err != nil {
			return err
		}

		var leadID uuid.UUID
		var noActiveTeam bool
		switch actorRow.Role {
		case "lead":
			leadID = in.ActorID
		case "contractor":
			leadID, err = lookupActiveLeadFor(ctx, tx, in.ActorID)
			if err != nil {
				return err
			}
			if leadID == uuid.Nil {
				// No active lead. For the explicit-team variant,
				// any teamId the caller supplied is a mismatch
				// and collapses to 404 (per §7 + the §10
				// "post-team states" row).
				if explicit {
					return ErrUniformNotFound
				}
				// Self-scoped: return the §4.2 "no active lead"
				// shape. Member is just the actor themselves so
				// the contractor sees their own identity slice
				// on the page even when no team is rendered.
				noActiveTeam = true
				leadID = uuid.Nil
			}
		default:
			// Other roles (policy_owner) have no team surface
			// in v1.
			return ErrUniformNotFound
		}

		// Explicit-team mismatch check. NOTE: the no-active-team
		// branch above already short-circuited explicit reads
		// to 404; this branch handles the "I have a team, but
		// you probed a different teamId" case.
		if explicit && leadID != in.TeamID {
			return ErrUniformNotFound
		}

		if noActiveTeam {
			// Build a self-only pod. The actor is the sole
			// member; there is no lead row and no team_name.
			selfMember, err := loadMemberByID(ctx, tx, in.ActorID, false)
			if err != nil {
				return err
			}
			pod = &Pod{
				TeamID:       uuid.Nil,
				TeamName:     "",
				NoActiveTeam: true,
				Members:      []Member{selfMember},
				MemberCount:  1,
			}
			return nil
		}

		// Build the roster. Pull the lead row first so we have
		// the lead's display name + profile fields for the
		// team_name fallback.
		leadMember, err := loadMemberByID(ctx, tx, leadID, true)
		if err != nil {
			return err
		}

		contractorMembers, err := loadActiveContractorsOf(ctx, tx, leadID)
		if err != nil {
			return err
		}

		// Sort contractors alphabetically by display name (case-
		// insensitive, locale-naive). Lead is pinned to the top
		// outside the sorted slice.
		sort.SliceStable(contractorMembers, func(i, j int) bool {
			return strings.ToLower(contractorMembers[i].DisplayName) <
				strings.ToLower(contractorMembers[j].DisplayName)
		})

		members := make([]Member, 0, 1+len(contractorMembers))
		members = append(members, leadMember)
		members = append(members, contractorMembers...)

		teamName, err := loadTeamName(ctx, tx, leadID, leadMember.DisplayName)
		if err != nil {
			return err
		}

		pod = &Pod{
			TeamID:      leadID,
			TeamName:    teamName,
			Lead:        leadMember,
			Members:     members,
			MemberCount: len(members),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return pod, nil
}

// ---- DB loaders ----

type actorRow struct {
	PersonID uuid.UUID
	Role     string
}

// loadActor reads the actor's identity slice — id + role +
// auth-active flag. An unknown / inactive actor collapses to
// uniform 404 so callers can't probe the people table by
// supplying random UUIDs.
func loadActor(ctx context.Context, tx pgx.Tx, actorID uuid.UUID) (actorRow, error) {
	var (
		role       string
		authActive bool
	)
	err := tx.QueryRow(ctx, `
		SELECT role::text, auth_active
		  FROM people
		 WHERE id = $1`,
		actorID,
	).Scan(&role, &authActive)
	if errors.Is(err, pgx.ErrNoRows) {
		return actorRow{}, ErrUniformNotFound
	}
	if err != nil {
		return actorRow{}, fmt.Errorf("team: load actor: %w", err)
	}
	if !authActive {
		return actorRow{}, ErrUniformNotFound
	}
	return actorRow{PersonID: actorID, Role: role}, nil
}

// lookupActiveLeadFor returns the contractor's currently-
// active lead (most-recently started, in case of overlap).
// Returns uuid.Nil when no active lead exists. relationships
// rows with `ended_at IS NULL AND redacted_at IS NULL` define
// active stewardship.
func lookupActiveLeadFor(ctx context.Context, tx pgx.Tx, contractorID uuid.UUID) (uuid.UUID, error) {
	var leadID uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT r.lead_id
		  FROM relationships r
		  JOIN people lead ON lead.id = r.lead_id
		 WHERE r.contractor_id = $1
		   AND r.ended_at IS NULL
		   AND r.redacted_at IS NULL
		   AND lead.role = 'lead'
		   AND lead.auth_active = true
		 ORDER BY r.started_at DESC
		 LIMIT 1`,
		contractorID,
	).Scan(&leadID)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("team: lookup active lead: %w", err)
	}
	return leadID, nil
}

// loadActiveContractorsOf returns every active contractor
// under the supplied lead, projected into the roster Member
// shape. RLS already gates which rows the actor can see; the
// membership predicate (relationships.ended_at IS NULL) is
// repeated here so the slice has explicit intent.
func loadActiveContractorsOf(ctx context.Context, tx pgx.Tx, leadID uuid.UUID) ([]Member, error) {
	rows, err := tx.Query(ctx, `
		SELECT p.id, p.display_name,
		       COALESCE(pp.position_title, ''),
		       COALESCE(pp.current_location, ''),
		       COALESCE(pp.hometown, ''),
		       pp.hire_date,
		       COALESCE(pp.profile_photo_url, '')
		  FROM relationships r
		  JOIN people p ON p.id = r.contractor_id
		  LEFT JOIN person_profiles pp
		    ON pp.person_id = p.id
		   AND pp.redacted_at IS NULL
		 WHERE r.lead_id        = $1
		   AND r.ended_at  IS NULL
		   AND r.redacted_at IS NULL
		   AND p.auth_active = true
		   AND p.role = 'contractor'`,
		leadID,
	)
	if err != nil {
		return nil, fmt.Errorf("team: load active contractors: %w", err)
	}
	defer rows.Close()

	var members []Member
	for rows.Next() {
		m, err := scanMemberRow(rows, false)
		if err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("team: iterate contractors: %w", err)
	}
	return members, nil
}

// loadMemberByID materialises one Member by id, joining
// people + person_profiles. Used for the lead row (where
// isLead=true) and the contractor-self row in the
// NoActiveTeam branch (isLead=false).
func loadMemberByID(ctx context.Context, tx pgx.Tx, id uuid.UUID, isLead bool) (Member, error) {
	row := tx.QueryRow(ctx, `
		SELECT p.id, p.display_name,
		       COALESCE(pp.position_title, ''),
		       COALESCE(pp.current_location, ''),
		       COALESCE(pp.hometown, ''),
		       pp.hire_date,
		       COALESCE(pp.profile_photo_url, '')
		  FROM people p
		  LEFT JOIN person_profiles pp
		    ON pp.person_id = p.id
		   AND pp.redacted_at IS NULL
		 WHERE p.id = $1
		   AND p.auth_active = true`,
		id,
	)
	m, err := scanMemberRow(row, isLead)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Member{}, ErrUniformNotFound
		}
		return Member{}, err
	}
	return m, nil
}

// scanMemberRow scans a (people + person_profiles) row into a
// Member, computing TenureDays from hire_date. The row signature
// here is the lowest-common-denominator between pgx.Row and a
// row returned from a Query loop — both expose Scan(...).
type rowScanner interface {
	Scan(dest ...any) error
}

func scanMemberRow(r rowScanner, isLead bool) (Member, error) {
	var (
		id            uuid.UUID
		displayName   string
		positionTitle string
		currentLoc    string
		hometown      string
		hireDate      *time.Time
		photoURL      string
	)
	if err := r.Scan(&id, &displayName, &positionTitle, &currentLoc, &hometown, &hireDate, &photoURL); err != nil {
		return Member{}, err
	}
	m := Member{
		PersonID:        id,
		DisplayName:     displayName,
		PositionTitle:   positionTitle,
		CurrentLocation: currentLoc,
		Hometown:        hometown,
		HireDate:        hireDate,
		ProfilePhotoURL: photoURL,
		IsLead:          isLead,
	}
	if hireDate != nil {
		days := int(time.Since(*hireDate).Hours() / 24)
		if days < 0 {
			days = 0
		}
		m.TenureDays = &days
	}
	return m, nil
}

// loadTeamName reads the lead's team_name from person_profiles.
// Empty / NULL falls back to "{lead first name}'s Pod" per the
// §3.2 binding. The fallback computation lives here so callers
// don't reimplement it; the wire shape carries the resolved
// string, not a sentinel.
func loadTeamName(ctx context.Context, tx pgx.Tx, leadID uuid.UUID, leadDisplayName string) (string, error) {
	var teamName *string
	err := tx.QueryRow(ctx, `
		SELECT team_name
		  FROM person_profiles
		 WHERE person_id = $1
		   AND redacted_at IS NULL`,
		leadID,
	).Scan(&teamName)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("team: load team_name: %w", err)
	}
	if teamName != nil && strings.TrimSpace(*teamName) != "" {
		return strings.TrimSpace(*teamName), nil
	}
	return defaultPodName(leadDisplayName), nil
}

// defaultPodName turns "Madison Crane" into "Madison's Pod".
// Empty / single-token names degrade gracefully: "Madison"
// stays "Madison's Pod"; "" becomes "Pod" (no leading
// apostrophe-S on an empty stem).
func defaultPodName(displayName string) string {
	trimmed := strings.TrimSpace(displayName)
	if trimmed == "" {
		return "Pod"
	}
	first := strings.Fields(trimmed)[0]
	return first + "'s Pod"
}
