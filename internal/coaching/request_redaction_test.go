package coaching_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"offsite.com/hr-dashboard/internal/audit"
	"offsite.com/hr-dashboard/internal/coaching"
	"offsite.com/hr-dashboard/internal/testharness"
)

func isUniqueViolationCoaching(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// TestRequestRedaction_LeadSucceeds: a lead with a visibility grant on
// a coaching note can submit a redaction request. The request row
// lands, the audit row records outcome=created with purpose
// request_redaction, and the justification is encrypted at rest.
func TestRequestRedaction_LeadSucceeds(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	auditReqID := uuid.New()
	res, err := coaching.RequestRedaction(ctx, h.App, coaching.RequestRedactionRequest{
		ActorID:        rs.lead1,
		RecordID:       rs.noteID,
		RequestID:      auditReqID,
		ReasonCategory: "inaccurate",
		Justification:  "sensitive details that should not be readable from the tombstone",
		EncryptionKey:  testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("RequestRedaction: %v", err)
	}
	if res.Decision != audit.Allow {
		t.Errorf("decision: got %q, want allow", res.Decision)
	}
	if res.RedactionRequestID == uuid.Nil {
		t.Error("RedactionRequestID should be set on allow")
	}

	// Request row exists.
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM redaction_requests WHERE id = $1 AND timeline_entry_id = $2 AND requested_by = $3`,
		1, res.RedactionRequestID, rs.noteID, rs.lead1)

	// Audit row: outcome=created, purpose=request_redaction.
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.write_attempts
		WHERE request_id = $1 AND purpose_name = 'request_redaction'
		  AND outcome = 'created' AND decision = 'allow'`,
		1, auditReqID)

	// Justification is encrypted at rest — the raw bytes must not
	// contain the plaintext.
	var rawJustification []byte
	if err := h.Migration.QueryRow(ctx,
		`SELECT justification FROM redaction_requests WHERE id = $1`,
		res.RedactionRequestID,
	).Scan(&rawJustification); err != nil {
		t.Fatalf("read raw justification: %v", err)
	}
	if len(rawJustification) == 0 {
		t.Fatal("justification BYTEA is empty; expected encrypted ciphertext")
	}
	for _, needle := range []string{"sensitive", "tombstone", "readable"} {
		for i := 0; i+len(needle) <= len(rawJustification); i++ {
			if string(rawJustification[i:i+len(needle)]) == needle {
				t.Errorf("plaintext fragment %q found in stored justification", needle)
				break
			}
		}
	}
}

// TestRequestRedaction_ConsentRevokedStillSucceeds: per the step-7.1
// amendment, redaction requests do NOT depend on the subject's
// manual_coaching_note consent. A revoked consent must not trap an
// existing note in an unreviewable state.
//
// Set up: write a note while consent is present, then revoke it via
// the superuser path (the app code can't write into a consent-revoked
// state because the write path checks consent first, but the read
// path allows reads of pre-revocation data... wait, actually the read
// path *denies* with deny_consent_missing too. So a lead whose
// subject revoked consent cannot read the note, hence cannot request
// redaction with current visibility). Hmm — the amendment is about
// gating logic in RequestRedaction itself. The amendment says: don't
// add a consent check to RequestRedaction. The test verifies that
// removing the consent (via superuser, bypassing the read path) does
// NOT cause RequestRedaction to deny.
//
// We model this by checking that the RequestRedaction decider doesn't
// query consents at all — we revoke consent and verify the request
// still succeeds with audit.Allow.
func TestRequestRedaction_ConsentRevokedStillSucceeds(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	// Revoke the manual_coaching_note consent for contractor A via
	// superuser (bypasses RLS). After this, the read path would deny
	// — but a redaction request must still succeed because grant +
	// auth are present.
	suConn, err := pgconnect(ctx, t,
		"postgres://postgres:postgres@127.0.0.1:5435/hr_dashboard?sslmode=disable")
	if err != nil {
		t.Skipf("superuser unavailable: %v", err)
	}
	defer suConn.Close(ctx)
	if _, err := suConn.Exec(ctx,
		`UPDATE consents SET revoked_at = NOW()
		 WHERE person_id = $1 AND purpose_name = 'manual_coaching_note'`,
		rs.contractorA,
	); err != nil {
		t.Fatalf("revoke consent: %v", err)
	}

	res, err := coaching.RequestRedaction(ctx, h.App, coaching.RequestRedactionRequest{
		ActorID:        rs.lead1,
		RecordID:       rs.noteID,
		RequestID:      uuid.New(),
		ReasonCategory: "subject_request",
	})
	if err != nil {
		t.Fatalf("RequestRedaction: %v", err)
	}
	if res.Decision != audit.Allow {
		t.Errorf("decision: got %q, want allow despite revoked consent", res.Decision)
	}
}

// TestRequestRedaction_LeadWithoutGrantDenied: a lead with no grant on
// the target record cannot submit a request — the SELECT on
// timeline_entries returns zero rows under RLS, mapping to deny_no_grant.
func TestRequestRedaction_LeadWithoutGrantDenied(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	res, err := coaching.RequestRedaction(ctx, h.App, coaching.RequestRedactionRequest{
		ActorID:        rs.lead2,
		RecordID:       rs.noteID, // authored by L1, L2 has no grant
		RequestID:      uuid.New(),
		ReasonCategory: "inappropriate",
	})
	if !errors.Is(err, coaching.ErrUniformNotFound) {
		t.Fatalf("err: got %v, want ErrUniformNotFound", err)
	}
	if res.Decision != audit.DenyNoGrant {
		t.Errorf("decision: got %q, want deny_no_grant", res.Decision)
	}

	// No request row was created.
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM redaction_requests WHERE timeline_entry_id = $1`,
		0, rs.noteID)
}

// TestRequestRedaction_AlreadyRedactedDenied: a request on a note that
// has already been redacted returns deny_already_redacted.
func TestRequestRedaction_AlreadyRedactedDenied(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	if _, err := coaching.RedactCoachingNote(ctx, h.App, coaching.RedactRequest{
		ActorID:   rs.policyOwner,
		RecordID:  rs.noteID,
		RequestID: uuid.New(),
	}); err != nil {
		t.Fatalf("redact: %v", err)
	}

	res, err := coaching.RequestRedaction(ctx, h.App, coaching.RequestRedactionRequest{
		ActorID:        rs.lead1,
		RecordID:       rs.noteID,
		RequestID:      uuid.New(),
		ReasonCategory: "inaccurate",
	})
	if !errors.Is(err, coaching.ErrUniformNotFound) {
		t.Fatalf("err: got %v, want ErrUniformNotFound", err)
	}
	if res.Decision != audit.DenyAlreadyRedacted {
		t.Errorf("decision: got %q, want deny_already_redacted", res.Decision)
	}
}

// TestRequestRedaction_DuplicatePendingDenied: a second request on the
// same note while the first is still pending returns
// deny_already_pending. The advisory lock + RLS-filtered pending check
// catches the duplicate.
func TestRequestRedaction_DuplicatePendingDenied(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	if _, err := coaching.RequestRedaction(ctx, h.App, coaching.RequestRedactionRequest{
		ActorID:        rs.lead1,
		RecordID:       rs.noteID,
		RequestID:      uuid.New(),
		ReasonCategory: "inaccurate",
	}); err != nil {
		t.Fatalf("first request: %v", err)
	}

	res, err := coaching.RequestRedaction(ctx, h.App, coaching.RequestRedactionRequest{
		ActorID:        rs.lead1,
		RecordID:       rs.noteID,
		RequestID:      uuid.New(),
		ReasonCategory: "inappropriate",
	})
	if !errors.Is(err, coaching.ErrUniformNotFound) {
		t.Fatalf("err: got %v, want ErrUniformNotFound", err)
	}
	if res.Decision != audit.DenyAlreadyPending {
		t.Errorf("decision: got %q, want deny_already_pending", res.Decision)
	}

	// Exactly one request row exists, not two.
	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM redaction_requests WHERE timeline_entry_id = $1`,
		1, rs.noteID)
}

