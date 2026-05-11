package audit_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/audit"
	"offsite.com/hr-dashboard/internal/testharness"
)

// TestReadRecord_AllowDelivered: the canonical happy path. An allow
// decision produces both an authorization row and a delivery row sharing
// request_id; payload and outcome flow back to the caller.
func TestReadRecord_AllowDelivered(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	actor := insertActor(ctx, t, h.Migration)
	req := audit.ReadRequest{
		ActorID:     actor,
		PurposeName: "timeline_view",
		RequestID:   uuid.New(),
		RecordType:  "coaching_note",
		RecordID:    uuid.New(),
	}

	res, err := audit.ReadRecord(ctx, h.App, req,
		func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) { return audit.Allow, audit.DeciderExtras{}, nil },
		func(ctx context.Context) (audit.Outcome, []byte, error) {
			return audit.Delivered, []byte("payload"), nil
		},
	)
	if err != nil {
		t.Fatalf("ReadRecord: %v", err)
	}
	if res.Decision != audit.Allow {
		t.Errorf("decision: got %q, want %q", res.Decision, audit.Allow)
	}
	if res.Outcome != audit.Delivered {
		t.Errorf("outcome: got %q, want %q", res.Outcome, audit.Delivered)
	}
	if string(res.Payload) != "payload" {
		t.Errorf("payload: got %q", res.Payload)
	}

	assertAuthzAndDelivery(ctx, t, h.Migration, req.RequestID, 1, 1)
}

// TestReadRecord_DenyNoDelivery: a deny decision produces an
// authorization row but no delivery row.
func TestReadRecord_DenyNoDelivery(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	actor := insertActor(ctx, t, h.Migration)
	req := audit.ReadRequest{
		ActorID:     actor,
		PurposeName: "timeline_view",
		RequestID:   uuid.New(),
		RecordType:  "coaching_note",
		RecordID:    uuid.New(),
	}

	fetcherCalled := false
	res, err := audit.ReadRecord(ctx, h.App, req,
		func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) { return audit.DenyNoGrant, audit.DeciderExtras{}, nil },
		func(ctx context.Context) (audit.Outcome, []byte, error) {
			fetcherCalled = true
			return audit.Delivered, nil, nil
		},
	)
	if err != nil {
		t.Fatalf("ReadRecord: %v", err)
	}
	if fetcherCalled {
		t.Error("fetcher should not be invoked on deny")
	}
	if res.Decision != audit.DenyNoGrant {
		t.Errorf("decision: got %q", res.Decision)
	}
	if res.Outcome != "" {
		t.Errorf("outcome on deny: got %q, want empty", res.Outcome)
	}

	assertAuthzAndDelivery(ctx, t, h.Migration, req.RequestID, 1, 0)
}

// TestReadRecord_FetcherFailedOutcomeRecorded: when the fetcher reports a
// non-delivered outcome (e.g., Failed), the delivery row still lands with
// that outcome — the invariant "every allow has exactly one delivery" must
// not depend on the fetcher succeeding.
func TestReadRecord_FetcherFailedOutcomeRecorded(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	actor := insertActor(ctx, t, h.Migration)
	req := audit.ReadRequest{
		ActorID:     actor,
		PurposeName: "timeline_view",
		RequestID:   uuid.New(),
		RecordType:  "coaching_note",
		RecordID:    uuid.New(),
	}

	fetchErr := errors.New("fetcher exploded")
	res, err := audit.ReadRecord(ctx, h.App, req,
		func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) { return audit.Allow, audit.DeciderExtras{}, nil },
		func(ctx context.Context) (audit.Outcome, []byte, error) {
			return audit.Failed, nil, fetchErr
		},
	)
	if !errors.Is(err, fetchErr) {
		t.Errorf("err: got %v, want %v wrapping", err, fetchErr)
	}
	if res == nil || res.Outcome != audit.Failed {
		t.Errorf("outcome: got %v, want failed", res)
	}

	var outcome string
	if qerr := h.Migration.QueryRow(ctx,
		"SELECT outcome::text FROM audit.read_delivery_results WHERE request_id = $1",
		req.RequestID,
	).Scan(&outcome); qerr != nil {
		t.Fatalf("query delivery outcome: %v", qerr)
	}
	if outcome != "failed" {
		t.Errorf("recorded outcome: got %q, want failed", outcome)
	}
}

