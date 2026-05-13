package team

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
)

// kudos.go — M4.1 slice D.
//
// The team-page kudos thread. Three operations:
//
//   - ListKudos       — paged GET of a team's kudos thread.
//                       Audited as one team_view auth+delivery
//                       pair per fetch (A3 binding — the
//                       standalone kudos thread audits under
//                       team_view, not a separate purpose).
//   - CreateKudos     — POST a new kudos. One write_attempts
//                       row per call, purpose team_kudos_write,
//                       outcome `created`. Membership +
//                       mention validation up front.
//   - TombstoneKudos  — DELETE a kudos. One write_attempts row
//                       per call, purpose team_kudos_write,
//                       outcome `redacted`. Author may tombstone
//                       their own post any time; lead may
//                       tombstone any post in their team. A2
//                       is binding — no body edits, no DELETE
//                       SQL, no edited_at writes.
//
// All three honour the team-membership boundary. Cross-team
// attempts collapse to uniform 404 (ErrUniformNotFound) so the
// caller can't probe for the existence of another team's
// thread. The single 403 case — a same-team member who's
// neither the author nor the lead trying to tombstone a peer's
// post — uses ErrForbidden so the API layer surfaces a
// distinct deny envelope, per §7.

// ============================================================
// LIST KUDOS
// ============================================================

// ListKudos returns the kudos thread for the actor's team
// (when teamID matches the actor's resolved team) under the
// team_view audit pair. Cross-team attempts return uniform
// 404; the audit row records the probed teamID and an
// authorisation deny.
//
// Pagination: rows are newest-first. The cursor is opaque to
// callers; internally it encodes the last seen
// (created_at, id) pair so a concurrent insert can't shift the
// page boundary. Limit defaults to 20, max 100.
func ListKudos(ctx context.Context, pool *pgxpool.Pool, actorID, requestID, teamID uuid.UUID, limit int, cursor string) (*PagedKudos, error) {
	if actorID == uuid.Nil || requestID == uuid.Nil || teamID == uuid.Nil {
		return nil, fmt.Errorf("%w: ActorID + RequestID + TeamID required", ErrInvalidInput)
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	cur, err := decodeCursor(cursor)
	if err != nil {
		return nil, fmt.Errorf("%w: cursor malformed", ErrInvalidInput)
	}

	var paged *PagedKudos
	var loadErr error

	decide := func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) {
		p, err := loadKudosPage(ctx, pool, actorID, requestID, teamID, limit, cur)
		if err != nil {
			if errors.Is(err, ErrUniformNotFound) {
				return audit.DenyNoGrant, audit.DeciderExtras{}, nil
			}
			loadErr = err
			return "", audit.DeciderExtras{}, err
		}
		paged = p
		return audit.Allow, audit.DeciderExtras{}, nil
	}
	fetch := func(_ context.Context) (audit.Outcome, []byte, error) {
		return audit.Delivered, nil, nil
	}

	req := audit.ReadRequest{
		ActorID:     actorID,
		PurposeName: "team_view",
		RequestID:   requestID,
		RecordType:  "team",
		RecordID:    teamID,
	}
	res, err := audit.ReadRecord(ctx, pool, req, decide, fetch)
	if loadErr != nil {
		return nil, loadErr
	}
	if err != nil {
		return nil, fmt.Errorf("team: audited list kudos: %w", err)
	}
	if res == nil || !res.Decision.IsAllow() {
		return nil, ErrUniformNotFound
	}
	if paged == nil {
		return nil, fmt.Errorf("team: list kudos: allow without payload")
	}
	return paged, nil
}

// kudosCursor is the decoded shape carried opaquely across
// page boundaries. We pack it into a base64 string on the wire
// so callers don't pattern-match it.
type kudosCursor struct {
	createdAt time.Time
	id        uuid.UUID
}

func encodeCursor(c kudosCursor) string {
	s := c.createdAt.UTC().Format(time.RFC3339Nano) + "|" + c.id.String()
	return base64.RawURLEncoding.EncodeToString([]byte(s))
}

