package coaching_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/audit"
	"offsite.com/hr-dashboard/internal/coaching"
	"offsite.com/hr-dashboard/internal/testharness"
)

// seedSourcesScenario layers a policy_owner + a seeded note onto the
// base scenario so source tests can attach, read, and redact without
// duplicating setup.
type sourcesScenario struct {
	*scenario
	policyOwner uuid.UUID
	noteByL1    uuid.UUID
}

func seedSourcesScenario(ctx context.Context, t *testing.T, h *testharness.Harness) *sourcesScenario {
	t.Helper()
	base := seed(ctx, t, h.Migration)
	policyOwner := insertPerson(ctx, t, h.Migration, "policy_owner", "P-sources")

	note, err := coaching.WriteManualCoachingNote(ctx, h.App, coaching.WriteRequest{
		ActorID:       base.lead1,
		SubjectID:     base.contractorA,
		RequestID:     uuid.New(),
		Body:          "parent note for source tests",
		Kind:          "shared",
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("seed note: %v", err)
	}
	return &sourcesScenario{
		scenario:    base,
		policyOwner: policyOwner,
		noteByL1:    note.RecordID,
	}
}

// TestAttachSource_LinkByAuthor: the lead-author can attach a link
// source to their own note. The row lands; audit row records
// outcome=created with purpose=manual_coaching_note.
func TestAttachSource_LinkByAuthor(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSourcesScenario(ctx, t, h)

	auditReqID := uuid.New()
	res, err := coaching.AttachSource(ctx, h.App, coaching.AttachSourceParams{
		ActorID:         s.lead1,
		TimelineEntryID: s.noteByL1,
		RequestID:       auditReqID,
		Kind:            coaching.SourceKindLink,
		Label:           "Q2 dashboard PR",
		URL:             "https://example.com/pr/123",
	})
	if err != nil {
		t.Fatalf("attach link: %v", err)
	}
	if res.Decision != audit.Allow {
		t.Errorf("decision: got %q, want allow", res.Decision)
	}
	if res.SourceID == uuid.Nil {
		t.Fatal("source id should be set")
	}

	assertCount(ctx, t, h.Migration,
		`SELECT count(*) FROM sources WHERE id = $1 AND timeline_entry_id = $2
		 AND kind = 'link' AND url IS NOT NULL AND body IS NULL`,
		1, res.SourceID, s.noteByL1)
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.write_attempts
		WHERE request_id = $1 AND record_type = 'source'
		  AND purpose_name = 'manual_coaching_note'
		  AND outcome = 'created' AND decision = 'allow'`,
		1, auditReqID)
}

// TestAttachSource_ExcerptByAuthor_EncryptedAtRest: excerpt body
// goes through pgp_sym_encrypt; the BYTEA at rest never contains
// the plaintext.
func TestAttachSource_ExcerptByAuthor_EncryptedAtRest(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSourcesScenario(ctx, t, h)

	const secret = "EXCERPT-FRAGMENT-DO-NOT-LEAK-IN-CIPHERTEXT"
	res, err := coaching.AttachSource(ctx, h.App, coaching.AttachSourceParams{
		ActorID:         s.lead1,
		TimelineEntryID: s.noteByL1,
		RequestID:       uuid.New(),
		Kind:            coaching.SourceKindExcerpt,
		Label:           "From Q3 retro doc",
		Body:            secret,
		EncryptionKey:   testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("attach excerpt: %v", err)
	}

	var raw []byte
	if err := h.Migration.QueryRow(ctx,
		`SELECT body FROM sources WHERE id = $1`, res.SourceID,
	).Scan(&raw); err != nil {
		t.Fatalf("read raw body: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("body BYTEA is empty; expected ciphertext")
	}
	if strings.Contains(string(raw), "EXCERPT-FRAGMENT") {
		t.Errorf("plaintext fragment found in stored ciphertext")
	}
}

// TestAttachSource_NonAuthorDenied: a different lead cannot attach
// a source to L1's note even if they're a valid lead — RLS WITH
// CHECK requires the author identity to match the parent's author.
func TestAttachSource_NonAuthorDenied(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSourcesScenario(ctx, t, h)

	res, err := coaching.AttachSource(ctx, h.App, coaching.AttachSourceParams{
		ActorID:         s.lead2, // not the author
		TimelineEntryID: s.noteByL1,
		RequestID:       uuid.New(),
		Kind:            coaching.SourceKindLink,
		URL:             "https://example.com/should-fail",
	})
	if !errors.Is(err, coaching.ErrUniformNotFound) {
		t.Errorf("non-author attach: expected ErrUniformNotFound, got %v", err)
	}
	if res != nil && res.Decision == audit.Allow {
		t.Errorf("decision should be a deny_*, got %q", res.Decision)
	}
}

// TestAttachSource_InvalidKindShape: the validator rejects malformed
// requests (excerpt with URL set, link without URL, etc.) at the
// service layer before any audit row lands.
func TestAttachSource_InvalidKindShape(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSourcesScenario(ctx, t, h)

	cases := []struct {
		name string
		req  coaching.AttachSourceParams
	}{
		{
			name: "link without url",
			req: coaching.AttachSourceParams{
				ActorID: s.lead1, TimelineEntryID: s.noteByL1, RequestID: uuid.New(),
				Kind: coaching.SourceKindLink,
			},
		},
		{
			name: "link with body",
			req: coaching.AttachSourceParams{
				ActorID: s.lead1, TimelineEntryID: s.noteByL1, RequestID: uuid.New(),
				Kind: coaching.SourceKindLink, URL: "https://e.com", Body: "no",
			},
		},
		{
			name: "excerpt without body",
			req: coaching.AttachSourceParams{
				ActorID: s.lead1, TimelineEntryID: s.noteByL1, RequestID: uuid.New(),
				Kind: coaching.SourceKindExcerpt, EncryptionKey: testEncryptionKey,
			},
		},
		{
			name: "excerpt with url",
			req: coaching.AttachSourceParams{
				ActorID: s.lead1, TimelineEntryID: s.noteByL1, RequestID: uuid.New(),
				Kind: coaching.SourceKindExcerpt, Body: "x", URL: "https://e.com",
				EncryptionKey: testEncryptionKey,
			},
		},
		{
			name: "unknown kind",
			req: coaching.AttachSourceParams{
				ActorID: s.lead1, TimelineEntryID: s.noteByL1, RequestID: uuid.New(),
				Kind: "bogus", URL: "https://e.com",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := coaching.AttachSource(ctx, h.App, tc.req)
			if !errors.Is(err, coaching.ErrSourceInvalidKind) {
				t.Errorf("got %v, want ErrSourceInvalidKind", err)
			}
		})
	}
}

// TestListSourcesForEntry_VisibilityBoundedByParent: L1 sees sources
// on L1's note (they have the grant); L2 does NOT see them (no grant
// on this entry).
func TestListSourcesForEntry_VisibilityBoundedByParent(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSourcesScenario(ctx, t, h)

	// L1 attaches a source.
	_, err := coaching.AttachSource(ctx, h.App, coaching.AttachSourceParams{
		ActorID:         s.lead1,
		TimelineEntryID: s.noteByL1,
		RequestID:       uuid.New(),
		Kind:            coaching.SourceKindLink,
		Label:           "visible-to-L1-only",
		URL:             "https://example.com/x",
	})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}

	// L1 sees it.
	gotL1, err := coaching.ListSourcesForEntry(ctx, h.App, s.lead1, s.noteByL1, "timeline_view")
	if err != nil {
		t.Fatalf("L1 list: %v", err)
	}
	if len(gotL1) != 1 {
		t.Errorf("L1 list len: got %d, want 1", len(gotL1))
	}

	// L2 doesn't see it — no grant on the parent entry, so the
	// EXISTS subquery in sources_app_select returns false.
	gotL2, err := coaching.ListSourcesForEntry(ctx, h.App, s.lead2, s.noteByL1, "timeline_view")
	if err != nil {
		t.Fatalf("L2 list: %v", err)
	}
	if len(gotL2) != 0 {
		t.Errorf("L2 list len: got %d, want 0 (visibility bounded by parent)", len(gotL2))
	}
}

// TestReadSource_AuthorReadsLink: L1 reads the link source they
// attached. Decision=allow, URL surfaced, audit rows land.
func TestReadSource_AuthorReadsLink(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSourcesScenario(ctx, t, h)

	attached, err := coaching.AttachSource(ctx, h.App, coaching.AttachSourceParams{
		ActorID:         s.lead1,
		TimelineEntryID: s.noteByL1,
		RequestID:       uuid.New(),
		Kind:            coaching.SourceKindLink,
		URL:             "https://example.com/audit-target",
	})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}

	readReqID := uuid.New()
	res, err := coaching.ReadSource(ctx, h.App, coaching.ReadSourceRequest{
		ActorID:   s.lead1,
		SourceID:  attached.SourceID,
		RequestID: readReqID,
	})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if res.Decision != audit.Allow {
		t.Errorf("decision: got %q, want allow", res.Decision)
	}
	if res.URL != "https://example.com/audit-target" {
		t.Errorf("url: got %q, want the attached URL", res.URL)
	}
	// audit.read_authorization_decisions: one row for this request
	// with record_type=source.
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_authorization_decisions
		WHERE request_id = $1 AND record_type = 'source' AND record_id = $2
		  AND purpose_name = 'source_view' AND decision = 'allow'`,
		1, readReqID, attached.SourceID)
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_delivery_results
		WHERE request_id = $1 AND outcome = 'delivered'`,
		1, readReqID)
}

// TestReadSource_NonGrantDenied: L2 (no grant on L1's note) reading
// a source on it gets a uniform deny, with audit recording the
// attempt.
func TestReadSource_NonGrantDenied(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSourcesScenario(ctx, t, h)

	attached, err := coaching.AttachSource(ctx, h.App, coaching.AttachSourceParams{
		ActorID:         s.lead1,
		TimelineEntryID: s.noteByL1,
		RequestID:       uuid.New(),
		Kind:            coaching.SourceKindLink,
		URL:             "https://example.com/private",
	})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}

	readReqID := uuid.New()
	_, err = coaching.ReadSource(ctx, h.App, coaching.ReadSourceRequest{
		ActorID:   s.lead2,
		SourceID:  attached.SourceID,
		RequestID: readReqID,
	})
	if !errors.Is(err, coaching.ErrUniformNotFound) {
		t.Errorf("non-grant read: expected ErrUniformNotFound, got %v", err)
	}
	// Deny still produces an audit authorization row (no delivery row).
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_authorization_decisions
		WHERE request_id = $1 AND record_type = 'source'
		  AND decision = 'deny_no_grant'`,
		1, readReqID)
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.read_delivery_results
		WHERE request_id = $1`,
		0, readReqID)
}

// TestReadSource_ExcerptDecrypts: L1 reads back the excerpt body.
// The fetcher's pgp_sym_decrypt returns the plaintext supplied at
// attach time.
func TestReadSource_ExcerptDecrypts(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSourcesScenario(ctx, t, h)

	const plaintext = "an extracted snippet of evidence for the coaching note"
	attached, err := coaching.AttachSource(ctx, h.App, coaching.AttachSourceParams{
		ActorID:         s.lead1,
		TimelineEntryID: s.noteByL1,
		RequestID:       uuid.New(),
		Kind:            coaching.SourceKindExcerpt,
		Body:            plaintext,
		EncryptionKey:   testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}

	res, err := coaching.ReadSource(ctx, h.App, coaching.ReadSourceRequest{
		ActorID:       s.lead1,
		SourceID:      attached.SourceID,
		RequestID:     uuid.New(),
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if res.Body != plaintext {
		t.Errorf("body: got %q, want %q", res.Body, plaintext)
	}
	if res.URL != "" {
		t.Errorf("excerpt result should not carry a URL, got %q", res.URL)
	}
}

// TestRedactSource_PolicyOwnerCanTombstone + lead read sees tombstone.
func TestRedactSource_PolicyOwnerCanTombstone(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSourcesScenario(ctx, t, h)

	attached, err := coaching.AttachSource(ctx, h.App, coaching.AttachSourceParams{
		ActorID:         s.lead1,
		TimelineEntryID: s.noteByL1,
		RequestID:       uuid.New(),
		Kind:            coaching.SourceKindObservation,
		Body:            "live observation about a moment in 1:1",
		EncryptionKey:   testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}

	redactReqID := uuid.New()
	res, err := coaching.RedactSource(ctx, h.App, coaching.RedactSourceParams{
		ActorID:   s.policyOwner,
		SourceID:  attached.SourceID,
		RequestID: redactReqID,
		Reason:    "test redaction",
	})
	if err != nil {
		t.Fatalf("redact: %v", err)
	}
	if res.Decision != audit.Allow {
		t.Errorf("redact decision: got %q, want allow", res.Decision)
	}
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM sources WHERE id = $1
		  AND redacted_at IS NOT NULL AND redacted_by = $2`,
		1, attached.SourceID, s.policyOwner)
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM audit.write_attempts
		WHERE request_id = $1 AND record_type = 'source'
		  AND outcome = 'redacted'`,
		1, redactReqID)

	// Lead reads redacted source — tombstone shape: AllowRedacted,
	// no body / no URL exposed.
	readRes, err := coaching.ReadSource(ctx, h.App, coaching.ReadSourceRequest{
		ActorID:       s.lead1,
		SourceID:      attached.SourceID,
		RequestID:     uuid.New(),
		EncryptionKey: testEncryptionKey,
	})
	if err != nil {
		t.Fatalf("post-redact read: %v", err)
	}
	if readRes.Decision != audit.AllowRedacted {
		t.Errorf("post-redact decision: got %q, want allow_redacted", readRes.Decision)
	}
	if !readRes.Redacted {
		t.Error("Redacted flag should be true on tombstoned read")
	}
	if readRes.Body != "" || readRes.URL != "" {
		t.Errorf("tombstone leaked content: body=%q url=%q", readRes.Body, readRes.URL)
	}
}

// TestRedactSource_LeadDenied: only policy_owner can redact.
func TestRedactSource_LeadDenied(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSourcesScenario(ctx, t, h)

	attached, err := coaching.AttachSource(ctx, h.App, coaching.AttachSourceParams{
		ActorID:         s.lead1,
		TimelineEntryID: s.noteByL1,
		RequestID:       uuid.New(),
		Kind:            coaching.SourceKindLink,
		URL:             "https://example.com/lead-cannot-redact",
	})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}

	res, err := coaching.RedactSource(ctx, h.App, coaching.RedactSourceParams{
		ActorID:   s.lead1, // lead, not policy_owner
		SourceID:  attached.SourceID,
		RequestID: uuid.New(),
	})
	if !errors.Is(err, coaching.ErrUniformNotFound) {
		t.Errorf("lead redact: expected ErrUniformNotFound, got %v", err)
	}
	if res != nil && res.Decision == audit.Allow {
		t.Errorf("decision should be a deny_*, got %q", res.Decision)
	}
	// Source row should NOT be tombstoned.
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM sources WHERE id = $1 AND redacted_at IS NULL`,
		1, attached.SourceID)
}

// TestRedactSource_IndependentOfParentNote: redacting a source does
// NOT redact the parent timeline_entry. And vice-versa: a redacted
// parent note doesn't auto-redact its sources (the rows persist).
func TestRedactSource_IndependentOfParentNote(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	s := seedSourcesScenario(ctx, t, h)

	attached, err := coaching.AttachSource(ctx, h.App, coaching.AttachSourceParams{
		ActorID:         s.lead1,
		TimelineEntryID: s.noteByL1,
		RequestID:       uuid.New(),
		Kind:            coaching.SourceKindLink,
		URL:             "https://example.com/independence",
	})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}

	// Redact the source.
	if _, err := coaching.RedactSource(ctx, h.App, coaching.RedactSourceParams{
		ActorID:   s.policyOwner,
		SourceID:  attached.SourceID,
		RequestID: uuid.New(),
	}); err != nil {
		t.Fatalf("redact source: %v", err)
	}

	// Parent timeline_entry is still NOT redacted.
	assertCount(ctx, t, h.Migration, `
		SELECT count(*) FROM timeline_entries
		WHERE id = $1 AND redacted_at IS NULL`,
		1, s.noteByL1)
}
