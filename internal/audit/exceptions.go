package audit

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrScannerWrongRole is returned by ScanOrphanedAuditRecordIDs
// when the supplied pool is not connected as a role with SELECT
// visibility on the audit schema. In v0.5 that means
// hr_dashboard_migration; the audit owner role (hr_dashboard_audit)
// has NOLOGIN and never connects directly, and hr_dashboard_app
// has no SELECT grant on audit tables by design.
//
// The scanner fails loudly rather than returning empty / permission
// errors mid-query so a misuse — e.g., a future caller plumbing the
// app pool in by accident — surfaces at the first call.
var ErrScannerWrongRole = errors.New("audit: scanner requires hr_dashboard_migration connection")

// Package audit's invariant-scanner surface (PR A).
//
// "Audit captures intent to access a specific resource." For every
// allow* decision in read_authorization_decisions and every
// outcome='created' row in audit.write_attempts, the (record_type,
// record_id) tuple must resolve to a real row in the canonical
// backing table. An orphan audit row is a bug — typically a caller
// has bound the wrong identifier to RecordID.
//
// The lead-prep RecordID bug fixed in PR A is exactly this class:
// the audit row claimed record_type=meeting_call_review but
// record_id pointed at meeting_records.id, so a strict scanner
// over the audit tables would have caught it without a human
// noticing.
//
// This file exports the registry + scanner so tests can:
//
//	orphans, err := audit.ScanOrphanedAuditRecordIDs(ctx, pool)
//	require.NoError(t, err)
//	require.Empty(t, orphans, "audit rows reference nonexistent records")
//
// Production code does not read this map.
//
// Adding a record_type → table mapping requires reading the calling
// code to confirm what is actually being written. Adding a sentinel
// UUID requires a justification comment naming the calling site and
// the reason. The default fix for an orphan is to stop writing the
// row (or correct the wrong record_id), NOT to add an exception.

// recordTableSpec names the canonical backing table for a
// record_type enum value. Schema defaults to "public".
type recordTableSpec struct {
	schema string
	table  string
	pk     string
}

func (s recordTableSpec) qualified() string {
	if s.schema == "" {
		return fmt.Sprintf("%s.%s", "public", s.table)
	}
	return fmt.Sprintf("%s.%s", s.schema, s.table)
}

// recordTypeTable maps every canonical record_type enum value
// (migrations/002_personnel_substrate.sql plus subsequent
// ALTER TYPE additions) to the table whose primary key its
// record_id is expected to reference.
//
// Audit-only record_types ("audit_event") and unused enum values
// from the initial schema ("draft_artifact", "compiled_packet")
// have no caller in current code; they are intentionally absent
// here. If they grow callers, this map must grow with them.
//
// Mapping rationale (from reading caller code, not name-guessing):
//
//   - coaching_note      ← timeline_entries(id)         per internal/coaching/{read,review}.go
//   - source             ← sources(id)                  per internal/coaching/sources.go
//   - meeting            ← meeting_records(id)          per internal/meetings/read.go
//   - meeting_call_review← meeting_call_reviews(id)     per internal/meetings/lead_prep.go (post-PR-A)
//   - pulse_response     ← pulse_responses(id)          per internal/pulse/read.go
//   - person_profile     ← people(id)                   per internal/profiles/service.go
//   - client_event       ← events(id)                   per internal/clientsledger/contractor.go
//   - team               ← people(id)                   per internal/team/{service,pulse,kudos}.go;
//     migration 031 A1 binding: there is no
//     teams table in v1; team_id carries the
//     lead's people.id and the FK targets
//     people(id) until a future schema
//     introduces an explicit teams table.
//   - team_kudos_post    ← team_kudos_posts(id)         per internal/team/kudos.go (write-only)
//   - account_invite     ← account_invites(id)          per internal/invites/{service,landing}.go
//
// Enum values seen but intentionally not mapped:
//
//   - audit_event, draft_artifact, compiled_packet — no caller as
//     of v0.5; reserved for future surfaces.
//   - email_delivery, admin_invite — used as correlated_record_type
//     on email_deliveries / write attempts elsewhere, not as the
//     primary audit row record_type for the read/write paths this
//     scanner covers. Add a mapping here when those surfaces start
//     emitting allow/created audit rows.
var recordTypeTable = map[string]recordTableSpec{
	"coaching_note":       {table: "timeline_entries", pk: "id"},
	"source":              {table: "sources", pk: "id"},
	"meeting":             {table: "meeting_records", pk: "id"},
	"meeting_call_review": {table: "meeting_call_reviews", pk: "id"},
	"pulse_response":      {table: "pulse_responses", pk: "id"},
	"person_profile":      {table: "people", pk: "id"},
	"client_event":        {table: "events", pk: "id"},
	"team":                {table: "people", pk: "id"},
	"team_kudos_post":     {table: "team_kudos_posts", pk: "id"},
	"account_invite":      {table: "account_invites", pk: "id"},
}

