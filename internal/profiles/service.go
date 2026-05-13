package profiles

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
)

// ---- Public service surface ----

// ReadMyProfile returns the actor's own profile. If no
// person_profiles row exists yet, returns an empty Profile
// shape with the person's display_name + role populated so
// the UI can render an empty-state CTA. No row is created
// from a read (A11 — empty state is a render concern, not a
// DB-side effect).
//
// Purpose: bio_view. Self-reads do not emit an audit row
// in v1 (A5 binding).
func ReadMyProfile(ctx context.Context, pool *pgxpool.Pool, actorID, requestID uuid.UUID) (*Profile, error) {
	if actorID == uuid.Nil || requestID == uuid.Nil {
		return nil, fmt.Errorf("%w: ActorID + RequestID required", ErrInvalidInput)
	}
	var out *Profile
	err := runTx(ctx, pool, actorID, "bio_view", requestID, func(tx pgx.Tx) error {
		p, err := loadProfile(ctx, tx, actorID)
		if err != nil {
			return err
		}
		p.Editable = true
		out = p
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateMyProfile upserts the actor's own profile row. The
// payload uses pointer fields so the service can distinguish
// "field omitted from PATCH" (no-op) from "field set to empty
// string" (clear / store NULL).
//
// Behaviour:
//   - If no row exists, INSERT one with the supplied fields.
//     Omitted fields default to NULL (or false for phone
//     visibility).
//   - If a row exists, UPDATE only the supplied fields.
//
// The DB trigger writes one history row on each INSERT and
// each UPDATE automatically (A6); the service does not write
// history itself.
//
// Purpose: bio_write. Validations:
//   - profile_photo_url: validated via validateProfilePhotoURL
//     (A3 allowlist).
//   - about_me: DB CHECK ≤4000; service surfaces a friendlier
//     400 before the DB sees it.
//   - hire_date: parsed as YYYY-MM-DD if non-empty.
func UpdateMyProfile(ctx context.Context, pool *pgxpool.Pool, in UpdateProfileInput) (*Profile, error) {
	if in.ActorID == uuid.Nil || in.RequestID == uuid.Nil {
		return nil, fmt.Errorf("%w: ActorID + RequestID required", ErrInvalidInput)
	}

	// Service-layer validation BEFORE any DB work. Each
	// validator returns the normalised value (e.g. trimmed
	// photo URL) or wraps ErrInvalidInput.
	var normalisedPhotoURL *string
	if in.ProfilePhotoURL != nil {
		v, err := validateProfilePhotoURL(*in.ProfilePhotoURL)
		if err != nil {
			return nil, err
		}
		normalisedPhotoURL = &v
	}
	if in.AboutMe != nil && len(*in.AboutMe) > 4000 {
		return nil, fmt.Errorf("%w: about_me exceeds 4000-char limit", ErrInvalidInput)
	}
	if in.Phone != nil && len(*in.Phone) > 64 {
		return nil, fmt.Errorf("%w: phone exceeds 64-char limit", ErrInvalidInput)
	}
	// Team name: design body §2.2.1 caps the UI at 60 chars
	// (DB CHECK allows up to 80). The service mirrors the
	// 60-char UI cap so a hand-crafted PATCH doesn't slip a
	// 75-char string past the form.
	if in.TeamName != nil {
		trimmed := strings.TrimSpace(*in.TeamName)
		if len(trimmed) > 60 {
			return nil, fmt.Errorf("%w: team_name exceeds 60-char limit", ErrInvalidInput)
		}
	}
	var normalisedHireDate *time.Time
	var hireDateNullify bool
	if in.HireDate != nil {
		s := strings.TrimSpace(*in.HireDate)
		if s == "" {
			hireDateNullify = true
		} else {
			d, err := time.Parse("2006-01-02", s)
			if err != nil {
				return nil, fmt.Errorf("%w: hire_date must be YYYY-MM-DD", ErrInvalidInput)
			}
			normalisedHireDate = &d
		}
	}

	var out *Profile
	err := runTx(ctx, pool, in.ActorID, "bio_write", in.RequestID, func(tx pgx.Tx) error {
		// Probe whether a row exists. We do the probe inside
		// the same tx so a concurrent insert from another
		// session can't race us into a double-INSERT.
		var exists bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM person_profiles WHERE person_id = $1)`,
			in.ActorID,
		).Scan(&exists); err != nil {
			return fmt.Errorf("profiles: probe existence: %w", err)
		}

		if !exists {
			// INSERT path. Treat every non-nil pointer as the
			// initial value; nil pointers default to NULL / false.
			if err := insertProfile(ctx, tx, in, normalisedPhotoURL, normalisedHireDate); err != nil {
				return err
			}
		} else {
			// UPDATE path. Build a dynamic SET clause covering
			// only the supplied fields. `updated_at` and
			// `updated_by` are always written so the trigger
			// captures the actor on every history row.
			if err := updateProfile(ctx, tx, in, normalisedPhotoURL, normalisedHireDate, hireDateNullify); err != nil {
				return err
			}
		}

		p, err := loadProfile(ctx, tx, in.ActorID)
		if err != nil {
			return err
		}
		p.Editable = true
		out = p
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReadPersonProfile reads a profile by personID for a non-self
// actor (lead reading a contractor) OR for self (subject
// reading own).
//
//   - Self-read (personID == actorID): returns the full
//     Profile shape with Phone populated. Editable=true. No
//     audit row in v1.
//
//   - Lead read (personID != actorID): the relationships-based
//     RLS on person_profiles gates visibility; if the actor
//     does not lead the target (or did not historically lead
//     them), the SELECT returns zero rows and the function
//     returns ErrUniformNotFound. On success, the returned
//     Profile has been passed through LeadProjection() —
//     Phone is dropped unless `phone_visible_to_lead=true`,
//     and Editable=false. Audited per A8 (see
//     ReadPersonProfileAudited for the wrapped variant).
func ReadPersonProfile(ctx context.Context, pool *pgxpool.Pool, actorID, requestID, personID uuid.UUID) (*Profile, error) {
	if actorID == uuid.Nil || requestID == uuid.Nil || personID == uuid.Nil {
		return nil, fmt.Errorf("%w: ActorID + RequestID + PersonID required", ErrInvalidInput)
	}
	isSelf := actorID == personID
	var out *Profile
	err := runTx(ctx, pool, actorID, "bio_view", requestID, func(tx pgx.Tx) error {
		p, err := loadProfile(ctx, tx, personID)
		if err != nil {
			return err
		}
		// loadProfile returns a synthetic "no row" Profile
		// (HasRow=false) when no person_profiles row exists.
		// But it also returns one for cross-lead-without-grant
		// reads if the joined people row is visible (it is
		// — people RLS is global SELECT for the app role).
		// Distinguish these two cases by re-probing under RLS:
		// if a profile row exists for personID AND we still
		// didn't load it, then RLS hid it from us (lead
		// without a relationship) — emit uniform 404.
		if !isSelf && !p.HasRow {
			// Probe via a separate query to see whether the
			// row is actually missing or just RLS-hidden.
			// Both paths return ErrUniformNotFound; the
			// distinction is the audit decision (allow vs
			// deny_no_grant) handled by the audited wrapper.
			var rowExistsForSomeone bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM person_profiles WHERE person_id = $1)`,
				personID,
			).Scan(&rowExistsForSomeone); err != nil {
				return fmt.Errorf("profiles: probe lead-read existence: %w", err)
			}
			// app role's SELECT under bio_view is RLS-gated; if
			// the probe with the same actor context above
			// returned false BUT a row exists when checked from
			// migration-role context, we'd know the RLS hid it.
			// Here we're already in the app-role tx, so the
			// probe runs under the same RLS — it can't tell us
			// the row exists.
			//
			// The honest semantic for the audited wrapper is:
			// "loadProfile returned HasRow=false AND personID
			// is not the actor". That collapses to uniform
			// not_found. The wrapper will record
			// deny_no_grant.
			_ = rowExistsForSomeone
			return ErrUniformNotFound
		}
		p.Editable = isSelf
		if !isSelf {
			projected := p.LeadProjection()
			out = &projected
		} else {
			out = p
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReadPersonProfileAudited wraps ReadPersonProfile in the
// audit.ReadRecord two-event protocol for the LEAD read path
// (A5 / A8 binding). Self-reads are NOT audited (the user-
// supplied amendment A5 binding); the wrapper short-circuits
// to the un-audited ReadPersonProfile in that case.
//
// Audit shape (lead read only):
//   - purpose     = "bio_view"
//   - record_type = "person_profile"
//   - record_id   = personID
//   - decision    = Allow on success, DenyNoGrant on
//                   ErrUniformNotFound, Failed on infra error
//   - outcome     = Delivered on allow
//
// Returns (Profile, nil) on success, (nil, ErrUniformNotFound)
// on deny, (nil, wrapped error) on input or infra failure.
func ReadPersonProfileAudited(ctx context.Context, pool *pgxpool.Pool, actorID, requestID, personID uuid.UUID) (*Profile, error) {
	if actorID == uuid.Nil || requestID == uuid.Nil || personID == uuid.Nil {
		return nil, fmt.Errorf("%w: ActorID + RequestID + PersonID required", ErrInvalidInput)
	}
	// Self-read short-circuit: no audit boundary per A5 v1.
	if actorID == personID {
		return ReadPersonProfile(ctx, pool, actorID, requestID, personID)
	}

	var loaded *Profile
	var loadErr error
	decide := func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) {
		p, err := ReadPersonProfile(ctx, pool, actorID, requestID, personID)
		if err != nil {
			if errors.Is(err, ErrUniformNotFound) {
				return audit.DenyNoGrant, audit.DeciderExtras{}, nil
			}
			loadErr = err
			return "", audit.DeciderExtras{}, err
		}
		loaded = p
		return audit.Allow, audit.DeciderExtras{SubjectID: personID}, nil
	}
	fetch := func(_ context.Context) (audit.Outcome, []byte, error) {
		return audit.Delivered, nil, nil
	}

	req := audit.ReadRequest{
		ActorID:     actorID,
		PurposeName: "bio_view",
		RequestID:   requestID,
		RecordType:  "person_profile",
		RecordID:    personID,
		SubjectID:   personID,
	}
	res, err := audit.ReadRecord(ctx, pool, req, decide, fetch)
	if loadErr != nil {
		return nil, loadErr
	}
	if err != nil {
		return nil, fmt.Errorf("profiles: audited person-profile read: %w", err)
	}
	if res == nil || !res.Decision.IsAllow() {
		return nil, ErrUniformNotFound
	}
	if loaded == nil {
		return nil, fmt.Errorf("profiles: audited read: allow without payload")
	}
	return loaded, nil
}

// ---- loaders ----

// loadProfile reads the person_profiles row joined to the
// people identity slice + (optionally) the contractor's
// current lead's display name. Always returns a non-nil
// *Profile: when no person_profiles row exists, returns a
// shape with HasRow=false and the people-side fields
// populated, so the UI can render an empty-state CTA for
// the subject's first profile.
//
// The function is RLS-bound: if the row exists but the
// actor's `app.purpose` + `app.actor_id` don't satisfy the
// person_profiles SELECT policy, the LEFT JOIN returns NULL
// for every person_profiles column and HasRow stays false.
// Callers distinguish "row missing" from "RLS hid it" by
// the surrounding context (self-read vs. lead-read).
func loadProfile(ctx context.Context, tx pgx.Tx, personID uuid.UUID) (*Profile, error) {
	var (
		p                          Profile
		photoURL, hometown         *string
		currentLocation, timezone  *string
		positionTitle, phone       *string
		aboutMe                    *string
		hireDate                   *time.Time
		phoneVisibleToLead         *bool
		teamName                   *string
		createdAt, updatedAt       *time.Time
		updatedByPtr               *uuid.UUID
		leadName                   *string
	)
	err := tx.QueryRow(ctx, `
		SELECT
			pp.profile_photo_url, pp.hometown, pp.current_location, pp.timezone,
			pp.position_title, pp.hire_date, pp.about_me, pp.phone,
			pp.phone_visible_to_lead, pp.team_name,
			pp.created_at, pp.updated_at, pp.updated_by,
			p.display_name, p.role::text,
			(SELECT lp.display_name
			   FROM relationships r
			   JOIN people lp ON lp.id = r.lead_id
			  WHERE r.contractor_id = p.id
			    AND r.ended_at IS NULL
			    AND r.redacted_at IS NULL
			    AND lp.role = 'lead'
			    AND lp.auth_active = true
			  ORDER BY r.started_at DESC
			  LIMIT 1) AS lead_display_name
		FROM people p
		LEFT JOIN person_profiles pp ON pp.person_id = p.id
		WHERE p.id = $1`, personID,
	).Scan(
		&photoURL, &hometown, &currentLocation, &timezone,
		&positionTitle, &hireDate, &aboutMe, &phone,
		&phoneVisibleToLead, &teamName,
		&createdAt, &updatedAt, &updatedByPtr,
		&p.DisplayName, &p.Role,
		&leadName,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		// `people` row itself missing — caller treats this as
		// uniform 404 if non-self.
		return nil, ErrUniformNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("profiles: load profile: %w", err)
	}
	p.PersonID = personID
	if leadName != nil {
		p.LeadDisplayName = *leadName
	}

	// person_profiles fields. If createdAt is non-nil the row
	// exists; if it's nil, the LEFT JOIN matched no
	// person_profiles row and we leave HasRow=false.
	if createdAt != nil {
		p.HasRow = true
		p.ProfilePhotoURL = derefString(photoURL)
		p.Hometown = derefString(hometown)
		p.CurrentLocation = derefString(currentLocation)
		p.Timezone = derefString(timezone)
		p.PositionTitle = derefString(positionTitle)
		p.HireDate = hireDate // may be nil (column is nullable)
		p.AboutMe = derefString(aboutMe)
		p.Phone = derefString(phone)
		if phoneVisibleToLead != nil {
			p.PhoneVisibleToLead = *phoneVisibleToLead
		}
		p.TeamName = derefString(teamName)
		p.CreatedAt = *createdAt
		if updatedAt != nil {
			p.UpdatedAt = *updatedAt
		}
		if updatedByPtr != nil {
			p.UpdatedBy = *updatedByPtr
		}
	}
	return &p, nil
}

// ---- writers ----

func insertProfile(ctx context.Context, tx pgx.Tx, in UpdateProfileInput, photoURL *string, hireDate *time.Time) error {
	// updated_by + updated_at are always populated. Empty-string
	// inputs are stored as NULL via NULLIF so the storage shape
	// matches the "no value" reading in load. team_name is
	// trimmed before NULLIF so whitespace-only clears the
	// column.
	teamName := strings.TrimSpace(derefStringPtrField(in.TeamName))
	_, err := tx.Exec(ctx, `
		INSERT INTO person_profiles (
			person_id,
			profile_photo_url, hometown, current_location, timezone,
			position_title, hire_date, about_me, phone, phone_visible_to_lead,
			team_name,
			updated_at, updated_by
		) VALUES (
			$1,
			NULLIF($2, ''), NULLIF($3, ''), NULLIF($4, ''), NULLIF($5, ''),
			NULLIF($6, ''), $7, NULLIF($8, ''), NULLIF($9, ''), $10,
			NULLIF($11, ''),
			NOW(), $1
		)`,
		in.ActorID,
		derefStringPtr(photoURL),
		derefStringPtrField(in.Hometown),
		derefStringPtrField(in.CurrentLocation),
		derefStringPtrField(in.Timezone),
		derefStringPtrField(in.PositionTitle),
		hireDate,
		derefStringPtrField(in.AboutMe),
		derefStringPtrField(in.Phone),
		derefBoolPtr(in.PhoneVisibleToLead),
		teamName,
	)
	if err != nil {
		if isRLSDenialError(err) {
			return ErrUniformNotFound
		}
		return fmt.Errorf("profiles: insert: %w", err)
	}
	return nil
}

// updateProfile builds a dynamic SET clause covering only the
// supplied fields. updated_at + updated_by are always written
// so the trigger captures the actor on every history row.
func updateProfile(ctx context.Context, tx pgx.Tx, in UpdateProfileInput, photoURL *string, hireDate *time.Time, hireDateNullify bool) error {
	sets := []string{"updated_at = NOW()", "updated_by = $1"}
	args := []any{in.ActorID}
	addText := func(col string, v *string) {
		if v == nil {
			return
		}
		args = append(args, *v)
		sets = append(sets, fmt.Sprintf("%s = NULLIF($%d, '')", col, len(args)))
	}

	addText("profile_photo_url", photoURL)
	addText("hometown", in.Hometown)
	addText("current_location", in.CurrentLocation)
	addText("timezone", in.Timezone)
	addText("position_title", in.PositionTitle)
	addText("about_me", in.AboutMe)
	addText("phone", in.Phone)
	// team_name: trim before NULLIF so a whitespace-only field
	// clears the column. addText doesn't trim by itself; the
	// trim happens once here and the result rides the same
	// dynamic SET clause as the other text fields.
	if in.TeamName != nil {
		trimmed := strings.TrimSpace(*in.TeamName)
		addText("team_name", &trimmed)
	}

	if in.HireDate != nil {
		if hireDateNullify {
			sets = append(sets, "hire_date = NULL")
		} else if hireDate != nil {
			args = append(args, *hireDate)
			sets = append(sets, fmt.Sprintf("hire_date = $%d", len(args)))
		}
	}
	if in.PhoneVisibleToLead != nil {
		args = append(args, *in.PhoneVisibleToLead)
		sets = append(sets, fmt.Sprintf("phone_visible_to_lead = $%d", len(args)))
	}

	// person_id arg for the WHERE.
	args = append(args, in.ActorID)
	sql := fmt.Sprintf(`UPDATE person_profiles SET %s WHERE person_id = $%d`,
		strings.Join(sets, ", "), len(args))

	tag, err := tx.Exec(ctx, sql, args...)
	if err != nil {
		if isRLSDenialError(err) {
			return ErrUniformNotFound
		}
		return fmt.Errorf("profiles: update: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// RLS USING filtered the row out, OR the row was
		// concurrently deleted between our existence probe
		// and the UPDATE. Either collapses to uniform 404.
		return ErrUniformNotFound
	}
	return nil
}

// ---- helpers ----

func isRLSDenialError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "row-level security policy") ||
		strings.Contains(msg, "permission denied")
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefStringPtr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefStringPtrField(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefBoolPtr(p *bool) bool {
	if p == nil {
		return false
	}
	return *p
}