// TestAuthzRequestIDUniqueInvariant: each request has exactly one
// authorization decision. Two ReadRecord calls with the same request_id
// must fail at the second authz write, before the second delivery is
// ever attempted. (This used to test delivery uniqueness; after migration
// 004 added UNIQUE on authz.request_id, the violation fires here first.
// Delivery uniqueness is covered by TestDeliveryUniquePerAuthz below.)
func TestAuthzRequestIDUniqueInvariant(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	actor := insertActor(ctx, t, h.Migration)
	req := audit.ReadRequest{
		ActorID:     actor,
		PurposeName: "timeline_view",
		RequestID:   uuid.New(),
		RecordType:  "coaching_note",
		RecordID:    uuid.New(),
	}

	_, err := audit.ReadRecord(ctx, h.App, req,
		func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) { return audit.Allow, audit.DeciderExtras{}, nil },
		func(ctx context.Context) (audit.Outcome, []byte, error) { return audit.Delivered, nil, nil },
	)
	if err != nil {
		t.Fatalf("first ReadRecord: %v", err)
	}

	// Second call with the same request_id must fail when writing delivery.
	_, err = audit.ReadRecord(ctx, h.App, req,
		func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) { return audit.Allow, audit.DeciderExtras{}, nil },
		func(ctx context.Context) (audit.Outcome, []byte, error) { return audit.Delivered, nil, nil },
	)
	if err == nil {
		t.Fatal("expected unique violation on duplicate delivery, got nil")
	}
	if !isUniqueViolation(err) {
		t.Fatalf("expected unique violation, got: %v", err)
	}
}

// TestDeliveryUniquePerAuthz: with a valid authorization row in place,
// attempting to insert a second delivery for the same request_id must fail
// with a unique violation. Tests the delivery-side invariant directly,
// bypassing the audit package (which can't naturally produce this race).
func TestDeliveryUniquePerAuthz(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	actor := insertActor(ctx, t, h.Migration)
	req := audit.ReadRequest{
		ActorID:     actor,
		PurposeName: "timeline_view",
		RequestID:   uuid.New(),
		RecordType:  "coaching_note",
		RecordID:    uuid.New(),
	}

	// One full pass through the audit package: authz + delivery committed.
	if _, err := audit.ReadRecord(ctx, h.App, req,
		func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) { return audit.Allow, audit.DeciderExtras{}, nil },
		func(ctx context.Context) (audit.Outcome, []byte, error) { return audit.Delivered, nil, nil },
	); err != nil {
		t.Fatalf("seed read: %v", err)
	}

	// Manually attempt a second delivery insert against the same authz.
	insertDeliveryDirect(ctx, t, h.App, req, audit.Delivered, isUniqueViolation,
		"expected unique violation on second delivery")
}

// TestDeliveryRequiresAuthz: a delivery row whose request_id does not
// reference an existing authorization row must fail the FK from migration
// 004. Prevents delivery-before-authorization at write time.
func TestDeliveryRequiresAuthz(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	actor := insertActor(ctx, t, h.Migration)
	req := audit.ReadRequest{
		ActorID:     actor,
		PurposeName: "timeline_view",
		RequestID:   uuid.New(), // no authz row will ever exist for this
		RecordType:  "coaching_note",
		RecordID:    uuid.New(),
	}

	insertDeliveryDirect(ctx, t, h.App, req, audit.Delivered, isFKViolation,
		"expected FK violation on delivery without authz")
}