func decodeCursor(s string) (kudosCursor, error) {
	if s == "" {
		return kudosCursor{}, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return kudosCursor{}, err
	}
	parts := strings.SplitN(string(raw), "|", 2)
	if len(parts) != 2 {
		return kudosCursor{}, fmt.Errorf("malformed cursor")
	}
	t, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return kudosCursor{}, err
	}
	id, err := uuid.Parse(parts[1])
	if err != nil {
		return kudosCursor{}, err
	}
	return kudosCursor{createdAt: t, id: id}, nil
}

// loadKudosPage does the actual SELECT inside one tx under
// purpose=team_view. Membership is gated by RLS on
// team_kudos_posts (the SELECT predicate accepts team_view +
// team_kudos_write — see migration 031); the service runs a
// membership probe first so a cross-team probe maps to
// uniform 404 without spinning up the full row scan.
func loadKudosPage(ctx context.Context, pool *pgxpool.Pool, actorID, requestID, teamID uuid.UUID, limit int, cur kudosCursor) (*PagedKudos, error) {
	var out *PagedKudos
	err := runTx(ctx, pool, actorID, "team_view", requestID, func(tx pgx.Tx) error {
		if err := assertMembership(ctx, tx, actorID, teamID); err != nil {
			return err
		}

		isLead := actorID == teamID

		// Cursor pagination: order by (created_at DESC, id DESC)
		// so the (created_at, id) pair is total. The first page
		// has cur.id == uuid.Nil; subsequent pages bound on
		// (created_at < $cur OR (created_at = $cur AND id < $cur)).
		// Fetch limit+1 to detect hasMore without a second
		// COUNT round-trip.
		args := []any{teamID, limit + 1}
		whereCursor := ""
		if cur.id != uuid.Nil {
			args = append(args, cur.createdAt, cur.id)
			whereCursor = `
				AND (k.created_at < $3
				     OR (k.created_at = $3 AND k.id < $4))`
		}

		rows, err := tx.Query(ctx, `
			SELECT k.id, k.team_id, k.author_id,
			       a.display_name AS author_display_name,
			       COALESCE(ap.profile_photo_url, '') AS author_photo_url,
			       k.body,
			       k.mentioned_person_id,
			       m.display_name AS mention_display_name,
			       k.created_at, k.edited_at,
			       k.redacted_at, k.redacted_by, COALESCE(k.redacted_reason, '')
			  FROM team_kudos_posts k
			  JOIN people a ON a.id = k.author_id
			  LEFT JOIN person_profiles ap
			    ON ap.person_id = k.author_id
			   AND ap.redacted_at IS NULL
			  LEFT JOIN people m ON m.id = k.mentioned_person_id
			 WHERE k.team_id = $1`+whereCursor+`
			 ORDER BY k.created_at DESC, k.id DESC
			 LIMIT $2`,
			args...,
		)
		if err != nil {
			return fmt.Errorf("team: query kudos: %w", err)
		}
		defer rows.Close()

		var posts []KudosPost
		for rows.Next() {
			var (
				p              KudosPost
				editedAt       *time.Time
				redactedAt     *time.Time
				redactedBy     *uuid.UUID
				redactedReason string
				mentionID      *uuid.UUID
				mentionName    *string
			)
			if err := rows.Scan(
				&p.ID, &p.TeamID, &p.AuthorID,
				&p.AuthorDisplayName, &p.AuthorPhotoURL,
				&p.Body,
				&mentionID, &mentionName,
				&p.CreatedAt, &editedAt,
				&redactedAt, &redactedBy, &redactedReason,
			); err != nil {
				return fmt.Errorf("team: scan kudos: %w", err)
			}
			if mentionID != nil {
				p.MentionedPersonID = *mentionID
			}
			if mentionName != nil {
				p.MentionedDisplayName = *mentionName
			}
			p.EditedAt = editedAt
			p.RedactedAt = redactedAt
			if redactedBy != nil {
				p.RedactedBy = *redactedBy
			}
			p.RedactedReason = redactedReason

			// A2: tombstoned rows drop their body on the wire.
			// The service zeroes Body here so the API layer
			// doesn't need to reproduce the rule.
			if redactedAt != nil {
				p.Body = ""
			}

			// Capability projection. Author may always tombstone
			// their own row; lead may tombstone any row in their
			// team. Tombstoned rows can't be tombstoned again.
			if redactedAt == nil && (p.AuthorID == actorID || isLead) {
				p.CanTombstone = true
			}

			posts = append(posts, p)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("team: iterate kudos: %w", err)
		}

		hasMore := false
		if len(posts) > limit {
			posts = posts[:limit]
			hasMore = true
		}
		next := ""
		if hasMore && len(posts) > 0 {
			last := posts[len(posts)-1]
			next = encodeCursor(kudosCursor{createdAt: last.CreatedAt, id: last.ID})
		}
		out = &PagedKudos{Posts: posts, NextCursor: next, HasMore: hasMore}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ============================================================
// CREATE KUDOS
// ============================================================

// CreateKudos validates input, writes the row, and emits one
// write_attempts row (purpose team_kudos_write, outcome
// `created`). Cross-team attempts and non-member writes
// collapse to ErrUniformNotFound; invalid body / mention
// returns ErrInvalidInput.
//
// The handler ignores any body-supplied author. The DB
// always sees author_id = actor.ID and the RLS WITH CHECK
// pins this too.
func CreateKudos(ctx context.Context, pool *pgxpool.Pool, in CreateKudosInput) (*KudosPost, error) {
	if err := validateCreateInput(in); err != nil {
		return nil, err
	}
	body := strings.TrimSpace(in.Body)
	if len(body) == 0 || len(body) > kudosBodyMax {
		return nil, fmt.Errorf("%w: body must be 1..%d chars", ErrInvalidInput, kudosBodyMax)
	}

	var created *KudosPost
	createErr := runTx(ctx, pool, in.ActorID, "team_kudos_write", in.RequestID, func(tx pgx.Tx) error {
		// Membership probe BEFORE the INSERT so we can tell
		// "cross-team" from "valid team but bad mention". A
		// failed probe rolls back the tx; we write the
		// denied audit row in its own short tx below.
		if err := assertMembership(ctx, tx, in.ActorID, in.TeamID); err != nil {
			return err
		}

		// Mention validation: if supplied, must be a current
		// member of the same team. Same probe shape — lead or
		// active contractor. The probe runs under team_view
		// semantics via the membership helper.
		if in.MentionedPersonID != uuid.Nil {
			if err := assertMembership(ctx, tx, in.MentionedPersonID, in.TeamID); err != nil {
				if errors.Is(err, ErrUniformNotFound) {
					return fmt.Errorf("%w: mentionedPersonId is not a current team member", ErrInvalidInput)
				}
				return err
			}
		}

		// Insert. RLS WITH CHECK validates author_id =
		// actor.ID and team membership. mention is pre-
		// validated above; an RLS denial here would surface
		// as a check-violation that we map to uniform 404.
		var mentionArg any
		if in.MentionedPersonID != uuid.Nil {
			mentionArg = in.MentionedPersonID
		}
		var (
			id            uuid.UUID
			createdAt     time.Time
		)
		err := tx.QueryRow(ctx, `
			INSERT INTO team_kudos_posts (team_id, author_id, body, mentioned_person_id)
			VALUES ($1, $2, $3, $4)
			RETURNING id, created_at`,
			in.TeamID, in.ActorID, body, mentionArg,
		).Scan(&id, &createdAt)
		if err != nil {
			if isRLSDenialErrorTeam(err) {
				return ErrUniformNotFound
			}
			return fmt.Errorf("team: insert kudos: %w", err)
		}

		// Audit row inside the same tx so the row + audit are
		// atomic. write_attempts has its own RLS that asserts
		// actor_id / request_id / purpose_name match the tx
		// settings — runTx already bound them, so the INSERT
		// just supplies the columns.
		_, err = tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type, record_id,
				 subject_person_id, decision, outcome)
			VALUES
				($1, $2, 'team_kudos_write', 'team_kudos_post', $3,
				 $4, 'allow', 'created')`,
			in.RequestID, in.ActorID, id, in.ActorID,
		)
		if err != nil {
			return fmt.Errorf("team: insert kudos audit row: %w", err)
		}

		created = &KudosPost{
			ID:                id,
			TeamID:            in.TeamID,
			AuthorID:          in.ActorID,
			Body:              body,
			MentionedPersonID: in.MentionedPersonID,
			CreatedAt:         createdAt,
			CanTombstone:      true,
		}
		return nil
	})

	if createErr != nil {
		// Deny audit row for the membership-deny path. Only
		// emit when the deny class is uniform-404 (not the
		// invalid_input path — that doesn't pass the audit
		// gate). Best-effort: a DB outage on the deny audit
		// shouldn't mask the original error.
		if errors.Is(createErr, ErrUniformNotFound) {
			_ = writeDeniedKudosAudit(ctx, pool, in.ActorID, in.RequestID, in.TeamID, "deny_no_grant")
		}
		return nil, createErr
	}

	// Project author display name + photo from people +
	// person_profiles for the response. The INSERT path didn't
	// load these; we do a small follow-up read so the API
	// response carries the same shape as ListKudos rows.
	if err := annotateAuthor(ctx, pool, in.ActorID, in.RequestID, created); err != nil {
		return nil, err
	}
	if in.MentionedPersonID != uuid.Nil {
		if err := annotateMention(ctx, pool, in.ActorID, in.RequestID, created); err != nil {
			return nil, err
		}
	}
	return created, nil
}

func validateCreateInput(in CreateKudosInput) error {
	switch {
	case in.ActorID == uuid.Nil:
		return fmt.Errorf("%w: ActorID required", ErrInvalidInput)
	case in.RequestID == uuid.Nil:
		return fmt.Errorf("%w: RequestID required", ErrInvalidInput)
	case in.TeamID == uuid.Nil:
		return fmt.Errorf("%w: TeamID required", ErrInvalidInput)
	}
	return nil
}

// ============================================================
// TOMBSTONE KUDOS
// ============================================================

// TombstoneKudos sets redacted_at / redacted_by /
// redacted_reason on the post. The trigger
// team_kudos_tombstone_only_trigger guarantees no other
// column changes; the RLS UPDATE policy guarantees only the
// author or the team lead can mutate the row.
//
// Authorization shape:
//   - Actor IS the post's author → allow, reason default
//     "author_deleted".
//   - Actor IS the team's lead   → allow, reason default
//     "lead_moderated".
//   - Actor is on the team but neither author nor lead →
//     ErrForbidden (403).
//   - Actor is on a different team / unknown / past →
//     ErrUniformNotFound (404).
//
// The "team-member-but-not-author-or-lead" 403 is the only
// 403 case in M4.1; every other deny class returns 404 to
// keep the cross-team-probe surface uniform.
func TombstoneKudos(ctx context.Context, pool *pgxpool.Pool, in TombstoneKudosInput) (*KudosPost, error) {
	switch {
	case in.ActorID == uuid.Nil:
		return nil, fmt.Errorf("%w: ActorID required", ErrInvalidInput)
	case in.RequestID == uuid.Nil:
		return nil, fmt.Errorf("%w: RequestID required", ErrInvalidInput)
	case in.TeamID == uuid.Nil:
		return nil, fmt.Errorf("%w: TeamID required", ErrInvalidInput)
	case in.PostID == uuid.Nil:
		return nil, fmt.Errorf("%w: PostID required", ErrInvalidInput)
	}

	var out *KudosPost
	txErr := runTx(ctx, pool, in.ActorID, "team_kudos_write", in.RequestID, func(tx pgx.Tx) error {
		// Membership probe. Cross-team attempt → uniform 404.
		if err := assertMembership(ctx, tx, in.ActorID, in.TeamID); err != nil {
			return err
		}

		// Load the post first so we can decide which deny
		// class applies. RLS already restricts visibility to
		// team members, so any row we see here belongs to the
		// actor's team. A miss here means the post doesn't
		// exist OR belongs to another team — both collapse
		// to uniform 404.
		var (
			authorID    uuid.UUID
			teamID      uuid.UUID
			alreadyDead *time.Time
		)
		err := tx.QueryRow(ctx, `
			SELECT author_id, team_id, redacted_at
			  FROM team_kudos_posts
			 WHERE id = $1`,
			in.PostID,
		).Scan(&authorID, &teamID, &alreadyDead)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUniformNotFound
		}
		if err != nil {
			return fmt.Errorf("team: load kudos for tombstone: %w", err)
		}
		if teamID != in.TeamID {
			// URL teamID mismatched the row's teamID. Uniform
			// 404 — don't acknowledge cross-team existence.
			return ErrUniformNotFound
		}
		if alreadyDead != nil {
			// Already tombstoned. Treat as 404 — the row is
			// effectively absent on the moderation surface,
			// and there's no idempotent "re-tombstone" op.
			return ErrUniformNotFound
		}

		actorIsAuthor := authorID == in.ActorID
		actorIsLead := in.TeamID == in.ActorID
		if !actorIsAuthor && !actorIsLead {
			// Member, but neither author nor lead.
			return ErrForbidden
		}

		reason := strings.TrimSpace(in.Reason)
		if reason == "" {
			if actorIsAuthor {
				reason = ReasonAuthorDeleted
			} else {
				reason = ReasonLeadModerated
			}
		}

		// UPDATE — only the redacted_* triple changes. The
		// trigger refuses any other mutation; RLS UPDATE
		// policy limits "who" to author or lead.
		tag, err := tx.Exec(ctx, `
			UPDATE team_kudos_posts
			   SET redacted_at     = NOW(),
			       redacted_by     = $2,
			       redacted_reason = $3
			 WHERE id = $1
			   AND redacted_at IS NULL`,
			in.PostID, in.ActorID, reason,
		)
		if err != nil {
			if isRLSDenialErrorTeam(err) {
				return ErrUniformNotFound
			}
			return fmt.Errorf("team: tombstone kudos: %w", err)
		}
		if tag.RowsAffected() == 0 {
			// RLS USING filtered the row out, or a concurrent
			// tombstone won. Either collapses to 404.
			return ErrUniformNotFound
		}

		// Audit row in the same tx.
		_, err = tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type, record_id,
				 subject_person_id, decision, outcome)
			VALUES
				($1, $2, 'team_kudos_write', 'team_kudos_post', $3,
				 $4, 'allow', 'redacted')`,
			in.RequestID, in.ActorID, in.PostID, authorID,
		)
		if err != nil {
			return fmt.Errorf("team: insert kudos tombstone audit row: %w", err)
		}

		// Build the response from the just-updated row.
		var (
			body           string
			createdAt      time.Time
			editedAt       *time.Time
			redactedAt     *time.Time
			redactedBy     *uuid.UUID
			mentionID      *uuid.UUID
			mentionName    *string
			authorName     string
			authorPhotoURL string
		)
		if err := tx.QueryRow(ctx, `
			SELECT k.body, k.created_at, k.edited_at,
			       k.redacted_at, k.redacted_by,
			       k.mentioned_person_id,
			       m.display_name AS mention_display_name,
			       a.display_name AS author_display_name,
			       COALESCE(ap.profile_photo_url, '')
			  FROM team_kudos_posts k
			  JOIN people a ON a.id = k.author_id
			  LEFT JOIN person_profiles ap
			    ON ap.person_id = k.author_id
			   AND ap.redacted_at IS NULL
			  LEFT JOIN people m ON m.id = k.mentioned_person_id
			 WHERE k.id = $1`,
			in.PostID,
		).Scan(&body, &createdAt, &editedAt, &redactedAt, &redactedBy,
			&mentionID, &mentionName, &authorName, &authorPhotoURL); err != nil {
			return fmt.Errorf("team: reload tombstoned kudos: %w", err)
		}
		out = &KudosPost{
			ID:                in.PostID,
			TeamID:            in.TeamID,
			AuthorID:          authorID,
			AuthorDisplayName: authorName,
			AuthorPhotoURL:    authorPhotoURL,
			Body:              "", // tombstone wipes body on the wire
			CreatedAt:         createdAt,
			EditedAt:          editedAt,
			RedactedAt:        redactedAt,
			RedactedReason:    reason,
			CanTombstone:      false,
		}
		if redactedBy != nil {
			out.RedactedBy = *redactedBy
		}
		if mentionID != nil {
			out.MentionedPersonID = *mentionID
		}
		if mentionName != nil {
			out.MentionedDisplayName = *mentionName
		}
		return nil
	})

	if txErr != nil {
		// Audit-deny for the membership-deny / cross-team /
		// post-not-found paths. ErrForbidden is a known-team
		// "wrong actor" — also worth an audit deny row.
		if errors.Is(txErr, ErrUniformNotFound) {
			_ = writeDeniedKudosAudit(ctx, pool, in.ActorID, in.RequestID, in.PostID, "deny_no_grant")
		} else if errors.Is(txErr, ErrForbidden) {
			_ = writeDeniedKudosAudit(ctx, pool, in.ActorID, in.RequestID, in.PostID, "deny_no_grant")
		}
		return nil, txErr
	}
	return out, nil
}

// ============================================================
// HELPERS
// ============================================================

// assertMembership confirms the actor is a member (lead or
// active contractor) of teamID. Returns ErrUniformNotFound on
// non-member. Uses the same predicate as the team_kudos_posts
// RLS so the service and storage agree on what "membership"
// means.
func assertMembership(ctx context.Context, tx pgx.Tx, actorID, teamID uuid.UUID) error {
	if actorID == teamID {
		// Actor is the team's lead — verify the lead row
		// exists + is auth-active.
		var ok bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM people
				 WHERE id = $1 AND role = 'lead' AND auth_active = true
			)`,
			actorID,
		).Scan(&ok); err != nil {
			return fmt.Errorf("team: probe lead identity: %w", err)
		}
		if !ok {
			return ErrUniformNotFound
		}
		return nil
	}
	var ok bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM relationships r
			 WHERE r.lead_id        = $1
			   AND r.contractor_id  = $2
			   AND r.ended_at IS NULL
			   AND r.redacted_at IS NULL
		)`,
		teamID, actorID,
	).Scan(&ok); err != nil {
		return fmt.Errorf("team: probe contractor membership: %w", err)
	}
	if !ok {
		return ErrUniformNotFound
	}
	return nil
}