// sentinelRecordIDs lists audit record_ids that are intentionally
// emitted by production code despite NOT corresponding to a row in
// the canonical backing table.
//
// Adding an entry is a code-review touchpoint:
//
//  1. Cite the calling site (file:func).
//  2. Cite the justification (what state in the world is being
//     audited that has no canonical row id?).
//  3. Prefer not to add — the default fix for an orphan audit
//     row is to stop writing it (or supply the right id).
//
// As of PR A there are zero sentinels. The empty map is the
// invariant we want to defend: every allow*/created audit row
// has a real backing record.
var sentinelRecordIDs = map[string]map[uuid.UUID]string{
	// Example shape — leave commented:
	// "team": {
	//     uuid.MustParse("00000000-0000-0000-0000-000000000000"):
	//         "internal/team/x.go: emitted on no-active-team deny path; the actor has no team to point at.",
	// },
}

// IsSentinelRecordID reports whether (recordType, recordID) is a
// documented exception in the sentinel registry.
func IsSentinelRecordID(recordType string, recordID uuid.UUID) bool {
	bucket, ok := sentinelRecordIDs[recordType]
	if !ok {
		return false
	}
	_, hit := bucket[recordID]
	return hit
}

// OrphanRow describes one audit row whose record_id does not
// resolve to a real backing record and is not in the sentinel
// registry.
type OrphanRow struct {
	Source     string // "read_authorization_decisions" or "audit.write_attempts"
	RequestID  uuid.UUID
	RecordType string
	RecordID   uuid.UUID
	Decision   string // for read rows
	Outcome    string // for write rows
}

// successfulWriteOutcomes is the explicit list of audit.write_outcome
// values where the row claims a real write happened against a real
// resource and therefore record_id must resolve.
//
// Derivation (from migrations 005/008/012):
//   - 'created'          ← INSERT succeeded; record_id is the new row's id.
//   - 'redacted'         ← tombstone UPDATE succeeded; record_id is the redacted row's id.
//   - 'rejected_request' ← redaction-review reject UPDATE succeeded; record_id is the underlying timeline_entry id.
//
// Intentionally excluded:
//   - 'create_failed' — write was attempted, then failed; the
//     audit row's record_id was pre-allocated but the canonical row
//     may not exist. Including this would produce a flood of
//     false positives. Pinned by
//     TestScanOrphanedAuditRecordIDs_WriteAttemptsCreateFailedExcluded.
//   - 'denied' — deny path; record_id is a placeholder representing
//     intent ("what the actor tried to write"), not a real record.
//
// Adding a new outcome to audit.write_outcome (via migration) is a
// code-review touchpoint: if the new outcome represents a
// successful write against a resolvable id, add it here. The
// migration's CHECK constraint already pairs allow/deny with the
// outcome set, so the source of truth for "what does success look
// like" is shared with the schema.
var successfulWriteOutcomes = []string{"created", "redacted", "rejected_request"}

