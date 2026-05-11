package coaching_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/coaching"
	"offsite.com/hr-dashboard/internal/testharness"
)

// TestReadForRedactionReview_AuditTargetsTimelineEntry asserts the
// M2.2a contract: when a policy_owner reads a redaction-queue item's
// decrypted body + justification, the audit rows point at the
// underlying coaching note's timeline_entry id — not at the
// redaction_request id that the API layer passes in. The decider
// overrides RecordID via the M2.2b DeciderExtras extension.
//
// Belt-and-braces: this test guards against a regression where audit
// rows silently start pointing at the wrong identity after some
// future refactor of the review path.
func TestReadForRedactionReview_AuditTargetsTimelineEntry(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	rs := seedRedaction(ctx, t, h)

	// Lead submits a redaction request on the seeded note.
	rrRes, err := coaching.RequestRedaction(ctx, h.App, coaching.RequestRedactionRequest{
		ActorID:        rs.lead1,
		RecordID:       rs.noteID,
		RequestID:      uuid.New(),
		ReasonCategory: "inaccurate",
		Justification:  "for audit-target test",
		EncryptionKey:  testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}

	// Policy owner reads the queue detail. This is the audited path
	// whose record_id we're asserting.
	auditReqID := uuid.New()
	res, err := coaching.ReadForRedactionReview(ctx, h.App, coaching.ReadForReviewRequest{
		ActorID:            rs.policyOwner,
		RequestID:          auditReqID,
		RedactionRequestID: rrRes.RedactionRequestID,
		EncryptionKey:      testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("review read: %v", err)
	}
	if res.Body == "" {
		t.Errorf("body should be populated on allow")
	}

	// audit.read_authorization_decisions has one row for this
	// request_id; record_id must equal the underlying timeline_entry
	// id (rs.noteID), NOT the redaction_request id.
	var authRecordID uuid.UUID
	if err := h.Migration.QueryRow(ctx, `
		SELECT record_id FROM audit.read_authorization_decisions
		WHERE request_id = $1`, auditReqID,
	).Scan(&authRecordID); err != nil {
		t.Fatalf("query authorization row: %v", err)
	}
	if authRecordID != rs.noteID {
		t.Errorf("authorization record_id: got %s, want %s (timeline_entry_id)",
			authRecordID, rs.noteID)
	}
	if authRecordID == rrRes.RedactionRequestID {
		t.Errorf("audit row is still pointing at redaction_request.id %s — M2.2b regression",
			rrRes.RedactionRequestID)
	}

	// Exactly one delivery row for the same request_id (the audit
	// invariant: one allow → one delivery event). The delivery table
	// has no record_id column, so the matching is by request_id.
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_delivery_results
		WHERE request_id = $1`,
		1, auditReqID)
}