// annotateAuthor loads the author's display name + photo URL
// for a freshly-created post. Runs in its own short tx under
// team_view so the read can satisfy the person_profiles SELECT
// policy (migration 032 broadened that policy to accept
// team_view). Mirrors the join in loadKudosPage.
func annotateAuthor(ctx context.Context, pool *pgxpool.Pool, actorID, requestID uuid.UUID, p *KudosPost) error {
	return runTx(ctx, pool, actorID, "team_view", requestID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT a.display_name, COALESCE(ap.profile_photo_url, '')
			  FROM people a
			  LEFT JOIN person_profiles ap
			    ON ap.person_id = a.id
			   AND ap.redacted_at IS NULL
			 WHERE a.id = $1`,
			p.AuthorID,
		).Scan(&p.AuthorDisplayName, &p.AuthorPhotoURL)
	})
}

// annotateMention loads the mentioned person's display name.
// We don't surface their photo on the wire — the mention chip
// is name-only.
func annotateMention(ctx context.Context, pool *pgxpool.Pool, actorID, requestID uuid.UUID, p *KudosPost) error {
	return runTx(ctx, pool, actorID, "team_view", requestID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT display_name FROM people WHERE id = $1`,
			p.MentionedPersonID,
		).Scan(&p.MentionedDisplayName)
	})
}