// TestListPendingRedactionRequests: after a successful request, the
// list helper returns it for the requesting lead.
func TestListPendingRedactionRequests(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	if _, err := coaching.RequestRedaction(ctx, h.App, coaching.RequestRedactionRequest{
		ActorID:        rs.lead1,
		RecordID:       rs.noteID,
		RequestID:      uuid.New(),
		ReasonCategory: "policy_correction",
	}); err != nil {
		t.Fatalf("request: %v", err)
	}

	got, err := coaching.ListPendingRedactionRequests(ctx, h.App, rs.lead1, []uuid.UUID{rs.noteID})
	if err != nil {
		t.Fatalf("ListPendingRedactionRequests: %v", err)
	}
	pending, ok := got[rs.noteID]
	if !ok {
		t.Fatal("expected pending request for noteID; got none")
	}
	if pending.ReasonCategory != "policy_correction" {
		t.Errorf("reason_category: got %q, want policy_correction", pending.ReasonCategory)
	}
	if pending.RequestedBy != rs.lead1 {
		t.Errorf("requested_by: got %s, want %s", pending.RequestedBy, rs.lead1)
	}
}

// TestRedactCoachingNote_ResolvesPendingRequest: when policy_owner
// redacts with a RedactionRequestID, the redaction UPDATE + the
// resolution row commit atomically. After this, ListPending returns
// nothing (the request is no longer pending).
func TestRedactCoachingNote_ResolvesPendingRequest(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	requested, err := coaching.RequestRedaction(ctx, h.App, coaching.RequestRedactionRequest{
		ActorID:        rs.lead1,
		RecordID:       rs.noteID,
		RequestID:      uuid.New(),
		ReasonCategory: "inaccurate",
	})
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	// Policy owner resolves the request by redacting.
	res, err := coaching.RedactCoachingNote(ctx, h.App, coaching.RedactRequest{
		ActorID:            rs.policyOwner,
		RecordID:           rs.noteID,
		RequestID:          uuid.New(),
		RedactionRequestID: requested.RedactionRequestID,
		Reason:             "after-review: confirmed inaccurate",
		ResolutionCategory: "record_inaccurate",
		EncryptionKey:      testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("RedactCoachingNote: %v", err)
	}
	if res.Decision != audit.Allow {
		t.Errorf("decision: got %q, want allow", res.Decision)
	}

	// Resolution row exists with outcome=redacted, linked to the request.
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM redaction_request_resolutions
		WHERE request_id = $1 AND resolved_by = $2 AND outcome = 'redacted'`,
		1, requested.RedactionRequestID, rs.policyOwner)

	// Pending list no longer surfaces the request.
	got, err := coaching.ListPendingRedactionRequests(ctx, h.App, rs.lead1, []uuid.UUID{rs.noteID})
	if err != nil {
		t.Fatalf("ListPendingRedactionRequests: %v", err)
	}
	if _, present := got[rs.noteID]; present {
		t.Error("request still appears pending after resolution")
	}
}

// TestRedactCoachingNote_ResolutionUniquenessEnforced: attempting a
// second RedactCoachingNote with the same RedactionRequestID fails on
// the UNIQUE constraint of redaction_request_resolutions(request_id).
//
// We can't do this through the normal API because the first redaction
// also redacts the note, so the second would fail with
// DenyAlreadyPending or because the record is now redacted. Instead we
// seed a second note with a request, redact it, then attempt to insert
// a SECOND resolution directly via app role to demonstrate the unique
// constraint fires.
func TestRedactCoachingNote_ResolutionUniquenessEnforced(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	requested, err := coaching.RequestRedaction(ctx, h.App, coaching.RequestRedactionRequest{
		ActorID:        rs.lead1,
		RecordID:       rs.noteID,
		RequestID:      uuid.New(),
		ReasonCategory: "inaccurate",
	})
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	if _, err := coaching.RedactCoachingNote(ctx, h.App, coaching.RedactRequest{
		ActorID:            rs.policyOwner,
		RecordID:           rs.noteID,
		RequestID:          uuid.New(),
		RedactionRequestID: requested.RedactionRequestID,
		ResolutionCategory: "record_inaccurate",
		EncryptionKey:      testEncryptionKey,
	}); err != nil {
		t.Fatalf("first redact: %v", err)
	}

	// Attempt a second resolution insert via app role with policy_owner
	// context. Must fail on the UNIQUE constraint.
	conn, err := h.App.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, kv := range []struct{ name, value string }{
		{"app.actor_id", rs.policyOwner.String()},
		{"app.purpose", "note_redact"},
		{"app.request_id", uuid.New().String()},
	} {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", kv.name, kv.value); err != nil {
			t.Fatalf("set %s: %v", kv.name, err)
		}
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO redaction_request_resolutions
			(request_id, resolved_by, outcome, resolution_category)
		VALUES ($1, $2, 'rejected', 'other')`,
		requested.RedactionRequestID, rs.policyOwner,
	)
	if err == nil {
		t.Fatal("second resolution insert succeeded; expected unique violation")
	}
	if !isUniqueViolationCoaching(err) {
		t.Fatalf("expected unique violation, got: %v", err)
	}
}

// TestRequestRedaction_ReasonCategoryEnumRejectsUnknown: the
// reason_category column is an ENUM; invalid values fail at INSERT time.
func TestRequestRedaction_ReasonCategoryEnumRejectsUnknown(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	_, err := coaching.RequestRedaction(ctx, h.App, coaching.RequestRedactionRequest{
		ActorID:        rs.lead1,
		RecordID:       rs.noteID,
		RequestID:      uuid.New(),
		ReasonCategory: "not_a_real_category",
	})
	if err == nil {
		t.Fatal("expected enum violation, got nil")
	}
	// We don't pin the exact PG error code here — it'll be 22P02
	// (invalid_text_representation) for the enum cast. The point is
	// the API surface rejects unknown categories.
}
