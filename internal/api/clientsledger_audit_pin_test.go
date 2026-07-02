package api_test

// Audit-posture pin for M4.3 client-ledger writes (audit PR-D).
//
// Doc 3's client-ledger write rows document "(no audit row in M4.3;
// lead-side writes deferred to a future audit-shape pass — see
// follow-up #5)". That deferral is a written decision, so it gets a
// pin like any other: this test fails if client-ledger writes START
// writing write_attempts rows (the future audit-shape pass must
// amend Doc 3 and replace this pin with positive assertions), and it
// equally documents the current absence for anyone auditing the
// write path. Rule 6: the matrix is canonical in both directions.

import (
	"context"
	"encoding/json"
	"io"
	"testing"
)

func TestM4Clients_WriteAuditPosture_PinnedAbsent(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)

	pool, ok := migPoolForTests(t)
	if !ok {
		return
	}
	defer pool.Close()
	ctx := context.Background()

	before := func() int {
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM audit.write_attempts WHERE purpose_name = 'client_write'`,
		).Scan(&n); err != nil {
			t.Fatalf("count write_attempts: %v", err)
		}
		return n
	}()

	body := []byte(`{
		"name": "Audit Pin Org",
		"primaryContactName": "Pin Contact",
		"primaryContactTitle": "Owner"
	}`)
	resp := rawRequest(t, srv, "POST", "/api/clients", fx.lead1, body)
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		buf, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /api/clients: status %d, body=%s", resp.StatusCode, buf)
	}
	var created struct {
		OrgID string `json:"orgId"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.OrgID == "" {
		t.Fatal("orgId empty on 201")
	}

	after := func() int {
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM audit.write_attempts WHERE purpose_name = 'client_write'`,
		).Scan(&n); err != nil {
			t.Fatalf("count write_attempts: %v", err)
		}
		return n
	}()

	if delta := after - before; delta != 0 {
		t.Errorf("client_write write_attempts delta: got %d, want 0 — Doc 3 documents M4.3 writes as unaudited; if the audit-shape pass landed, amend Doc 3 and replace this pin with positive audit assertions", delta)
	}
}