// writeDeniedKudosAudit writes a standalone write_attempts
// deny row in its own short tx. Best-effort; failures don't
// mask the original deny error.
//
// recordID is what the caller probed (the teamID on a list /
// create deny, the postID on a tombstone deny). decision is
// "deny_no_grant" for member / cross-team / post-not-found
// denies — we don't currently distinguish them on the audit
// row, and §11.6 only requires "one deny row, no delivery."
func writeDeniedKudosAudit(ctx context.Context, pool *pgxpool.Pool, actorID, requestID, recordID uuid.UUID, decision string) error {
	var recordIDArg any
	if recordID != uuid.Nil {
		recordIDArg = recordID
	} else {
		recordIDArg = nil
	}
	return runTx(ctx, pool, actorID, "team_kudos_write", requestID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO audit.write_attempts
				(request_id, actor_id, purpose_name, record_type, record_id,
				 subject_person_id, decision, outcome)
			VALUES
				($1, $2, 'team_kudos_write', 'team_kudos_post', $3,
				 $4, $5, 'denied')`,
			requestID, actorID, recordIDArg, actorID, decision,
		)
		return err
	})
}

// isRLSDenialErrorTeam pattern-matches the canonical PG error
// emitted when a WITH CHECK / USING clause refuses an INSERT
// or UPDATE. Same shape as the helpers in profiles +
// clientsledger.
func isRLSDenialErrorTeam(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "row-level security policy") ||
		strings.Contains(msg, "permission denied")
}