// TestEmptyOutcome_RecordsFailedAndReturnsError: when the fetcher returns
// the zero Outcome with no error, the audit row must still land (recorded
// as failed) AND the caller must receive ErrEmptyOutcome so they know the
// fetcher contract was violated.
func TestEmptyOutcome_RecordsFailedAndReturnsError(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	actor := insertActor(ctx, t, h.Migration)
	req := audit.ReadRequest{
		ActorID:     actor,
		PurposeName: "timeline_view",
		RequestID:   uuid.New(),
		RecordType:  "coaching_note",
		RecordID:    uuid.New(),
	}

	res, err := audit.ReadRecord(ctx, h.App, req,
		func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) { return audit.Allow, audit.DeciderExtras{}, nil },
		func(ctx context.Context) (audit.Outcome, []byte, error) {
			return "", nil, nil // empty outcome, no error
		},
	)
	if !errors.Is(err, audit.ErrEmptyOutcome) {
		t.Errorf("err: got %v, want ErrEmptyOutcome", err)
	}
	if res == nil || res.Outcome != audit.Failed {
		t.Errorf("outcome: got %v, want failed", res)
	}

	var outcome string
	if qerr := h.Migration.QueryRow(ctx,
		"SELECT outcome::text FROM audit.read_delivery_results WHERE request_id = $1",
		req.RequestID,
	).Scan(&outcome); qerr != nil {
		t.Fatalf("query delivery outcome: %v", qerr)
	}
	if outcome != "failed" {
		t.Errorf("recorded outcome: got %q, want failed", outcome)
	}
}