// ScanOrphanedAuditRecordIDs scans both audit tables for rows
// whose (record_type, record_id) does not resolve to a real
// backing record. Sentinel entries (sentinelRecordIDs) are
// skipped. Rows whose record_type is not in recordTypeTable are
// reported as orphans so a new caller can't quietly bypass the
// invariant by inventing a new record_type without updating the
// map.
//
// Empty return slice = invariant holds.
//
// Scope:
//   - read_authorization_decisions: decision LIKE 'allow%' AND record_id IS NOT NULL.
//   - audit.write_attempts:         decision LIKE 'allow%' AND outcome IN
//     (successfulWriteOutcomes) AND record_id IS NOT NULL.
//
// Deny rows, not-allowed writes, and create_failed rows are not
// scanned: their record_id is a placeholder representing "what
// the actor tried to write," not "what the actor wrote." See
// successfulWriteOutcomes for the explicit allowlist and why each
// excluded outcome is excluded.
//
// Pool contract: this function MUST be called with an
// hr_dashboard_migration connection. The app role has no SELECT
// grant on the audit schema (verified by
// TestAppRoleCannotSelectAuditLog) and would either fail with a
// permission error or — worse — return empty results under a
// future grant change and silently report "no orphans."
//
// Misuse is rejected loudly: the function checks current_user
// before scanning and returns ErrScannerWrongRole if the
// connecting role is not hr_dashboard_migration.
func ScanOrphanedAuditRecordIDs(ctx context.Context, pool *pgxpool.Pool) ([]OrphanRow, error) {
	if err := assertMigrationRole(ctx, pool); err != nil {
		return nil, err
	}

	var orphans []OrphanRow

	// ---- read_authorization_decisions ----
	rows, err := pool.Query(ctx, `
		SELECT request_id, record_type::text, record_id, decision::text
		FROM audit.read_authorization_decisions
		WHERE decision::text LIKE 'allow%' AND record_id IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("audit: scan read_authorization_decisions: %w", err)
	}
	type readRow struct {
		ReqID    uuid.UUID
		Type     string
		RecID    uuid.UUID
		Decision string
	}
	var reads []readRow
	for rows.Next() {
		var r readRow
		if err := rows.Scan(&r.ReqID, &r.Type, &r.RecID, &r.Decision); err != nil {
			rows.Close()
			return nil, fmt.Errorf("audit: scan read row: %w", err)
		}
		reads = append(reads, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("audit: iterate read rows: %w", err)
	}

	for _, r := range reads {
		if IsSentinelRecordID(r.Type, r.RecID) {
			continue
		}
		ok, err := recordIDResolves(ctx, pool, r.Type, r.RecID)
		if err != nil {
			return nil, err
		}
		if !ok {
			orphans = append(orphans, OrphanRow{
				Source:     "read_authorization_decisions",
				RequestID:  r.ReqID,
				RecordType: r.Type,
				RecordID:   r.RecID,
				Decision:   r.Decision,
			})
		}
	}

	// ---- audit.write_attempts ----
	//
	// Scope here is decision LIKE 'allow%' AND outcome ∈ successfulWriteOutcomes.
	// outcome='create_failed' is excluded (the row may not exist),
	// outcome='denied' is excluded (record_id is a placeholder).
	// The filter is built from the package-level successfulWriteOutcomes
	// constant so adding a new success outcome is a one-place change.
	wrows, err := pool.Query(ctx, `
		SELECT request_id, record_type::text, record_id, outcome::text
		FROM audit.write_attempts
		WHERE decision::text LIKE 'allow%'
		  AND outcome::text = ANY($1)
		  AND record_id IS NOT NULL`,
		successfulWriteOutcomes,
	)
	if err != nil {
		return nil, fmt.Errorf("audit: scan write_attempts: %w", err)
	}
	type writeRow struct {
		ReqID   uuid.UUID
		Type    string
		RecID   uuid.UUID
		Outcome string
	}
	var writes []writeRow
	for wrows.Next() {
		var w writeRow
		if err := wrows.Scan(&w.ReqID, &w.Type, &w.RecID, &w.Outcome); err != nil {
			wrows.Close()
			return nil, fmt.Errorf("audit: scan write row: %w", err)
		}
		writes = append(writes, w)
	}
	wrows.Close()
	if err := wrows.Err(); err != nil {
		return nil, fmt.Errorf("audit: iterate write rows: %w", err)
	}

	for _, w := range writes {
		if IsSentinelRecordID(w.Type, w.RecID) {
			continue
		}
		ok, err := recordIDResolves(ctx, pool, w.Type, w.RecID)
		if err != nil {
			return nil, err
		}
		if !ok {
			orphans = append(orphans, OrphanRow{
				Source:     "audit.write_attempts",
				RequestID:  w.ReqID,
				RecordType: w.Type,
				RecordID:   w.RecID,
				Outcome:    w.Outcome,
			})
		}
	}

	return orphans, nil
}

// recordIDResolves reports whether (recordType, recordID) points
// at a real row in the canonical backing table. Unknown
// record_type values return false (the caller treats them as
// orphans so a new record_type cannot silently bypass the
// invariant).
func recordIDResolves(ctx context.Context, pool *pgxpool.Pool, recordType string, recordID uuid.UUID) (bool, error) {
	spec, ok := recordTypeTable[recordType]
	if !ok {
		return false, nil
	}
	// Identifiers in the SQL come from the recordTypeTable map,
	// which is a compile-time constant in this package, so the
	// fmt.Sprintf path cannot be influenced by external input.
	q := fmt.Sprintf(`SELECT EXISTS(SELECT 1 FROM %s WHERE %s = $1)`,
		spec.qualified(), spec.pk)
	var exists bool
	if err := pool.QueryRow(ctx, q, recordID).Scan(&exists); err != nil {
		return false, fmt.Errorf("audit: lookup %s by id: %w", spec.qualified(), err)
	}
	return exists, nil
}

// assertMigrationRole returns ErrScannerWrongRole unless the
// connection's current_user is hr_dashboard_migration. Called at
// the top of ScanOrphanedAuditRecordIDs so a misuse — e.g., a
// future caller plumbing the app pool in — fails on the first
// statement instead of leaking through as a permission error or
// an empty result.
//
// Why the role name is hard-coded: the only role with SELECT
// visibility on the audit schema today is hr_dashboard_migration.
// hr_dashboard_audit owns the tables but has NOLOGIN and cannot
// connect. hr_dashboard_app is verified to fail
// (TestAppRoleCannotSelectAuditLog). Future audit-reader roles
// would land via migration; this assertion gets relaxed at the
// same time the grant lands, not before.
func assertMigrationRole(ctx context.Context, pool *pgxpool.Pool) error {
	var role string
	if err := pool.QueryRow(ctx, `SELECT current_user`).Scan(&role); err != nil {
		return fmt.Errorf("audit: scanner role check: %w", err)
	}
	if role != "hr_dashboard_migration" {
		return fmt.Errorf("%w: connected as %q", ErrScannerWrongRole, role)
	}
	return nil
}