// TestAuditForgeProof_ActorMismatch: the INSERT policy compares the row's
// actor_id against the connection's app.actor_id context. The audit
// package binds them together, so to test forgery we bypass the package
// and try to INSERT directly with a mismatched actor_id.
func TestAuditForgeProof_ActorMismatch(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	realActor := insertActor(ctx, t, h.Migration)
	otherActor := insertActor(ctx, t, h.Migration)

	// Acquire app conn, set context for realActor, but try to insert a
	// row claiming to be otherActor. Policy must reject.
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

	requestID := uuid.New()
	for _, kv := range []struct{ name, value string }{
		{"app.actor_id", realActor.String()},
		{"app.purpose", "timeline_view"},
		{"app.request_id", requestID.String()},
	} {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", kv.name, kv.value); err != nil {
			t.Fatalf("set %s: %v", kv.name, err)
		}
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO audit.read_authorization_decisions
			(request_id, actor_id, purpose_name, record_type, record_id, decision)
		VALUES ($1, $2, 'timeline_view', 'coaching_note', $3, 'allow')`,
		requestID, otherActor, uuid.New(),
	)
	if err == nil {
		t.Fatal("expected RLS denial on actor mismatch, got nil")
	}
	if !isRLSViolation(err) {
		t.Fatalf("expected RLS violation, got: %v", err)
	}
}

// TestAuditForgeProof_MissingContext: without app.actor_id / request_id /
// purpose set on the connection, INSERTs must be denied by the policy.
func TestAuditForgeProof_MissingContext(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	actor := insertActor(ctx, t, h.Migration)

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

	// Deliberately do NOT call set_config. INSERT must fail the policy
	// check because actor_id::text won't equal the empty string.
	_, err = tx.Exec(ctx, `
		INSERT INTO audit.read_authorization_decisions
			(request_id, actor_id, purpose_name, record_type, record_id, decision)
		VALUES ($1, $2, 'timeline_view', 'coaching_note', $3, 'allow')`,
		uuid.New(), actor, uuid.New(),
	)
	if err == nil {
		t.Fatal("expected RLS denial on missing context, got nil")
	}
	if !isRLSViolation(err) {
		t.Fatalf("expected RLS violation, got: %v", err)
	}
}

// TestAuditAppendOnly_UpdateForbidden: app role has no UPDATE grant and no
// UPDATE policy. Attempts to modify audit rows must fail.
func TestAuditAppendOnly_UpdateForbidden(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	actor := insertActor(ctx, t, h.Migration)
	req := audit.ReadRequest{
		ActorID:     actor,
		PurposeName: "timeline_view",
		RequestID:   uuid.New(),
		RecordType:  "coaching_note",
		RecordID:    uuid.New(),
	}
	if _, err := audit.ReadRecord(ctx, h.App, req,
		func(ctx context.Context) (audit.Decision, audit.DeciderExtras, error) { return audit.Allow, audit.DeciderExtras{}, nil },
		func(ctx context.Context) (audit.Outcome, []byte, error) { return audit.Delivered, nil, nil },
	); err != nil {
		t.Fatalf("seed read: %v", err)
	}

	// As app role, UPDATE must fail — either with a permission error
	// (insufficient privilege) or RLS denial (no UPDATE policy).
	_, err := h.App.Exec(ctx,
		"UPDATE audit.read_authorization_decisions SET decision = 'deny_no_grant' WHERE request_id = $1",
		req.RequestID,
	)
	if err == nil {
		t.Fatal("expected permission/RLS error on UPDATE, got nil")
	}
	if !isPermissionError(err) && !isRLSViolation(err) {
		t.Fatalf("expected permission or RLS error, got: %v", err)
	}

	_, err = h.App.Exec(ctx,
		"DELETE FROM audit.read_authorization_decisions WHERE request_id = $1",
		req.RequestID,
	)
	if err == nil {
		t.Fatal("expected permission/RLS error on DELETE, got nil")
	}
	if !isPermissionError(err) && !isRLSViolation(err) {
		t.Fatalf("expected permission or RLS error, got: %v", err)
	}
}

// TestAppRoleCannotSelectAuditLog: the app role has no SELECT grant on
// audit tables and the SELECT policy targets the audit role. Reading audit
// rows as the app role must fail with insufficient privilege.
func TestAppRoleCannotSelectAuditLog(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()

	var n int
	err := h.App.QueryRow(ctx, "SELECT count(*) FROM audit.read_authorization_decisions").Scan(&n)
	if err == nil {
		t.Fatal("expected permission error on SELECT, got nil")
	}
	if !isPermissionError(err) {
		t.Fatalf("expected permission error, got: %v", err)
	}
}

// ---- helpers ----

func insertActor(ctx context.Context, t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(ctx, `
		INSERT INTO people (role, display_name, identity_source)
		VALUES ('lead', 'Audit Test Actor', 'magic_link')
		RETURNING id`).Scan(&id)
	if err != nil {
		t.Fatalf("insert actor: %v", err)
	}
	return id
}

func assertAuthzAndDelivery(ctx context.Context, t *testing.T, pool *pgxpool.Pool, requestID uuid.UUID, wantAuthz, wantDelivery int) {
	t.Helper()
	var authzN, deliveryN int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM audit.read_authorization_decisions WHERE request_id = $1",
		requestID,
	).Scan(&authzN); err != nil {
		t.Fatalf("count authz: %v", err)
	}
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM audit.read_delivery_results WHERE request_id = $1",
		requestID,
	).Scan(&deliveryN); err != nil {
		t.Fatalf("count delivery: %v", err)
	}
	if authzN != wantAuthz {
		t.Errorf("authz count: got %d, want %d", authzN, wantAuthz)
	}
	if deliveryN != wantDelivery {
		t.Errorf("delivery count: got %d, want %d", deliveryN, wantDelivery)
	}
}

func isUniqueViolation(err error) bool { return pgState(err) == "23505" }
func isFKViolation(err error) bool     { return pgState(err) == "23503" }
func isRLSViolation(err error) bool    { return pgState(err) == "42501" }
func isPermissionError(err error) bool { return pgState(err) == "42501" }

// insertDeliveryDirect bypasses the audit package to write a delivery row
// directly via the app role, with the correct context vars bound. Used to
// isolate delivery-side constraints (uniqueness, FK) that the audit package
// would not naturally exercise.
func insertDeliveryDirect(
	ctx context.Context,
	t *testing.T,
	pool *pgxpool.Pool,
	req audit.ReadRequest,
	outcome audit.Outcome,
	wantErrCheck func(error) bool,
	wantMsg string,
) {
	t.Helper()
	conn, err := pool.Acquire(ctx)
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
		{"app.actor_id", req.ActorID.String()},
		{"app.purpose", req.PurposeName},
		{"app.request_id", req.RequestID.String()},
	} {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", kv.name, kv.value); err != nil {
			t.Fatalf("set %s: %v", kv.name, err)
		}
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO audit.read_delivery_results
			(request_id, actor_id, purpose_name, outcome)
		VALUES ($1, $2, $3, $4)`,
		req.RequestID, req.ActorID, req.PurposeName, outcome)

	if err == nil {
		t.Fatalf("%s, got nil", wantMsg)
	}
	if !wantErrCheck(err) {
		t.Fatalf("%s, got: %v", wantMsg, err)
	}
}

func pgState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}
